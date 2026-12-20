package cart

import "github.com/MIERAI/api-factory/runtime/aggregate"

// CheckoutInput: CheckoutCart 没有输入(键 = 登录者)。
type CheckoutInput struct{}

// CheckoutResult: 结算的合计和行数。
type CheckoutResult struct {
	Total int64 `json:"total"`
	Lines int   `json:"lines"`
}

// CheckedOut: cart.checked_out 的 data(64 位整数在 protojson 里是字符串)。
type CheckedOut struct {
	CustomerID string        `json:"customer_id"`
	Total      int64         `json:"total,string"`
	Items      []CheckedItem `json:"items"`
}

type CheckedItem struct {
	SKU       string `json:"sku"`
	Qty       int64  `json:"qty"`
	UnitPrice int64  `json:"unit_price,string"`
}

// Checkout: 结算: 发出 cart.checked_out,购物车清空,结算的行记为最近一次结算。
func Checkout(c Cart, _ CheckoutInput, env aggregate.Env) (Cart, CheckoutResult, []aggregate.Event, error) {
	if len(c.Lines) == 0 {
		return c, CheckoutResult{}, nil, aggregate.Reject("EMPTY_CART", "the cart is empty")
	}
	ev := CheckedOut{CustomerID: env.Actor, Total: c.total()}
	for _, l := range c.Lines {
		ev.Items = append(ev.Items, CheckedItem{SKU: l.SKU, Qty: l.Qty, UnitPrice: l.UnitPrice})
	}
	r := CheckoutResult{Total: ev.Total, Lines: len(c.Lines)}
	c.LastCheckout = c.Lines
	c.Lines = []Line{}
	c.Checkouts++
	return c, r, []aggregate.Event{{Type: "cart.checked_out", Payload: ev}}, nil
}
