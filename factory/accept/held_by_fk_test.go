package accept

import (
	"testing"

	"apifactory/factory/command"
	"apifactory/factory/core"
	"apifactory/factory/ir"
)

// 检查的键 = 前面读到的行的外键列(不能为空)→ 一定找得到,不要求覆盖「不存在」。
func TestHeldByFK(t *testing.T) {
	table := func(notNull bool, refTable string) map[string]*command.Table {
		return map[string]*command.Table{
			"tags":   {Name: "tags", Cols: []command.Column{{Name: "venue_id", Type: "text", NotNull: notNull}}, FKs: []command.FK{{Cols: []string{"venue_id"}, RefTable: refTable, RefCols: []string{"venue_id"}}}},
			"venues": {Name: "venues", Cols: []command.Column{{Name: "venue_id", Type: "text", NotNull: true}}},
		}
	}
	ops := func(key *ir.CmdExpr) []ir.CommandOp {
		return []ir.CommandOp{
			{Name: "tag", Kind: "check", Table: "tags"},
			{Name: "venue", Kind: "check", Table: "venues", Key: []ir.CommandVal{{Column: "venue_id", Expr: key}}},
		}
	}
	ref := &ir.CmdExpr{Op: "ref", Ref: "tag", Name: "venue_id"}
	for _, c := range []struct {
		name string
		cat  map[string]*command.Table
		key  *ir.CmdExpr
		want bool
	}{
		{"外键的列", table(true, "venues"), ref, true},
		{"可以为空的外键", table(false, "venues"), ref, false},
		{"指向别的表", table(true, "zones"), ref, false},
		{"那一行的别的列", table(true, "venues"), &ir.CmdExpr{Op: "ref", Ref: "tag", Name: "other"}, false},
		{"输入", table(true, "venues"), &ir.CmdExpr{Op: "input", Name: "venue_id"}, false},
	} {
		e := &progEnv{cat: c.cat, ops: ops(c.key)}
		if got := e.heldByFK(1); got != c.want {
			t.Errorf("%s: %v, 想要 %v", c.name, got, c.want)
		}
	}
}

// 一览的关联: 关联的列 = 不能为空的外键 → 一定找得到。
func TestLookupHeldByFK(t *testing.T) {
	tags := func(notNull bool) *command.Table {
		return &command.Table{Name: "tags", Cols: []command.Column{{Name: "venue_id", Type: "text", NotNull: notNull}},
			FKs: []command.FK{{Cols: []string{"venue_id"}, RefTable: "venues", RefCols: []string{"venue_id"}}}}
	}
	on := func(table string, keys ...core.JoinKey) core.Step {
		return core.Step{Kind: "lookup", Table: table, On: keys}
	}
	key := core.JoinKey{Col: "venue_id", Key: "venue_id"}
	for _, c := range []struct {
		name string
		t    *command.Table
		st   core.Step
		want bool
	}{
		{"外键的列", tags(true), on("venues", key), true},
		{"可以为空", tags(false), on("venues", key), false},
		{"别的表", tags(true), on("zones", key), false},
		{"多一个条件", tags(true), on("venues", key, core.JoinKey{Col: "kind", Key: "kind"}), false},
		{"别的键", tags(true), on("venues", core.JoinKey{Col: "venue_id", Key: "old_id"}), false},
	} {
		if got := fkHolds(c.t, c.st); got != c.want {
			t.Errorf("%s: %v, 想要 %v", c.name, got, c.want)
		}
	}
}
