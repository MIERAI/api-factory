// Package aggfloat: 聚合的纯函数闸门的反例(浮点、time.Now、go 语句、没声明的原因码)。
package aggfloat

import (
	"time"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

type State struct{ Ratio float64 }

func Bad(s State, env aggregate.Env) error {
	_ = time.Since(env.Now).Hours()
	go func() {}()
	if s.Ratio > 0 {
		return aggregate.Reject("DECLARED", "ok")
	}
	return aggregate.Reject("NOPE", "x")
}
