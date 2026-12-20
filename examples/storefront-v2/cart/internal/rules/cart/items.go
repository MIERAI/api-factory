package cart

import (
	"fmt"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

// ItemInput: AddCartItem / ChangeCartQty / RemoveCartItem 的输入(RemoveCartItem 没有 qty)。
type ItemInput struct {
	SKU string `json:"sku"`
	Qty int64  `json:"qty,omitempty"`
}

// Price: 价目表的一行(参考;表的其他列不用)。
type Price struct {
	SKU    string `json:"sku"`
	Price  int64  `json:"price"`
	Active bool   `json:"active"`
}

// AddRefs: AddCartItem 的参考(找不到时 = 拒绝 PRODUCT_NOT_FOUND,所以这里总是有)。
type AddRefs struct {
	Product *Price `json:"product"`
}

// AddItem: 加一个 SKU(已经有了就加数量,单价换成现在的价格)。
func AddItem(c Cart, in ItemInput, refs AddRefs, _ aggregate.Env) (Cart, LineResult, []aggregate.Event, error) {
	p := refs.Product
	if !p.Active {
		return c, LineResult{}, nil, aggregate.Reject("PRODUCT_INACTIVE", in.SKU+" is not on sale")
	}
	lines := append([]Line{}, c.Lines...)
	if i := c.find(in.SKU); i >= 0 {
		q := lines[i].Qty + in.Qty
		if q > MaxQty {
			return c, LineResult{}, nil, qtyLimit(in.SKU, q)
		}
		lines[i] = Line{SKU: in.SKU, Qty: q, UnitPrice: p.Price}
	} else {
		if len(lines) >= MaxLines {
			return c, LineResult{}, nil, aggregate.Reject("TOO_MANY_LINES", fmt.Sprintf("a cart has at most %d lines", MaxLines))
		}
		if in.Qty > MaxQty {
			return c, LineResult{}, nil, qtyLimit(in.SKU, in.Qty)
		}
		lines = append(lines, Line{SKU: in.SKU, Qty: in.Qty, UnitPrice: p.Price})
	}
	c.Lines = lines
	return c, result(c, in.SKU), nil, nil
}

// ChangeQty: 改数量(0 = 删掉这一行)。
func ChangeQty(c Cart, in ItemInput, _ aggregate.Env) (Cart, LineResult, []aggregate.Event, error) {
	i := c.find(in.SKU)
	switch {
	case i < 0:
		return c, LineResult{}, nil, aggregate.Reject("LINE_NOT_FOUND", in.SKU+" is not in the cart")
	case in.Qty > MaxQty:
		return c, LineResult{}, nil, qtyLimit(in.SKU, in.Qty)
	case in.Qty <= 0:
		c.Lines = withoutLine(c.Lines, i)
	default:
		lines := append([]Line{}, c.Lines...)
		lines[i].Qty = in.Qty
		c.Lines = lines
	}
	return c, result(c, in.SKU), nil, nil
}

// RemoveItem: 删掉一行。
func RemoveItem(c Cart, in ItemInput, _ aggregate.Env) (Cart, LineResult, []aggregate.Event, error) {
	i := c.find(in.SKU)
	if i < 0 {
		return c, LineResult{}, nil, aggregate.Reject("LINE_NOT_FOUND", in.SKU+" is not in the cart")
	}
	c.Lines = withoutLine(c.Lines, i)
	return c, result(c, in.SKU), nil, nil
}
