package command

import (
	"testing"

	"apifactory/factory/ir"
)

// asCols: 没有解析的名字 → 这一行的列(设计编译器解析之后的样子)。
func asCols(x *ir.CmdExpr) {
	if x.Op == "name" {
		x.Op = "col"
	}
	for _, a := range x.Args {
		asCols(a)
	}
}

// 「属于谁」(G13): 并且 连起来的子句里的 列 = 登录者 / 列 = 输入.x(两边可以对调);别的比较不算。
func TestOwnerClauses(t *testing.T) {
	for src, want := range map[string]string{
		"user_id = 登录者 并且 revoked_at 为空":  "user_id=actor",
		"登录者 = user_id":                   "user_id=actor",
		"revoked_at 为空 并且 owner = 输入.uid": "owner=input",
		"revoked_at 为空":                   "",
		"user_id <> 登录者":                  "",
		"n > 输入.k":                        "",
	} {
		x, err := ParseExpr(src, true)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		asCols(x)
		got := ""
		for _, o := range OwnerClauses(x) {
			got += o.Column + "=" + o.Value.Op
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", src, got, want)
		}
	}
}
