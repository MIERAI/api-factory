package accept

import (
	"slices"
	"time"

	"apifactory/factory/command"
	"apifactory/factory/ir"
)

// 命令里的 今天(现在 在领域的时区里的日期)的造数据。
//
// 别的命令的时钟从 UTC 的零点开始,每个请求走一分钟: 整个运行都在同一天里,而且东边的时区(例: Asia/Tokyo)那几个小时和 UTC 是同一天 ——
// 时区写错、日期取错都看不出来。用到 今天 的命令改成从领域的时区的零点前 todayLead 分钟开始:
// 前面的请求在前一天,第 todayLead 个请求正好在零点,后面的在第二天。UTC 的日期和领域的日期在零点的某一边一定不同(时区不是 UTC 时)。
const todayLead = 25

var todayMidnight = [3]int{2026, 11, 2} // 跨过的零点: 这一天的开始(领域的时区)

func beforeMidnight(zone string) (time.Time, error) {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, err
	}
	return time.Date(todayMidnight[0], time.Month(todayMidnight[1]), todayMidnight[2], 0, 0, 0, 0, loc).Add(-todayLead * time.Minute).UTC(), nil
}

// todayPool: 日期的列的值域: 前两天、前一天、零点之后的那一天。
func todayPool() []any {
	d := time.Date(todayMidnight[0], time.Month(todayMidnight[1]), todayMidnight[2], 0, 0, 0, 0, time.UTC)
	var out []any
	for i := -2; i <= 0; i++ {
		out = append(out, d.AddDate(0, 0, i).Format("2006-01-02"))
	}
	return out
}

// todayZone: 操作里的 今天 的时区(领域只有一个);没有用到 = ""。
func todayZone(ops []ir.CommandOp) string {
	zone := ""
	look := func(x *ir.CmdExpr) {
		if x.Op == "today" && zone == "" {
			zone = x.Name
		}
	}
	for _, op := range ops {
		for _, v := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
			walkExpr(v.Expr, look)
		}
		walkExpr(op.Cond, look)
	}
	return zone
}

// todayCols: 这个操作的表的、和 今天 有关的列(键 / 写进去的值 / 条件里比较的列)。
func todayCols(op ir.CommandOp) []string {
	var out []string
	for _, v := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
		walkExpr(v.Expr, func(x *ir.CmdExpr) {
			if x.Op == "today" {
				out = append(out, v.Column)
			}
		})
	}
	walkExpr(op.Cond, func(x *ir.CmdExpr) {
		if !cmpWordsSet[x.Op] || len(x.Args) != 2 {
			return
		}
		for i, a := range x.Args {
			if a.Op == "col" && x.Args[1-i].Op == "today" {
				out = append(out, a.Name)
			}
		}
	})
	return out
}

// todayRows: 行里按 今天 找得到的那些(键 = 今天 的列是这个请求的日期)。没有用到 今天,或者一行都没有 = 原样。
func (e *progEnv) todayRows(op ir.CommandOp, rows []command.Row) []command.Row {
	keys := op.Key
	if len(keys) == 0 {
		keys = op.Values
	}
	day := map[string]any{}
	for _, k := range keys {
		if k.Expr != nil && k.Expr.Op == "today" {
			if d, err := command.EvalValue(k.Expr, command.Inputs{}, e.now()); err == nil {
				day[k.Column] = d
			}
		}
	}
	if len(day) == 0 {
		return rows
	}
	var out []command.Row
	for _, r := range rows {
		ok := true
		for c, d := range day {
			ok = ok && command.Equal(r[c], d)
		}
		if ok {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return rows
	}
	return out
}

// todayKeys: 表 t 的主键里有 今天 的列时: 主键的候选换成 其他列的候选 × 值域里的每一天(日期的列没有自己的候选),
// 返回准备数据用前几个。没有 = 0。
func (e *progEnv) todayKeys(t string) int {
	pk := e.cat[t].PK
	at := -1
	for _, op := range e.ops {
		if op.Table != t {
			continue
		}
		for _, c := range todayCols(op) {
			if j := indexOf(pk, c); j >= 0 {
				at = j
			}
		}
	}
	if at < 0 || len(e.keys[t]) == 0 {
		return 0
	}
	days := todayPool()
	base := e.keys[t]
	if len(pk) == 1 {
		base = base[:1]
	}
	var keys [][]any
	for _, k := range base {
		for _, d := range days {
			x := slices.Clone(k)
			x[at] = d
			keys = append(keys, x)
		}
	}
	e.keys[t] = keys
	return min(len(keys), entityKeys*len(days))
}

// aimToday: 一半的请求先瞄准一行「今天的行」(更新 / 删除的键里有 今天 和请求的值): 不然前面的操作随机取的值几乎碰不到它,
// 条件不满足(今天已经到上限)造不出来。没有用到 今天 的命令: 什么都不做(随机数的用法不变)。
func (e *progEnv) aimToday(set func(string, any)) {
	for _, op := range e.ops {
		if op.Kind != "update" && op.Kind != "delete" {
			continue
		}
		today, fromReq := false, false
		for _, k := range op.Key {
			_, r := reqName(k.Expr)
			today, fromReq = today || k.Expr.Op == "today", fromReq || r
		}
		ts := e.state.Tables[op.Table]
		if !today || !fromReq || len(ts.Rows) == 0 || e.rnd.Intn(2) == 0 {
			continue
		}
		rows := e.todayRows(op, ts.Rows)
		r := rows[e.rnd.Intn(len(rows))]
		for _, k := range op.Key {
			if n, ok := reqName(k.Expr); ok {
				set(n, rawOf(r[k.Column]))
			}
		}
	}
}
