// Package cart 是购物车聚合(design/cart)的规则: 纯函数,只用 runtime/aggregate。
// 金额是整数日元(规则里没有浮点,⚖️ A3)。
package cart

import (
	"fmt"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

const (
	MaxLines = 20 // 一个购物车最多几行
	MaxQty   = 99 // 一行最多几件
)

// Line: 购物车的一行。
type Line struct {
	SKU       string `json:"sku"`
	Qty       int64  `json:"qty"`
	UnitPrice int64  `json:"unit_price"`
}

// Cart: 购物车的状态(存成 JSON)。
type Cart struct {
	Lines        []Line `json:"lines"`
	LastCheckout []Line `json:"last_checkout,omitempty"` // 最近一次结算的行(订单取消时放回)
	Checkouts    int64  `json:"checkouts,omitempty"`     // 结算过几次
}

// New: 还没有购物车时的初始状态。
func New(aggregate.Env) Cart { return Cart{Lines: []Line{}} }

// CartView: 视图(行、件数、合计)。
type CartView struct {
	Lines []Line `json:"lines"`
	Items int64  `json:"items"`
	Total int64  `json:"total"`
}

func View(c Cart, _ aggregate.Env) CartView {
	v := CartView{Lines: c.Lines}
	if v.Lines == nil {
		v.Lines = []Line{}
	}
	for _, l := range c.Lines {
		v.Items += l.Qty
		v.Total += l.Qty * l.UnitPrice
	}
	return v
}

// LineResult: 改了一行之后的结果(这一行的数量,0 = 没有了;合计)。
type LineResult struct {
	SKU   string `json:"sku"`
	Qty   int64  `json:"qty"`
	Total int64  `json:"total"`
}

func (c Cart) find(sku string) int {
	for i, l := range c.Lines {
		if l.SKU == sku {
			return i
		}
	}
	return -1
}

func (c Cart) total() int64 {
	var t int64
	for _, l := range c.Lines {
		t += l.Qty * l.UnitPrice
	}
	return t
}

func result(c Cart, sku string) LineResult {
	r := LineResult{SKU: sku, Total: c.total()}
	if i := c.find(sku); i >= 0 {
		r.Qty = c.Lines[i].Qty
	}
	return r
}

// withoutLine: 删掉第 i 行(新的切片: 不改调用方的状态)。
func withoutLine(lines []Line, i int) []Line {
	out := make([]Line, 0, len(lines)-1)
	out = append(out, lines[:i]...)
	return append(out, lines[i+1:]...)
}

func qtyLimit(sku string, qty int64) error {
	return aggregate.Reject("QTY_LIMIT", fmt.Sprintf("%s: %d > %d", sku, qty, MaxQty))
}
