package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/metrics"
)

// 入口的测试(运行库入口的加固): 拒绝登录的原因码、请求体的上限、指标页、被拒绝的请求可见。
// 都经过 newEntry —— 和 run 里装的是同一个处理器链。

// 令牌 → 结果(带原因码的拒绝)。
var reasonAuthn = actor.AuthenticatorFunc(func(_ context.Context, r *http.Request) (actor.Principal, error) {
	switch tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); tok {
	case "":
		return actor.Principal{Level: actor.Public}, nil
	case "user-a":
		return actor.Principal{ID: "A", Level: actor.SignedIn}, nil
	case "ops":
		return actor.Principal{ID: "ops-1", Level: actor.Operator}, nil
	case "down":
		return actor.Principal{}, errors.New("auth backend down")
	case "plain":
		return actor.Principal{}, actor.ErrUnauthenticated
	default: // 令牌 = 原因码(测试用)
		return actor.Principal{}, actor.Reject(tok)
	}
})

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type entryFixture struct {
	h      http.Handler
	logs   *syncBuffer
	calls  *atomic.Int64 // Echo 的处理器被调用的次数
	drains *atomic.Int64 // 手写的处理器读到的字节数(最后一次)
	rdErr  *atomic.Value // 手写的处理器读请求体的错误(最后一次)
}

type entryOpts struct {
	authMode   string // "none"(默认)/ "token"(令牌 = "svc")
	authn      actor.Authenticator
	test       bool
	env        map[string]string
	runOptions []Option
}

// newTestEntry: 一个 Connect 的服务(/t.v1.T/: Echo 公开、Mine 登录者)+ 一个手写的服务(/hand.v1.H/,公开,读完请求体)。
func newTestEntry(t *testing.T, eo entryOpts) *entryFixture {
	t.Helper()
	metrics.ResetRejected()
	t.Cleanup(metrics.ResetRejected)
	getenv := func(k string) string { return eo.env[k] }
	f := &entryFixture{logs: &syncBuffer{}, calls: &atomic.Int64{}, drains: &atomic.Int64{}, rdErr: &atomic.Value{}}
	log := slog.New(slog.NewJSONHandler(f.logs, nil))
	var o options
	for _, opt := range eo.runOptions {
		opt(&o)
	}
	limits, err := loadBodyLimits(getenv, o)
	if err != nil {
		t.Fatal(err)
	}
	mode, err := loadMetricsMode(getenv)
	if err != nil {
		t.Fatal(err)
	}
	a := &auth{mode: "none"}
	if eo.authMode == "token" {
		sum := sha256.Sum256([]byte("svc"))
		a = &auth{mode: "token", hashes: [][]byte{sum[:]}}
	}
	hopts := []connect.HandlerOption{connect.WithInterceptors(newLoggingInterceptor(log)), limits.handlerOption()}
	echo := func(_ context.Context, req *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.Int64Value], error) {
		f.calls.Add(1)
		return connect.NewResponse(wrapperspb.Int64(int64(len(req.Msg.GetValue())))), nil
	}
	mux := http.NewServeMux()
	conn := http.NewServeMux()
	conn.Handle("/t.v1.T/Echo", connect.NewUnaryHandler("/t.v1.T/Echo", echo, hopts...))
	conn.Handle("/t.v1.T/Big", connect.NewUnaryHandler("/t.v1.T/Big", echo, hopts...))
	conn.Handle("/t.v1.T/Mine", connect.NewUnaryHandler("/t.v1.T/Mine", echo, hopts...))
	hand := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		f.drains.Store(n)
		f.rdErr.Store(&err)
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	svcs := []Service{
		{Path: "/t.v1.T/", Handler: conn, Access: map[string]actor.Level{
			"/t.v1.T/Echo": actor.Public, "/t.v1.T/Big": actor.Public, "/t.v1.T/Mine": actor.SignedIn}},
		{Path: "/hand.v1.H/", Handler: hand, Level: actor.Public},
	}
	for _, s := range svcs {
		mux.Handle(s.Path, s.Handler)
	}
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	h, err := newEntry(entryConfig{
		mux: mux, services: svcs, auth: a, authn: eo.authn, test: eo.test, limits: limits, metrics: mode,
		writeMetrics: func(w http.ResponseWriter, _ *http.Request) { metrics.WriteRejected(w) }, log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.h = h
	return f
}

func (f *entryFixture) do(method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func (f *entryFixture) metricsText() string {
	var b strings.Builder
	metrics.WriteRejected(&b)
	return b.String()
}

// serve: 真的 HTTP 服务器(TLS + HTTP/2: gRPC 的客户端要用)。
func (f *entryFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(f.h)
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

type echoClient = connect.Client[wrapperspb.StringValue, wrapperspb.Int64Value]

func newEchoClient(s *httptest.Server, proc string, opts ...connect.ClientOption) *echoClient {
	return connect.NewClient[wrapperspb.StringValue, wrapperspb.Int64Value](s.Client(), s.URL+proc, opts...)
}

var protocols = map[string][]connect.ClientOption{
	"connect":  nil,
	"grpc":     {connect.WithGRPC()},
	"grpc-web": {connect.WithGRPCWeb()},
}

func errorInfoOf(err error) *errdetails.ErrorInfo {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return nil
	}
	for _, d := range ce.Details() {
		if v, derr := d.Value(); derr == nil {
			if info, ok := v.(*errdetails.ErrorInfo); ok {
				return info
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 1. 拒绝登录的原因码
// ---------------------------------------------------------------------------

// 认证器给的每种原因码,客户端都拿得到(三种协议): 错误码 unauthenticated、消息以原因码开头、ErrorInfo 的 reason。
func TestRejectReasonReachesTheClient(t *testing.T) {
	f := newTestEntry(t, entryOpts{authn: reasonAuthn})
	s := f.serve(t)
	reasons := []string{actor.ReasonCredentialsMalformed, actor.ReasonCredentialsInvalid, actor.ReasonCredentialsRevoked,
		actor.ReasonCredentialsExpired, actor.ReasonAccountDeleted, "DEVICE_UNLINKED"}
	for name, popts := range protocols {
		for _, reason := range reasons {
			req := connect.NewRequest(wrapperspb.String("x"))
			req.Header().Set("Authorization", "Bearer "+reason)
			_, err := newEchoClient(s, "/t.v1.T/Mine", popts...).CallUnary(context.Background(), req)
			if connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Fatalf("%s %s: %v, want unauthenticated", name, reason, err)
			}
			var ce *connect.Error
			errors.As(err, &ce)
			if !strings.HasPrefix(ce.Message(), reason+": ") {
				t.Errorf("%s %s: message %q does not start with the reason code", name, reason, ce.Message())
			}
			if info := errorInfoOf(err); info == nil || info.GetReason() != reason || info.GetDomain() != ErrorDomain {
				t.Errorf("%s %s: ErrorInfo = %v, want reason %s domain %s", name, reason, info, reason, ErrorDomain)
			}
		}
	}
	// 不用 Connect 的库的客户端(浏览器的 fetch、curl): JSON 的 message 以原因码开头,401 + WWW-Authenticate 不变
	w := f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + actor.ReasonCredentialsRevoked})
	var body struct{ Code, Message string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err, w.Body.String())
	}
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" || body.Code != "unauthenticated" ||
		body.Message != "CREDENTIALS_REVOKED: missing or invalid credentials" {
		t.Errorf("JSON: %d %s", w.Code, w.Body.String())
	}
	// 公开的接口带着作废的凭证: 也是 401 + 原因码(客户端在任何一个请求上都能发现凭证作废了)
	w = f.do("POST", "/t.v1.T/Echo", strings.NewReader("{}"), map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + actor.ReasonCredentialsRevoked})
	if w.Code != 401 || !strings.Contains(w.Body.String(), "CREDENTIALS_REVOKED: ") {
		t.Errorf("public API with a revoked credential: %d %s", w.Code, w.Body.String())
	}
}

// 向后兼容: 认证器不给原因码时,回答和以前逐字节一样(没有原因码、没有 details)。
func TestRejectWithoutAReasonIsUnchanged(t *testing.T) {
	f := newTestEntry(t, entryOpts{authn: reasonAuthn})
	for _, c := range []struct{ token, want string }{
		{"plain", `{"code":"unauthenticated","message":"missing or invalid credentials"}`},
		{"not a reason code", `{"code":"unauthenticated","message":"missing or invalid credentials"}`}, // 写法不对的原因码: 不回给客户端
		{"", `{"code":"unauthenticated","message":"sign-in required"}`},
		{"ops", `{"code":"permission_denied","message":"not allowed for this caller"}`},
		{"down", `{"code":"unavailable","message":"authentication is unavailable, try again later"}`},
	} {
		h := map[string]string{"Content-Type": "application/json"}
		if c.token != "" {
			h["Authorization"] = "Bearer " + c.token
		}
		if w := f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), h); w.Body.String() != c.want {
			t.Errorf("token %q: %s, want %s", c.token, w.Body.String(), c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// 2. 请求体的上限
// ---------------------------------------------------------------------------

func TestBodyLimitsConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	l, err := loadBodyLimits(env(nil), options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := l.limit("/t.v1.T/Echo"); got != 1<<20 {
		t.Errorf("default limit = %d, want 1 MiB", got)
	}
	var o options
	WithMaxRequestBytes("/t.v1.T/Big", 8<<20)(&o)
	WithMaxRequestBytes("/hand.v1.H/", 0)(&o) // 0 = 不限制(整个服务)
	l, err = loadBodyLimits(env(map[string]string{MaxRequestBytesEnv: "2048",
		MaxRequestBytesByPathEnv: "/t.v1.T/Mine=4096, /hand.v1.H/upload=65536"}), o)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int64{
		"/t.v1.T/Echo": 2048, "/t.v1.T/Mine": 4096, "/t.v1.T/Big": 8 << 20,
		"/hand.v1.H/x": 0, "/hand.v1.H/upload": 65536, "/metrics": 2048,
	} {
		if got := l.limit(path); got != want {
			t.Errorf("limit(%s) = %d, want %d", path, got, want)
		}
	}
	for _, bad := range []map[string]string{
		{MaxRequestBytesEnv: "1MiB"}, {MaxRequestBytesEnv: "-1"},
		{MaxRequestBytesByPathEnv: "/t.v1.T/Mine"}, {MaxRequestBytesByPathEnv: "t.v1.T/Mine=1"}, {MaxRequestBytesByPathEnv: "/a=x"},
	} {
		if _, err := loadBodyLimits(env(bad), options{}); err == nil {
			t.Errorf("%v: accepted", bad)
		}
	}
}

// 默认的上限(1 MiB): 一个匿名的超大请求在读请求体之前就被拒绝,处理器不被调用。
func TestOversizedRequestIsRejectedBeforeItIsRead(t *testing.T) {
	f := newTestEntry(t, entryOpts{})
	big := `"` + strings.Repeat("a", 2<<20) + `"`
	read := &countingReader{r: strings.NewReader(big)}
	r := httptest.NewRequest("POST", "/t.v1.T/Echo", read)
	r.ContentLength = int64(len(big))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":"resource_exhausted"`) ||
		!strings.Contains(w.Body.String(), `"message":"REQUEST_TOO_LARGE: `) {
		t.Fatalf("oversized request: %d %s", w.Code, w.Body.String())
	}
	if f.calls.Load() != 0 || read.n != 0 {
		t.Errorf("handler calls %d, body bytes read %d: want 0, 0", f.calls.Load(), read.n)
	}
	// 上限以内: 照常
	if w := f.do("POST", "/t.v1.T/Echo", strings.NewReader(`"abc"`), map[string]string{"Content-Type": "application/json"}); w.Code != 200 {
		t.Fatalf("small request: %d %s", w.Code, w.Body.String())
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// 没有 Content-Length(分块)的超大请求: 读到上限就停(Connect 的处理器和手写的处理器都一样)。
func TestOversizedChunkedRequestStopsAtTheLimit(t *testing.T) {
	f := newTestEntry(t, entryOpts{env: map[string]string{MaxRequestBytesEnv: "4096"}})
	for _, path := range []string{"/t.v1.T/Echo", "/hand.v1.H/upload"} {
		read := &countingReader{r: strings.NewReader(`{"value":"` + strings.Repeat("a", 1<<20) + `"}`)}
		r := httptest.NewRequest("POST", path, read)
		r.ContentLength = -1
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code == 200 {
			t.Errorf("%s: oversized chunked request answered 200", path)
		}
		if read.n > 4096+64<<10 { // 上限 + 读缓冲的一点余量
			t.Errorf("%s: %d bytes read, limit 4096", path, read.n)
		}
	}
	if f.calls.Load() != 0 {
		t.Errorf("handler called %d times", f.calls.Load())
	}
	if err, _ := f.rdErr.Load().(*error); err == nil || *err == nil {
		t.Error("the hand-written handler read an oversized body without an error")
	} else {
		var mbe *http.MaxBytesError
		if !errors.As(*err, &mbe) {
			t.Errorf("hand-written handler: %v, want *http.MaxBytesError", *err)
		}
	}
	// Connect 的处理器: 明确的错误
	read := strings.NewReader(`{"value":"` + strings.Repeat("a", 1<<20) + `"}`)
	r := httptest.NewRequest("POST", "/t.v1.T/Echo", read)
	r.ContentLength = -1
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "resource_exhausted") {
		t.Errorf("chunked to a Connect handler: %d %s", w.Code, w.Body.String())
	}
}

// 解压之后的大小也算: 压缩后很小、解压后超过上限的请求被拒绝(三种协议),处理器不被调用;按接口放宽之后可以通过。
func TestDecompressedSizeCounts(t *testing.T) {
	f := newTestEntry(t, entryOpts{runOptions: []Option{WithMaxRequestBytes("/t.v1.T/Big", 8<<20)}})
	s := f.serve(t)
	bomb := strings.Repeat("a", 4<<20) // gzip 之后只有几 KB
	for name, popts := range protocols {
		opts := append([]connect.ClientOption{connect.WithSendGzip()}, popts...)
		_, err := newEchoClient(s, "/t.v1.T/Echo", opts...).CallUnary(context.Background(), connect.NewRequest(wrapperspb.String(bomb)))
		if connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Errorf("%s: %v, want resource_exhausted", name, err)
		}
		res, err := newEchoClient(s, "/t.v1.T/Big", opts...).CallUnary(context.Background(), connect.NewRequest(wrapperspb.String(bomb)))
		if err != nil || res.Msg.GetValue() != 4<<20 {
			t.Errorf("%s: widened API: %v %v", name, res, err)
		}
	}
	if f.calls.Load() != int64(len(protocols)) {
		t.Errorf("handler calls = %d, want %d (only the widened API)", f.calls.Load(), len(protocols))
	}
	if !strings.Contains(f.metricsText(), `rpc_rejected_total{procedure="/t.v1.T/Echo",code="resource_exhausted",reason="REQUEST_TOO_LARGE"} 3`) {
		t.Errorf("decompressed rejections are not counted:\n%s", f.metricsText())
	}
}

// ---------------------------------------------------------------------------
// 3. 指标页
// ---------------------------------------------------------------------------

func TestMetricsOnTheAPIPort(t *testing.T) {
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
	for _, c := range []struct {
		name    string
		o       entryOpts
		headers map[string]string
		want    int
	}{
		// 审查里实测的口子: AUTH_MODE=none + 注册了认证器,不带凭证 → 以前 200
		{"none + authenticator, no credentials", entryOpts{authn: reasonAuthn}, nil, 401},
		{"none + authenticator, signed-in user", entryOpts{authn: reasonAuthn}, bearer("user-a"), 403},
		{"none + authenticator, operator", entryOpts{authn: reasonAuthn}, bearer("ops"), 200},
		{"none, no authenticator", entryOpts{}, nil, 401},
		{"none, test operator header", entryOpts{test: true}, map[string]string{actor.TestOperatorHeader: "t"}, 200},
		// 设置了内部端口: 对外的端口不挂
		{"METRICS_PORT set", entryOpts{authn: reasonAuthn, env: map[string]string{"METRICS_PORT": "9090"}}, bearer("ops"), 404},
		{"METRICS_PORT set, open asked for", entryOpts{authn: reasonAuthn, env: map[string]string{"METRICS_PORT": "9090", MetricsOnAPIPortEnv: "open"}}, nil, 200},
		// 维持原来的行为
		{"open", entryOpts{authn: reasonAuthn, env: map[string]string{MetricsOnAPIPortEnv: "open"}}, nil, 200},
		{"off", entryOpts{authn: reasonAuthn, env: map[string]string{MetricsOnAPIPortEnv: "off"}}, bearer("ops"), 404},
		// AUTH_MODE=token: 和 API 一样要服务的令牌(和以前一样)
		{"token mode, no token", entryOpts{authMode: "token"}, nil, 401},
		{"token mode, token", entryOpts{authMode: "token"}, bearer("svc"), 200},
	} {
		f := newTestEntry(t, c.o)
		if w := f.do("GET", "/metrics", nil, c.headers); w.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.name, w.Code, c.want, strings.TrimSpace(w.Body.String()))
		}
	}
	if _, err := loadMetricsMode(func(k string) string { return map[string]string{MetricsOnAPIPortEnv: "yes"}[k] }); err == nil {
		t.Error("METRICS_ON_API_PORT=yes accepted")
	}
}

// ---------------------------------------------------------------------------
// 4. 被拒绝的请求可见
// ---------------------------------------------------------------------------

func TestRejectedRequestsAreCountedAndLogged(t *testing.T) {
	f := newTestEntry(t, entryOpts{authn: reasonAuthn})
	json := map[string]string{"Content-Type": "application/json"}
	with := func(tok string) map[string]string {
		return map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + tok}
	}
	for i := 0; i < 4; i++ { // 审查里的实测: 4 次不带凭证的请求,指标和日志里都是 0
		f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), json)
	}
	f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), with("plain"))
	f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), with(actor.ReasonCredentialsRevoked))
	f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), with("ops"))
	f.do("POST", "/t.v1.T/Mine", strings.NewReader("{}"), with("down"))
	f.do("POST", "/t.v1.T/Echo", strings.NewReader(strings.Repeat("a", 2<<20)), json)
	for i := 0; i < 50; i++ { // 服务下面没有登记的路径(调用方随便写的): 归成一类,标签不增加
		f.do("POST", "/t.v1.T/Nope"+strings.Repeat("x", i), strings.NewReader("{}"), with("user-a"))
	}
	f.do("GET", "/metrics", nil, nil)
	out := f.metricsText()
	for _, want := range []string{
		`rpc_rejected_total{procedure="/t.v1.T/Mine",code="unauthenticated",reason="CREDENTIALS_MISSING"} 4`,
		`rpc_rejected_total{procedure="/t.v1.T/Mine",code="unauthenticated",reason="CREDENTIALS_INVALID"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/Mine",code="unauthenticated",reason="CREDENTIALS_REVOKED"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/Mine",code="permission_denied",reason="LEVEL_NOT_ALLOWED"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/Mine",code="unavailable",reason="AUTH_UNAVAILABLE"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/Echo",code="resource_exhausted",reason="REQUEST_TOO_LARGE"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/*",code="permission_denied",reason="LEVEL_NOT_ALLOWED"} 50`,
		`rpc_rejected_total{procedure="/metrics",code="unauthenticated",reason="CREDENTIALS_MISSING"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if t.Failed() {
		t.Logf("metrics:\n%s", out)
	}
	logs := f.logs.String()
	for _, want := range []string{`"msg":"request rejected"`, `"procedure":"/t.v1.T/Mine"`, `"reason":"CREDENTIALS_REVOKED"`,
		`"code":"unauthenticated"`, `"reason":"REQUEST_TOO_LARGE"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("log: missing %s", want)
		}
	}
	// 日志里没有凭证
	for _, secret := range []string{"Bearer", "user-a", "plain", "ops\"", "Authorization"} {
		if strings.Contains(logs, secret) {
			t.Errorf("log contains %q (a credential or its header)", secret)
		}
	}
	// 量大时抽样: 一秒里的日志有上限(指标照常计数),省掉的条数写在后面的日志里
	if n := strings.Count(logs, `"msg":"request rejected"`); n > rejectLogPerSecond*2 {
		t.Errorf("%d log lines for %d rejections: not rate limited", n, 60)
	}
}

// AUTH_MODE=token 的那一层的拒绝也计数。
func TestTokenModeRejectionsAreCounted(t *testing.T) {
	f := newTestEntry(t, entryOpts{authMode: "token"})
	f.do("POST", "/t.v1.T/Echo", strings.NewReader("{}"), map[string]string{"Content-Type": "application/json"})
	f.do("POST", "/t.v1.T/Echo", strings.NewReader("{}"), map[string]string{"Content-Type": "application/json", "Authorization": "Bearer wrong"})
	f.do("POST", "/nowhere", strings.NewReader("{}"), nil)
	if w := f.do("POST", "/t.v1.T/Echo", strings.NewReader(`"x"`), map[string]string{"Content-Type": "application/json", "Authorization": "Bearer svc"}); w.Code != 200 {
		t.Fatalf("with the token: %d %s", w.Code, w.Body.String())
	}
	out := f.metricsText()
	for _, want := range []string{
		`rpc_rejected_total{procedure="/t.v1.T/Echo",code="unauthenticated",reason="CREDENTIALS_MISSING"} 1`,
		`rpc_rejected_total{procedure="/t.v1.T/Echo",code="unauthenticated",reason="CREDENTIALS_INVALID"} 1`,
		`rpc_rejected_total{procedure="other",code="unauthenticated",reason="CREDENTIALS_MISSING"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, out)
		}
	}
	if strings.Contains(f.logs.String(), "wrong") {
		t.Error("the log contains the rejected token")
	}
}

// 手写的处理器升级连接(WebSocket)、流式回答: 入口包的那层 ResponseWriter 不挡住 Hijack / Flush。
func TestEntryKeepsFlushAndHijack(t *testing.T) {
	var flush, hijack bool
	mux := http.NewServeMux()
	svc := Service{Path: "/hand.v1.H/", Level: actor.Public, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flush = w.(http.Flusher)
		_, hijack = w.(http.Hijacker)
		rc := http.NewResponseController(w)
		if r.URL.Path == "/hand.v1.H/stream" {
			_, _ = io.WriteString(w, "a")
			if err := rc.Flush(); err != nil {
				t.Errorf("Flush: %v", err)
			}
			_, _ = io.WriteString(w, "b")
			return
		}
		conn, _, err := rc.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nhi"))
		_ = conn.Close()
	})}
	mux.Handle(svc.Path, svc.Handler)
	limits, _ := loadBodyLimits(func(string) string { return "" }, options{})
	h, err := newEntry(entryConfig{mux: mux, services: []Service{svc}, auth: &auth{mode: "none"}, limits: limits,
		metrics: metricsOff, log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	for path, want := range map[string]string{"/hand.v1.H/ws": "hi", "/hand.v1.H/stream": "ab"} {
		resp, err := http.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != want || !flush || !hijack {
			t.Errorf("%s: body %q flusher %v hijacker %v", path, b, flush, hijack)
		}
	}
}
