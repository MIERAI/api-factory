// Package aggregate 是聚合命令(R7, docs/design/r7-aggregates.md)里纯函数可以使用的全部东西:
// 环境(Env)、事件(Event)、业务拒绝(Reject)和确定的随机数(Rand)。
//
// 这个包必须保持「纯」: 只依赖标准库里的 errors 和 time(只用类型,不读时钟),
// 不用浮点、反射、并发、IO,让同一份规则能在服务器、开发机和 WebAssembly(TinyGo)里得到逐字节相同的结果。
// 纯函数闸门允许 import 本包,运行库的其余部分仍然禁止。
package aggregate

import (
	"errors"
	"time"
)

// Env 是工厂交给纯函数的全部「外部」信息。纯函数不能自己读时间、不能自己产生随机数。
type Env struct {
	Now   time.Time // 请求开始的时刻(领域时区);测试时由 X-Factory-Now 固定
	Seed  uint64    // 这次请求的随机种子;写进操作记录,重放时用同一个
	Actor string    // 登录者(认证中间件给的);没有登录 = ""
}

// Rand 返回这次请求的随机数生成器。同一个 Env.Seed 永远得到同一串数。
func (e Env) Rand() *Rand { return NewRand(e.Seed) }

// Event 是纯函数要发出的事件。Type 必须在设计稿的「发出:」里声明过;Payload 必须能用 encoding/json 序列化。
type Event struct {
	Type    string
	Payload any
}

// Rejection 是业务拒绝:状态不变,响应是 FAILED_PRECONDITION + 原因码。
type Rejection struct {
	Code    string // 设计稿里声明过的原因码,例: INSUFFICIENT_COINS
	Message string // 给人看的说明
}

func (r *Rejection) Error() string {
	if r.Message == "" {
		return r.Code
	}
	return r.Code + ": " + r.Message
}

// Reject 返回一个业务拒绝。
func Reject(code, message string) error { return &Rejection{Code: code, Message: message} }

// AsRejection 判断 err 是不是业务拒绝(包括被包装过的)。
func AsRejection(err error) (*Rejection, bool) {
	var r *Rejection
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}
