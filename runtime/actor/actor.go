// Package actor 是「登录者」: 发出请求的最终用户的标识(聚合命令的 键: 登录者、aggregate.Env.Actor;R7)。
//
// 服务本身不认证最终用户(server 包的 AUTH_MODE 只认调用方的令牌)。最终用户由前面的网关认证,
// 网关把认证过的用户标识放进一个请求头再转给服务。这个请求头的名字由环境变量 FACTORY_ACTOR_HEADER 指定:
//
//	FACTORY_ACTOR_HEADER=X-User-Id   请求头 X-User-Id 的值 = 登录者
//	没有设置                          没有登录者(Actor = ""; 键: 登录者 的 API 返回 UNAUTHENTICATED)
//
// 只有在网关一定会覆盖(或删除)这个请求头时才能设置它: 服务直接对外时,调用方可以自己写这个请求头冒充别人。
// 这是部署的约定,运行时检查不了(和 AUTH_MODE=none 一样,启动时在日志里提醒)。
package actor

import (
	"context"
	"os"
	"strings"

	"connectrpc.com/connect"
)

// HeaderEnv: 登录者所在的请求头的名字(网关写的)。
const HeaderEnv = "FACTORY_ACTOR_HEADER"

// MaxLen: 登录者的最大长度(字节)。超过 = 网关的配置错误或者伪造,当成没有登录者。
const MaxLen = 256

type key struct{}

// From: 这个请求的登录者(没有 = "")。
func From(ctx context.Context) string {
	s, _ := ctx.Value(key{}).(string)
	return s
}

// With: ctx 里放进登录者(测试 / 自己组装 handler 时用)。
func With(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, key{}, actor)
}

// Header: FACTORY_ACTOR_HEADER 的值(没有设置 = "")。
func Header() string { return strings.TrimSpace(os.Getenv(HeaderEnv)) }

// NewInterceptor: FACTORY_ACTOR_HEADER 设置了时,把那个请求头的值放进 ctx;否则什么都不做。
func NewInterceptor() connect.UnaryInterceptorFunc {
	h := Header()
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if h == "" {
				return next(ctx, req)
			}
			if v := strings.TrimSpace(req.Header().Get(h)); v != "" && len(v) <= MaxLen {
				ctx = With(ctx, v)
			}
			return next(ctx, req)
		}
	}
}
