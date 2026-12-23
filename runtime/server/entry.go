package server

// 入口: 请求到路由之前经过的几层,和它们共用的东西(run 和测试都用 newEntry 装)。
//
//	请求体的上限(limits.go)→ AUTH_MODE 的那一层(auth.go)→ 认证 + 访问级别(access.go)→ 路由
//
// 这几层拒绝的请求不到 Connect 的拦截器(请求的计数、日志都在那里),所以自己计数、自己写日志(rejections):
// 指标 rpc_rejected_total{procedure,code,reason},日志 "request rejected"(不记凭证;量大时一秒最多 rejectLogPerSecond 条)。

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/metrics"
)

// ErrorDomain: 运行库的拒绝带的 google.rpc.ErrorInfo 的 domain(业务的拒绝的 domain 是 proto 的包名)。
const ErrorDomain = "factory.runtime"

// 运行库自己的原因码(指标 rpc_rejected_total 的 reason;认证的原因码在 actor 包: actor.ReasonCredentials…)。
const (
	ReasonLevelNotAllowed = "LEVEL_NOT_ALLOWED" // 认证了,级别不够 / 接口没有登记级别(403)
	ReasonAuthUnavailable = "AUTH_UNAVAILABLE"  // 认证器出错(503)
	ReasonRequestTooLarge = "REQUEST_TOO_LARGE" // 请求体超过上限(回给客户端: 消息以它开头 + ErrorInfo)
	// ReasonRateLimited: 运行库自己没有限流。手写的服务自己限流时用它调用 metrics.Rejected,和别的拒绝出现在同一个指标里
	ReasonRateLimited = "RATE_LIMITED"
)

// MetricsOnAPIPortEnv: 指标页在对外的端口(PORT)上怎么办。
//
//	off   不挂(404)。设置了 METRICS_PORT(内部端口)时的默认
//	auth  要认证。AUTH_MODE=token: 服务的令牌;AUTH_MODE=none: 运营(认证器认出的)。没有设置 METRICS_PORT 时的默认
//	open  不认证(v0.7.0 以前 AUTH_MODE=none 时的行为;只在这个端口不对外、或者前面另有一层挡着时用)
const MetricsOnAPIPortEnv = "METRICS_ON_API_PORT"

type metricsMode int

const (
	metricsOff metricsMode = iota
	metricsAuth
	metricsOpen
)

func (m metricsMode) String() string {
	return [...]string{"off", "auth", "open"}[m]
}

func loadMetricsMode(getenv func(string) string) (metricsMode, error) {
	switch v := getenv(MetricsOnAPIPortEnv); v {
	case "":
		if getenv("METRICS_PORT") != "" {
			return metricsOff, nil
		}
		return metricsAuth, nil
	case "off":
		return metricsOff, nil
	case "auth":
		return metricsAuth, nil
	case "open":
		return metricsOpen, nil
	default:
		return metricsOff, fmt.Errorf("%s=%q: must be off, auth or open", MetricsOnAPIPortEnv, v)
	}
}

type entryConfig struct {
	mux          *http.ServeMux
	services     []Service
	auth         *auth
	authn        actor.Authenticator // nil = 谁都是匿名
	test         bool                // FACTORY_TEST_ACTOR=1
	limits       *bodyLimits
	metrics      metricsMode
	writeMetrics http.HandlerFunc
	log          *slog.Logger
}

// newEntry: 对外的端口的处理器 = 上限 → AUTH_MODE → 认证和访问级别 → mux。指标页按 c.metrics 挂到 mux 上。
func newEntry(c entryConfig) (http.Handler, error) {
	gate, err := newAccessGate(c.services, c.authn, c.test, c.log)
	if err != nil {
		return nil, err
	}
	rej := &rejections{log: c.log, label: gate.label}
	gate.rej = rej
	a := *c.auth
	a.rej = rej
	if c.metrics != metricsOff {
		c.mux.HandleFunc("/metrics", c.writeMetrics)
		if c.metrics == metricsAuth && a.mode == "none" { // token: 外面那一层已经要服务的令牌
			gate.exact["/metrics"] = actor.Operator
		}
	}
	procs := map[string]bool{} // 生成的接口(一定是 Connect 的处理器)
	for _, s := range c.services {
		for proc := range s.Access {
			procs[proc] = true
		}
	}
	return c.limits.wrap(rej, procs, a.wrap(gate.wrap(c.mux))), nil
}

// rejectionError: 拒绝的错误。reason 不为空 = 和业务的拒绝同一种形状(消息以原因码开头 + google.rpc.ErrorInfo)。
func rejectionError(code connect.Code, reason, msg string) *connect.Error {
	if reason == "" {
		return connect.NewError(code, errors.New(msg))
	}
	ce := connect.NewError(code, errors.New(reason+": "+msg))
	if d, err := connect.NewErrorDetail(&errdetails.ErrorInfo{Reason: reason, Domain: ErrorDomain}); err == nil {
		ce.AddDetail(d)
	}
	return ce
}

// rejectLogPerSecond: 一秒里最多写这么多条拒绝的日志(撞库时日志不被刷满;指标照常计数),
// 省掉的条数写在下一条日志的 suppressed 里。
const rejectLogPerSecond = 20

// rejections: 被拒绝的请求的计数和日志。
type rejections struct {
	log   *slog.Logger
	label func(path string) string // 路径 → 指标的 procedure(登记过的接口;别的归成一类)

	mu         sync.Mutex
	second     int64
	logged     int
	suppressed int
}

// record: 一个请求被拒绝了。日志只有接口、路径(不带查询)、错误码、原因码 —— 不记请求头、凭证、调用方。
func (j *rejections) record(r *http.Request, code connect.Code, reason string) {
	if j == nil {
		return
	}
	proc := j.label(r.URL.Path)
	metrics.Rejected(proc, code.String(), reason)
	j.mu.Lock()
	if now := time.Now().Unix(); now != j.second {
		j.second, j.logged = now, 0
	}
	if j.logged >= rejectLogPerSecond {
		j.suppressed++
		j.mu.Unlock()
		return
	}
	j.logged++
	suppressed := j.suppressed
	j.suppressed = 0
	j.mu.Unlock()
	path := r.URL.Path
	if len(path) > 120 {
		path = path[:120]
	}
	attrs := []any{"procedure", proc, "path", path, "code", code.String(), "reason", reason}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed", suppressed)
	}
	j.log.InfoContext(r.Context(), "request rejected", attrs...)
}
