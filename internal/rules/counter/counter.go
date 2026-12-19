// Package counter 是计数器聚合(design/counters)的规则: 纯函数,只用 runtime/aggregate。
// 聚合命令(R7)的中立样例: 工厂的外壳测试(状态差分、故障注入、并发)用它,不依赖任何使用者的规则。
package counter

import (
	"fmt"
	"time"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

// Limit: 计数器的上限。
const Limit = 1000

// Counter: 计数器的状态(存成 JSON)。
type Counter struct {
	Value    int64     `json:"value"`
	Adds     int64     `json:"adds"`            // 改过几次
	Notes    []string  `json:"notes,omitempty"` // 备注(只追加;多了会超过大小上限)
	LastRoll int64     `json:"last_roll,omitempty"`
	RolledAt time.Time `json:"rolled_at,omitzero"`
}

// New: 不存在时的初始状态。
func New(aggregate.Env) Counter { return Counter{} }

// View: 视图(备注只给个数)。
type CounterView struct {
	Value int64 `json:"value"`
	Notes int   `json:"notes"`
}

func View(s Counter, _ aggregate.Env) CounterView {
	return CounterView{Value: s.Value, Notes: len(s.Notes)}
}

func check(v int64) error {
	switch {
	case v > Limit:
		return aggregate.Reject("LIMIT_REACHED", fmt.Sprintf("%d > %d", v, Limit))
	case v < 0:
		return aggregate.Reject("BELOW_ZERO", fmt.Sprintf("%d < 0", v))
	}
	return nil
}
