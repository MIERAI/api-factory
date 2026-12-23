package accept

import (
	"reflect"
	"testing"

	"apifactory/factory/command"
	"apifactory/factory/ir"
)

// 带 仅当 的多行操作写的表: 「属于谁」的列(文本)要留几个没有行的主人(零行的覆盖条件造得出来)。
// 没有 仅当 的多行操作、「属于谁」不是文本的列: 不动(照旧)。
func TestGatedManyTables(t *testing.T) {
	owner := func(col string) *ir.CmdExpr {
		return &ir.CmdExpr{Op: "=", Args: []*ir.CmdExpr{{Op: "col", Name: col}, {Op: "actor"}}}
	}
	text := func(name, col string) *command.Table {
		return &command.Table{Name: name, Cols: []command.Column{{Name: "id", Type: "text"}, {Name: col, Type: "text"}}, PK: []string{"id"}}
	}
	e := &progEnv{
		ops: []ir.CommandOp{
			{Name: "close", Kind: "update", Table: "tickets"},
			{Name: "notes", Kind: "delete_many", Table: "notes", Cond: owner("owner_id"), Only: "close", OnlyFlag: "updated"},
			{Name: "tags", Kind: "delete_many", Table: "tags", Cond: owner("owner_id")},
			{Name: "marks", Kind: "update_many", Table: "marks", Cond: owner("owner_no"), Only: "close", OnlyFlag: "updated"},
		},
		cat: map[string]*command.Table{
			"tickets": text("tickets", "owner_id"),
			"notes":   text("notes", "owner_id"),
			"tags":    text("tags", "owner_id"),
			"marks":   {Name: "marks", Cols: []command.Column{{Name: "id", Type: "text"}, {Name: "owner_no", Type: "int8"}}, PK: []string{"id"}},
		},
	}
	want := map[string]map[string]bool{"notes": {"owner_id": true}}
	if got := e.gatedManyTables(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
