package server

// 认证和访问级别(docs/design/runtime-auth.md)。路由之前:
//
//  1. 找出这个路径的访问级别: 生成的服务按接口(Service.Access)、手写的服务整个一个级别(Service.Level)、
//     测试入口(TestPaths)一律 运营。挂载的服务下面没有登记级别的接口 = 拒绝(默认拒绝)。
//     不属于任何服务的路径(探针、404)不经过这里;/metrics 在对外的端口上要认证时登记成 运营(entry.go)
//  2. 认证: 注册的认证器(WithAuthenticator)→ 登录者 / 运营 / 匿名;FACTORY_TEST_ACTOR=1 时请求头
//     X-Factory-Actor / X-Factory-Operator 优先(测试环境)
//  3. 级别不够 → 401(没有登录)/ 403(级别不够);够了 → 认证结果放进 ctx(actor.From)
//
// 只看请求头和路径: Connect 的 GET、gRPC、gRPC-Web、压缩都和 POST 一样。错误按请求的协议写(connect.ErrorWriter)。

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"connectrpc.com/connect"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/consume"
	"github.com/MIERAI/api-factory/runtime/sm"
)

// Option: Run 的选项。
type Option func(*options)

type options struct {
	authn    actor.Authenticator
	maxBytes map[string]int64 // WithMaxRequestBytes: 路径 → 请求体的上限
}

// WithAuthenticator: 每个请求的认证器(登录者 / 运营)。没有注册时: FACTORY_ACTOR_HEADER 设置了 = 网关的请求头
// (actor.GatewayHeader),否则谁都是匿名(只有 公开 的接口能用)。注册了又设置了 FACTORY_ACTOR_HEADER = 启动失败(二选一)。
func WithAuthenticator(a actor.Authenticator) Option {
	return func(o *options) { o.authn = a }
}

// TestPaths: 运行库的全部测试入口(只在测试环境响应)。访问级别一律 运营,不用逐个登记;
// 前面另有认证层的(例: 网关)按这个列表放行给运营。
func TestPaths() []string {
	return []string{aggexec.TestPath, aggexec.ReplayTestPath, consume.TestPath, sm.TestPath}
}

// accessGate: 路由之前的认证 + 访问级别。
type accessGate struct {
	exact    map[string]actor.Level // 接口(/包.服务/方法)/ 测试入口 → 级别
	prefixes []prefixLevel          // 挂载的服务(路径前缀)→ 整个服务的级别(Unset = 只有 exact 里的接口)
	authn    actor.Authenticator    // nil = 谁都是匿名
	test     bool                   // FACTORY_TEST_ACTOR=1
	errs     *connect.ErrorWriter
	log      *slog.Logger
	rej      *rejections // 被拒绝的请求的计数和日志(nil = 不记)
}

type prefixLevel struct {
	path  string
	level actor.Level
}

// newAccessGate: 每个挂载的服务都要有级别(Access 或 Level;测试入口除外),否则启动失败。
func newAccessGate(services []Service, authn actor.Authenticator, test bool, log *slog.Logger) (*accessGate, error) {
	g := &accessGate{exact: map[string]actor.Level{}, authn: authn, test: test, errs: connect.NewErrorWriter(), log: log}
	for _, p := range TestPaths() {
		g.exact[p] = actor.Operator
	}
	var missing []string
	for _, s := range services {
		if isTestPath(s.Path) { // 测试入口: 一律 运营(上面)
			continue
		}
		switch {
		case len(s.Access) > 0:
			for proc, l := range s.Access {
				if l == actor.Unset {
					missing = append(missing, proc)
					continue
				}
				if !strings.HasPrefix(proc, s.Path) {
					return nil, fmt.Errorf("service %s: access level for %s, which is not under the service", s.Path, proc)
				}
				g.exact[proc] = l
			}
			g.prefixes = append(g.prefixes, prefixLevel{path: s.Path, level: actor.Unset})
		case s.Level != actor.Unset:
			if strings.HasSuffix(s.Path, "/") {
				g.prefixes = append(g.prefixes, prefixLevel{path: s.Path, level: s.Level})
			} else {
				g.exact[s.Path] = s.Level
			}
		default:
			missing = append(missing, s.Path)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("no access level (default deny; set server.Service.Access or .Level): %s", strings.Join(missing, ", "))
	}
	sort.Slice(g.prefixes, func(i, j int) bool { return len(g.prefixes[i].path) > len(g.prefixes[j].path) }) // 最长的前缀优先
	return g, nil
}

func isTestPath(p string) bool {
	for _, t := range TestPaths() {
		if t == p {
			return true
		}
	}
	return false
}

// level: 这个路径的级别。ok false = 不属于任何服务(探针、/metrics、不存在的路径: 交给 mux)。
func (g *accessGate) level(path string) (actor.Level, bool) {
	if l, ok := g.exact[path]; ok {
		return l, true
	}
	for _, p := range g.prefixes {
		if strings.HasPrefix(path, p.path) {
			return p.level, true
		}
	}
	return actor.Unset, false
}

func (g *accessGate) authenticate(r *http.Request) (actor.Principal, error) {
	if g.test {
		if p, ok := actor.TestPrincipal(r); ok {
			return p, nil
		}
	}
	if g.authn == nil {
		return actor.Principal{Level: actor.Public}, nil
	}
	p, err := g.authn.Authenticate(r.Context(), r)
	if err != nil {
		return actor.Principal{}, err
	}
	switch {
	case p.Level == actor.Unset:
		p.Level = actor.Public
	case p.Level == actor.SignedIn && (p.ID == "" || len(p.ID) > actor.MaxLen):
		return actor.Principal{}, fmt.Errorf("%w: the authenticator returned a signed-in user without a valid id", actor.ErrUnauthenticated)
	}
	return p, nil
}

func (g *accessGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		need, ok := g.level(r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		p, err := g.authenticate(r)
		if err != nil {
			if errors.Is(err, actor.ErrUnauthenticated) {
				// 认证器给了原因码(actor.Reject)= 回给客户端;没给 = 和以前一样的回答(指标里记成 CREDENTIALS_INVALID)
				reason := actor.RejectReason(err)
				g.deny(w, r, connect.CodeUnauthenticated, reason, orReason(reason, actor.ReasonCredentialsInvalid), "missing or invalid credentials")
				return
			}
			g.log.ErrorContext(r.Context(), "authenticate failed", "path", r.URL.Path, "err", err)
			g.deny(w, r, connect.CodeUnavailable, "", ReasonAuthUnavailable, "authentication is unavailable, try again later")
			return
		}
		switch err := actor.Allow(need, p); {
		case errors.Is(err, actor.ErrUnauthenticated):
			g.deny(w, r, connect.CodeUnauthenticated, "", actor.ReasonCredentialsMissing, "sign-in required")
			return
		case err != nil:
			g.deny(w, r, connect.CodePermissionDenied, "", ReasonLevelNotAllowed, "not allowed for this caller")
			return
		}
		next.ServeHTTP(w, r.WithContext(actor.WithPrincipal(r.Context(), p)))
	})
}

func orReason(reason, def string) string {
	if reason == "" {
		return def
	}
	return reason
}

// deny: 拒绝。reason = 回给客户端的原因码("" = 不带: 和 v0.7.0 一样的回答);counted = 指标和日志里的原因码。
func (g *accessGate) deny(w http.ResponseWriter, r *http.Request, code connect.Code, reason, counted, msg string) {
	g.rej.record(r, code, counted)
	if code == connect.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", `Bearer realm="api"`)
	}
	_ = g.errs.Write(w, r, rejectionError(code, reason, msg))
}

// label: 指标的 procedure。登记过的接口 = 它自己;服务下面没有登记的路径(调用方随便写的)= 服务的前缀 + *;
// 别的 = other(标签的个数不随请求增加)。
func (g *accessGate) label(path string) string {
	if _, ok := g.exact[path]; ok || path == "/metrics" {
		return path
	}
	for _, p := range g.prefixes {
		if strings.HasPrefix(path, p.path) {
			return p.path + "*"
		}
	}
	return "other"
}

// pickAuthenticator: 注册的认证器 / FACTORY_ACTOR_HEADER(网关)/ 没有。
func pickAuthenticator(o options) (actor.Authenticator, error) {
	h := actor.Header()
	switch {
	case o.authn != nil && h != "":
		return nil, fmt.Errorf("%s is set and an authenticator is registered (server.WithAuthenticator): use one of them", actor.HeaderEnv)
	case o.authn != nil:
		return o.authn, nil
	case h != "":
		return actor.GatewayHeader(h), nil
	}
	return nil, nil
}
