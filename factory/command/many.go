package command

// G13(docs/design/g13-multi-row-writes.md): 按条件改 / 删多行 的「属于谁」的子句。设计编译器、验收、性能检查共用。

import "apifactory/factory/ir"

// Owner: 条件里的一个「属于谁」的子句: 列 Column = 登录者 / 输入.x(Value)。
type Owner struct {
	Column string
	Value  *ir.CmdExpr
}

// OwnerClauses: 顶层的 并且 里的 列 = 登录者 / 列 = 输入.x(两边可以对调)。设计编译器、验收、性能检查共用。
func OwnerClauses(cond *ir.CmdExpr) []Owner {
	var out []Owner
	for _, x := range conjunctsOf(cond) {
		if x.Op != "=" || len(x.Args) != 2 {
			continue
		}
		a, b := x.Args[0], x.Args[1]
		if b.Op == "col" {
			a, b = b, a
		}
		if a.Op == "col" && (b.Op == "actor" || b.Op == "input") {
			out = append(out, Owner{Column: a.Name, Value: b})
		}
	}
	return out
}

func conjunctsOf(x *ir.CmdExpr) []*ir.CmdExpr {
	if x == nil {
		return nil
	}
	if x.Op == "and" {
		var out []*ir.CmdExpr
		for _, a := range x.Args {
			out = append(out, conjunctsOf(a)...)
		}
		return out
	}
	return []*ir.CmdExpr{x}
}
