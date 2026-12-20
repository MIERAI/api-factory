package cart

import "github.com/MIERAI/api-factory/runtime/aggregate"

// Cancelled: order.cancelled 的 data(聚合消息处理的输入;64 位整数是字符串)。
type Cancelled struct {
	OrderID    int64  `json:"order_id"`
	CustomerID int64  `json:"customer_id"`
	Reason     string `json:"reason,omitempty"`
}

// RestoreResult: 放回了几行。
type RestoreResult struct {
	Restored int `json:"restored"`
}

// Restore: 订单取消 → 最近一次结算的行放回购物车(已有的 SKU 加数量,最多 99;超过 20 行的丢掉)。
func Restore(c Cart, _ Cancelled, _ aggregate.Env) (Cart, RestoreResult, []aggregate.Event, error) {
	if len(c.LastCheckout) == 0 {
		return c, RestoreResult{}, nil, aggregate.Reject("NOTHING_TO_RESTORE", "no checkout to restore")
	}
	lines := append([]Line{}, c.Lines...)
	if lines == nil {
		lines = []Line{}
	}
	n := 0
	for _, l := range c.LastCheckout {
		found := false
		for i := range lines {
			if lines[i].SKU == l.SKU {
				lines[i].Qty = min(lines[i].Qty+l.Qty, MaxQty)
				found = true
			}
		}
		if !found {
			if len(lines) >= MaxLines {
				continue
			}
			lines = append(lines, l)
		}
		n++
	}
	c.Lines = lines
	c.LastCheckout = nil
	return c, RestoreResult{Restored: n}, nil, nil
}
