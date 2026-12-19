// Package aggbad: 聚合的纯函数闸门的反例(TestAggregateGate)。
package aggbad

import (
	"crypto/sha256"
	"time"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

type State struct{ Ratio float64 }

func Bad(s State, env aggregate.Env) error {
	_ = sha256.Sum256(nil)
	_ = time.Now()
	go func() {}()
	return aggregate.Reject("NOPE", "x")
}
