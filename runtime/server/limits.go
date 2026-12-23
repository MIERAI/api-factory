package server

// 请求体的上限。所有入口(生成的接口、手写的服务、测试入口)默认 DefaultMaxRequestBytes,超过 = resource_exhausted
// (HTTP 429;消息以 REQUEST_TOO_LARGE 开头 + ErrorInfo)。两处一起挡:
//
//  1. HTTP 这一层(路由之前、认证之前): Content-Length 超过上限 → 不读请求体,直接拒绝;没有 Content-Length(分块)→
//     读到上限为止(http.MaxBytesReader)。挡的是线上的字节(压缩之后的)
//  2. Connect 的处理器(connect.WithReadMaxBytes,按接口): 每条消息的大小,**解压之后的也算**(压缩炸弹)。
//     生成的接口都经过这里;手写的服务用 Builder 收到的选项构造 Connect 的处理器时也一样
//
// 配置: MAX_REQUEST_BYTES(默认值)、MAX_REQUEST_BYTES_BY_PATH / server.WithMaxRequestBytes(按接口或按服务放宽)。

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"connectrpc.com/connect"
)

// DefaultMaxRequestBytes: 请求体的上限的默认值(1 MiB)。
const DefaultMaxRequestBytes = 1 << 20

// MaxRequestBytesEnv: 请求体的上限(字节;0 = 不限制)。没有设置 = DefaultMaxRequestBytes。
const MaxRequestBytesEnv = "MAX_REQUEST_BYTES"

// MaxRequestBytesByPathEnv: 按路径的上限,`路径=字节数` 用逗号隔开。路径 = 接口(/包.服务/方法),
// 或者以 / 结尾 = 这个前缀下面的全部(整个服务);最长的优先。0 = 不限制。比 WithMaxRequestBytes 优先。
const MaxRequestBytesByPathEnv = "MAX_REQUEST_BYTES_BY_PATH"

// wireSlack: HTTP 这一层比上限多放过的字节: gRPC / gRPC-Web 的消息前面有 5 个字节的头;Connect 的处理器要多读 1 个字节
// 才知道超过了。刚好等于上限的消息不能被这一层误拒绝。
const wireSlack = 16

// WithMaxRequestBytes: 这个路径的请求体的上限(字节;0 = 不限制)。path = 接口(/包.服务/方法),或者以 / 结尾 =
// 这个前缀下面的全部(整个服务)。上传之类确实需要大请求的接口用它放宽;别的接口保持默认值。
// 手写的流式处理器(整个请求体是一条流): 上限算的是整条流,需要时对它的路径设 0。
func WithMaxRequestBytes(path string, n int64) Option {
	return func(o *options) {
		if o.maxBytes == nil {
			o.maxBytes = map[string]int64{}
		}
		o.maxBytes[path] = n
	}
}

type bodyLimits struct {
	def      int64
	exact    map[string]int64
	prefixes []pathLimit // 最长的在前
}

type pathLimit struct {
	path string
	max  int64
}

func loadBodyLimits(getenv func(string) string, o options) (*bodyLimits, error) {
	l := &bodyLimits{def: DefaultMaxRequestBytes, exact: map[string]int64{}}
	if v := strings.TrimSpace(getenv(MaxRequestBytesEnv)); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s=%q: must be a number of bytes (0 = no limit)", MaxRequestBytesEnv, v)
		}
		l.def = n
	}
	byPath := map[string]int64{}
	for p, n := range o.maxBytes {
		if !strings.HasPrefix(p, "/") || n < 0 {
			return nil, fmt.Errorf("server.WithMaxRequestBytes(%q, %d): the path must start with / and the limit must be ≥ 0", p, n)
		}
		byPath[p] = n
	}
	for _, item := range strings.Split(getenv(MaxRequestBytesByPathEnv), ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		p, v, ok := strings.Cut(item, "=")
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if p = strings.TrimSpace(p); !ok || err != nil || n < 0 || !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("%s: %q is not /path=bytes", MaxRequestBytesByPathEnv, item)
		}
		byPath[p] = n
	}
	for p, n := range byPath {
		if strings.HasSuffix(p, "/") {
			l.prefixes = append(l.prefixes, pathLimit{p, n})
		} else {
			l.exact[p] = n
		}
	}
	sort.Slice(l.prefixes, func(i, j int) bool { return len(l.prefixes[i].path) > len(l.prefixes[j].path) })
	return l, nil
}

// limit: 这个路径的上限(0 = 不限制)。
func (l *bodyLimits) limit(path string) int64 {
	if n, ok := l.exact[path]; ok {
		return n
	}
	for _, p := range l.prefixes {
		if strings.HasPrefix(path, p.path) {
			return p.max
		}
	}
	return l.def
}

// describe: 启动日志用(默认值以外的)。
func (l *bodyLimits) describe() string {
	var parts []string
	for p, n := range l.exact {
		parts = append(parts, p+"="+strconv.FormatInt(n, 10))
	}
	for _, p := range l.prefixes {
		parts = append(parts, p.path+"="+strconv.FormatInt(p.max, 10))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// handlerOption: Connect 的处理器的选项 —— 每个接口按自己的上限检查消息的大小(解压之后的也算)。
func (l *bodyLimits) handlerOption() connect.HandlerOption {
	return connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
		return []connect.HandlerOption{connect.WithReadMaxBytes(int(l.limit(spec.Procedure)))}
	})
}

// reqState: 一个请求在入口记的状态(ctx 里)。
type reqState struct {
	tooLarge bool // 请求体读到了上限(HTTP 这一层)
	handled  bool // 到了 Connect 的拦截器(请求的计数和日志在那里;没到 = 之前就被拒绝了)
}

type reqStateKey struct{}

// markHandled: 请求到了 Connect 的拦截器(日志的拦截器调用)。
func markHandled(ctx context.Context) {
	if st, _ := ctx.Value(reqStateKey{}).(*reqState); st != nil {
		st.handled = true
	}
}

// wrap: HTTP 这一层的上限,和「过大」的计数。procs = 生成的接口(Connect 的处理器): 它们在拦截器之前回答
// resource_exhausted 只可能是消息超过上限(解压之后的大小在那里才知道),在这里补上计数。
func (l *bodyLimits) wrap(rej *rejections, procs map[string]bool, next http.Handler) http.Handler {
	errs := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		max := l.limit(r.URL.Path)
		st := &reqState{}
		if max > 0 {
			if r.ContentLength > max+wireSlack {
				rej.record(r, connect.CodeResourceExhausted, ReasonRequestTooLarge)
				w.Header().Set("Connection", "close") // 不读剩下的请求体
				_ = errs.Write(w, r, rejectionError(connect.CodeResourceExhausted, ReasonRequestTooLarge,
					fmt.Sprintf("the request body is larger than %d bytes", max)))
				return
			}
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = &limitedBody{ReadCloser: http.MaxBytesReader(w, r.Body, max+wireSlack), st: st}
			}
		}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), reqStateKey{}, st)))
		if st.tooLarge || (procs[r.URL.Path] && !st.handled && sw.resourceExhausted()) {
			rej.record(r, connect.CodeResourceExhausted, ReasonRequestTooLarge)
		}
	})
}

// limitedBody: 读到上限时记下来(处理器怎么回答由它自己决定;Connect 的处理器回答 resource_exhausted)。
type limitedBody struct {
	io.ReadCloser
	st *reqState
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			b.st.tooLarge = true
		}
	}
	return n, err
}

// statusWriter: 记下回答的状态码。Flush / Hijack / Unwrap 照常可用(流式回答、WebSocket 的升级)。
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// resourceExhausted: 回答是不是 resource_exhausted(Connect: HTTP 429;gRPC / gRPC-Web: grpc-status 8,在头或者尾部)。
func (w *statusWriter) resourceExhausted() bool {
	if w.status == http.StatusTooManyRequests {
		return true
	}
	h := w.Header()
	return h.Get("Grpc-Status") == "8" || h.Get(http.TrailerPrefix+"Grpc-Status") == "8"
}
