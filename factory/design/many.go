package design

// 按条件改 / 删多行(G13,docs/design/g13-multi-row-writes.md): 更新多行 / 删除多行 的检查。
//
//	- 作废:
//	    更新多行: sessions
//	    条件: "user_id = 登录者 并且 revoked_at 为空"
//	    设置: { revoked_at: 现在 }
//	    上限: 100
//
// 安全边界(编译时): 条件必须有「属于谁」的子句(顶层的 并且 里的 列 = 登录者 / 列 = 输入.x),这一列是某个索引的第一列;
// 访问: 登录者 的 API 只能按 登录者 选行(不能按输入改别人的行);公开的 API 不能写。上限 1~1000(超过 = 整个回滚)。

import (
	"strings"

	"apifactory/factory/command"
	"apifactory/factory/compiler"
	"apifactory/factory/exits"
	"apifactory/factory/spec"
)

// manyOp: 一个 更新多行 / 删除多行 的操作。norm / mark = compositeOps 里的 值的规范化 / 列写了两次 的检查。
func (c *ctx) manyOp(a *API, op *spec.CommandOp, sc command.Scope, colType func(string) (string, bool), handler bool,
	norm func(what string, x *spec.ColExpr, rowCols bool), mark func(what, col string), e *errs) {
	where := "操作 " + op.Name
	word := "更新多行"
	if op.Kind == "delete_many" {
		word = "删除多行"
	}
	switch {
	case handler:
		e.add(1, "%s: 消息处理器里还不能写 %s(只能用在请求的组合命令里)", where, word)
	case op.Each != "":
		e.add(1, "%s: %s 不能写 每项", where, word)
	case a.Access == "public":
		e.add(1, "%s: 访问: 公开 的 API 不能写 %s(谁都能调用 = 谁都能改别人的行)", where, word)
	}
	if len(op.Key) > 0 || op.Lock != nil || len(op.Conflict) > 0 {
		e.add(1, "%s: %s 不写 键 / 乐观锁(用 条件 选行)", where, word)
	}
	if op.NotFound != "" || op.NotFoundSkip || op.Unmet != "" || op.Skip {
		e.add(1, "%s: %s 不写 找不到时 / 不满足(没有碰到行 = 行数 0,不是错误)", where, word)
	}
	if op.Limit == 0 {
		e.add(1, "%s: %s 要写 上限: N(1~%d;最多改几行。超过 = 整个请求回滚,错误 FAILED_PRECONDITION + %s)", where, word, exits.ManyLimitMax, command.TooManyRows)
	}
	if op.Kind == "delete_many" && len(op.Values) > 0 {
		e.add(1, "%s: 删除多行 不写 设置", where)
	}
	if op.Kind == "update_many" {
		if len(op.Values) == 0 {
			e.add(1, "%s: 更新多行 要写 设置(改什么)", where)
		}
		for j := range op.Values {
			mark("设置", op.Values[j].Column)
			norm("设置", &op.Values[j], true)
		}
	}
	if op.Cond == "" {
		e.add(1, "%s: %s 要写 条件(选哪些行;必须有「属于谁」的子句,例: user_id = 登录者)", where, word)
		return
	}
	tree, err := command.ParseExpr(op.Cond, true)
	if err == nil {
		s2 := sc
		s2.Column = colType
		s2.Flag = nil
		err = command.Resolve(tree, s2, "", "", "")
	}
	if err != nil {
		e.add(1, "%s: 条件: %v", where, err)
		return
	}
	op.Cond = command.Format(tree)
	owners := command.OwnerClauses(tree)
	if len(owners) == 0 {
		e.add(1, "%s: %s 的条件要有「属于谁」的子句: 列 = 登录者 或 列 = 输入.x,和别的子句用 并且 连(防止写成整张表)", where, word)
		return
	}
	if a.Access == "signed_in" {
		byActor := false
		for _, o := range owners {
			byActor = byActor || o.Value.Op == "actor"
		}
		if !byActor {
			e.add(1, "%s: 访问: 登录者 的 API,%s 的条件要有 列 = 登录者(按输入选行 = 能改别人的行;运营的接口用 访问: 运营)", where, word)
		}
	}
	leads, err := compiler.IndexLeads()
	if err != nil {
		e.add(1, "%v", err)
		return
	}
	indexed := false
	var cols []string
	for _, o := range owners {
		cols = append(cols, o.Column)
		indexed = indexed || leads[op.Table][o.Column]
	}
	if !indexed {
		e.add(1, "%s: 「属于谁」的列 %s 要是表 %s 的某个索引的第一列(db/schema: 主键 / 唯一约束 / CREATE INDEX … (%s, …);部分索引不算)。没有索引 = 每次请求扫整张表、锁更多的行",
			where, strings.Join(cols, " / "), op.Table, cols[0])
	}
}
