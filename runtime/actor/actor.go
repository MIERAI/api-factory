// Package actor 是「登录者」和访问级别(docs/design/runtime-auth.md)。
//
// 每个请求在路由之前由一个认证器(Authenticator)认证一次,结果(Principal)放进 ctx;生成的代码和聚合命令
// (aggregate.Env.Actor)从 From(ctx) 取登录者。认证器由使用方在 main 里注册(server.WithAuthenticator):
// 工厂不内置任何令牌的格式。只看请求头,不读请求体 —— Connect 的 GET、gRPC、gRPC-Web、压缩都照常可用。
//
// 访问级别(设计稿的 `访问`)按接口检查,默认拒绝:
//
//	Public   公开     谁都可以(没有凭证也可以)
//	SignedIn 登录者   认证器认出的最终用户(Principal.ID = 登录者)
//	Operator 运营     认证器认出的运营(后台 / 运维)
//
// 级别之间没有包含关系: 运营调用登录者的接口 = 级别不够(登录者的接口要一个「自己」,运营没有)。
package actor

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
)

// Level: 访问级别。零值 Unset = 没有登记(拒绝)。
type Level int

const (
	Unset    Level = iota // 没有登记: 拒绝
	Public                // 公开
	SignedIn              // 登录者
	Operator              // 运营
)

func (l Level) String() string {
	switch l {
	case Public:
		return "public"
	case SignedIn:
		return "signed_in"
	case Operator:
		return "operator"
	}
	return "unset"
}

// ParseLevel: String 的反函数(spec / 计划里的写法)。
func ParseLevel(s string) (Level, bool) {
	for _, l := range []Level{Public, SignedIn, Operator} {
		if l.String() == s {
			return l, true
		}
	}
	return Unset, false
}

// Principal: 认证的结果。Level = Public 是没有凭证(匿名);SignedIn 的 ID 必须不为空(登录者);
// Operator 的 ID 是运营的标识(日志用,可以为空)。
type Principal struct {
	ID    string
	Level Level
}

// Authenticator: 认证器。只看请求头(不要读请求体)。
//
//	没有凭证          → Principal{Level: Public}, nil
//	凭证不对 / 过期   → 包着 ErrUnauthenticated 的错误(401);要让客户端知道是哪一种 → Reject(原因码)
//	认证服务出错      → 别的错误(503,日志里有原因;客户端可以重试)
type Authenticator interface {
	Authenticate(ctx context.Context, r *http.Request) (Principal, error)
}

// AuthenticatorFunc: 函数当认证器。
type AuthenticatorFunc func(ctx context.Context, r *http.Request) (Principal, error)

func (f AuthenticatorFunc) Authenticate(ctx context.Context, r *http.Request) (Principal, error) {
	return f(ctx, r)
}

// ErrUnauthenticated: 凭证不对(认证器返回它 = 401)。
var ErrUnauthenticated = errors.New("unauthenticated")

// 401 的原因码(机器可读;google.rpc.ErrorInfo 的 reason 的写法: 大写字母、数字、下划线,最长 63)。
// 认证器用 Reject(原因码) 返回,运行库随 401 回给客户端(消息以原因码开头 + ErrorInfo),并按原因码计数。
// 认证器也可以用自己的原因码(同样的写法)。
//
// 哪些可以告诉对方(不要让原因码变成探测手段):
//
//   - ReasonCredentialsMissing / ReasonCredentialsMalformed: 只看请求的形状,谁都可以知道
//   - ReasonCredentialsRevoked / ReasonCredentialsExpired / ReasonAccountDeleted: **只对拿得出完整的、验证通过的凭证的人**
//     说(签名对 / 密文和保存的摘要一致)。这样的人本来就持有过这张凭证,知道它作废了不多泄露什么
//   - 凭证不存在、签名不对、只凭一个标识(账号名、凭证的编号、前缀)查到了记录: 一律 ReasonCredentialsInvalid(或者不给原因)。
//     对这些情况区分「不存在」和「已作废 / 账号已删除」= 让人枚举账号和凭证
const (
	ReasonCredentialsMissing   = "CREDENTIALS_MISSING"   // 没带凭证(这个接口要登录)
	ReasonCredentialsMalformed = "CREDENTIALS_MALFORMED" // 凭证的格式不对
	ReasonCredentialsInvalid   = "CREDENTIALS_INVALID"   // 凭证不对(不存在 / 验证不过;不细分)
	ReasonCredentialsRevoked   = "CREDENTIALS_REVOKED"   // 凭证已作废(客户端可以删掉本机的凭证)
	ReasonCredentialsExpired   = "CREDENTIALS_EXPIRED"   // 凭证过期(客户端可以刷新)
	ReasonAccountDeleted       = "ACCOUNT_DELETED"       // 账号已删除
)

// Rejection: 带原因码的「没有认证」(errors.Is(err, ErrUnauthenticated) 为真)。
type Rejection struct {
	Reason string
}

func (e *Rejection) Error() string { return "unauthenticated: " + e.Reason }

func (e *Rejection) Unwrap() error { return ErrUnauthenticated }

// Reject: 认证器返回的「凭证不对」+ 原因码(401,原因码回给客户端)。原因码的写法不对 = 当作没有原因码
// (和直接返回 ErrUnauthenticated 一样)。
func Reject(reason string) error {
	if !ValidReason(reason) {
		return ErrUnauthenticated
	}
	return &Rejection{Reason: reason}
}

// RejectReason: err 里的原因码(不是 Reject 的错误 = "")。
func RejectReason(err error) string {
	var e *Rejection
	if errors.As(err, &e) && ValidReason(e.Reason) {
		return e.Reason
	}
	return ""
}

// ValidReason: 原因码的写法(大写字母开头,大写字母、数字、下划线,最长 63)。
func ValidReason(s string) bool {
	if s == "" || len(s) > 63 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}

// ErrPermissionDenied: 认证了,但级别不够(403)。
var ErrPermissionDenied = errors.New("permission denied")

// Allow: 级别 need 的接口,principal p 能不能调用。nil = 可以;ErrUnauthenticated = 没有登录(401);
// ErrPermissionDenied = 级别不够 / 接口没有登记级别(403)。
func Allow(need Level, p Principal) error {
	switch need {
	case Public:
		return nil
	case SignedIn:
		if p.Level == SignedIn && p.ID != "" {
			return nil
		}
	case Operator:
		if p.Level == Operator {
			return nil
		}
	default:
		return ErrPermissionDenied
	}
	if p.Level == Public || (p.Level == SignedIn && p.ID == "") {
		return ErrUnauthenticated
	}
	return ErrPermissionDenied
}

// MaxLen: 登录者的最大长度(字节)。认证器给的更长 = 认证器的 bug,当成没有认证(401)。
const MaxLen = 256

type key struct{}

// PrincipalFrom: 这个请求的认证结果(没有经过认证 = 匿名)。
func PrincipalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(key{}).(Principal)
	if p.Level == Unset {
		p.Level = Public
	}
	return p
}

// From: 这个请求的登录者(不是登录者 = "")。
func From(ctx context.Context) string {
	if p := PrincipalFrom(ctx); p.Level == SignedIn {
		return p.ID
	}
	return ""
}

// WithPrincipal: ctx 里放进认证结果(运行库的认证门调用;测试 / 自己组装 handler 时也可以用)。
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, key{}, p)
}

// With: ctx 里放进登录者(= WithPrincipal(ctx, {ID: id, Level: SignedIn}))。
func With(ctx context.Context, id string) context.Context {
	return WithPrincipal(ctx, Principal{ID: id, Level: SignedIn})
}

// ---------------------------------------------------------------------------
// 网关的请求头(以前唯一的方式;向后兼容)
// ---------------------------------------------------------------------------

// HeaderEnv: 网关写登录者的请求头的名字。设置了、并且 main 没有注册认证器时,运行库用 GatewayHeader(它)。
const HeaderEnv = "FACTORY_ACTOR_HEADER"

// Header: FACTORY_ACTOR_HEADER 的值(没有设置 = "")。
func Header() string { return strings.TrimSpace(os.Getenv(HeaderEnv)) }

// GatewayHeader: 前面的网关认证了最终用户,把登录者写进请求头 name。请求头的值 = 登录者(SignedIn);没有 = 匿名。
// 只有在网关一定会覆盖(或删除)这个请求头时才能用: 服务直接对外时,调用方可以自己写这个请求头冒充别人。
// 这种方式认不出运营(运营的接口要自己的认证器)。
func GatewayHeader(name string) Authenticator {
	return AuthenticatorFunc(func(_ context.Context, r *http.Request) (Principal, error) {
		v := strings.TrimSpace(r.Header.Get(name))
		if v == "" {
			return Principal{Level: Public}, nil
		}
		if len(v) > MaxLen {
			return Principal{}, ErrUnauthenticated
		}
		return Principal{ID: v, Level: SignedIn}, nil
	})
}

// ---------------------------------------------------------------------------
// 测试环境
// ---------------------------------------------------------------------------

// 测试环境(FACTORY_TEST_ACTOR=1;生产不要设置): 请求头直接指定认证结果,注册的认证器不调用。
// 验收(差分测试、人写的例子)用它扮演任意的登录者 / 运营,不需要知道项目的令牌格式。
const TestEnv = "FACTORY_TEST_ACTOR"

// 测试的请求头(FACTORY_TEST_ACTOR=1 时才认)。
const (
	TestHeader         = "X-Factory-Actor"    // 值 = 登录者
	TestOperatorHeader = "X-Factory-Operator" // 值 = 运营的标识(任意的非空值)
)

// TestEnabled: FACTORY_TEST_ACTOR=1。
func TestEnabled() bool { return os.Getenv(TestEnv) == "1" }

// TestPrincipal: 测试的请求头指定的认证结果(没有指定 = ok false,交给认证器)。
func TestPrincipal(r *http.Request) (Principal, bool) {
	if v := strings.TrimSpace(r.Header.Get(TestOperatorHeader)); v != "" {
		return Principal{ID: v, Level: Operator}, true
	}
	if v := strings.TrimSpace(r.Header.Get(TestHeader)); v != "" && len(v) <= MaxLen {
		return Principal{ID: v, Level: SignedIn}, true
	}
	return Principal{}, false
}
