package accept

// 按条件改 / 删多行(G13,docs/design/g13-multi-row-writes.md)的验收:
//   - 状态差分: 「属于谁」的列和登录者 / 输入用同一套值(和成对的表一样连起来,command_prog.go 的 load),
//     每个多行的操作的覆盖条件: 碰到 ≥ 1 行 / ≥ 2 行 / 0 行各 ≥ minOutcome 次(漏了「属于谁」、只改了一部分、
//     行数输出错 由每个请求之后的状态 + 响应的比较抓)
//   - 上限: 造「正好超过上限一行」的数据 → TOO_MANY_ROWS、什么都不改;删掉一行(正好到上限)→ 全部改
//   - 并发(burst)另外比较 outbox: 同一个请求同时发,消息的条数 = 串行执行时的条数(仅当: 删两次不重复发)

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"apifactory/factory/command"
	"apifactory/factory/ir"
)

// 多行的操作的覆盖条件(progAim.out)。
const (
	manyRows command.Outcome = "多行" // 碰到了 ≥ 2 行
	noRows   command.Outcome = "零行" // 执行了、一行都没碰到
)

// ownerKeys: 「属于谁」的值的个数(和它连着的表的键的前 ownerKeys 个相同): 少 = 每个人的行多(多行的请求造得出)。
const ownerKeys = 8

// emptyOwners: 带 仅当 的多行操作的表,「属于谁」的值的最后 emptyOwners 个不放行(gatedManyTables)。
const emptyOwners = 2

// limitReps: 上限的检查每个多行的操作做几次(变异的余量 ≥ 3)。
const limitReps = 3

// sampleMany: 请求里 更新多行 / 删除多行 的部分。七成挑一行,「属于谁」= 这一行的人(登录者的话 1/4 换成别人);
// 条件里别的输入取候选值。set = sample 的写请求字段的函数(已经写了的不改)。
func (e *progEnv) sampleMany(op ir.CommandOp, ts *command.TableState, req map[string]any, set func(string, any)) {
	owners := command.OwnerClauses(op.Cond)
	var target command.Row
	free := false
	for _, o := range owners {
		if n, ok := reqName(o.Value); ok && req[n] == nil {
			free = true
		}
	}
	if free && len(ts.Rows) > 0 && e.rnd.Intn(100) < 70 {
		rows := ts.Rows
		if nn := nullRows(ts.Rows, op.Cond); len(nn) > 0 && e.rnd.Intn(4) > 0 {
			rows = nn
			if multi := multiOwner(nn, owners[0].Column); len(multi) > 0 && e.rnd.Intn(2) == 0 { // 有 ≥ 2 行的人(多行)
				rows = multi
			}
		}
		target = rows[e.rnd.Intn(len(rows))]
		for _, o := range owners {
			n, _ := reqName(o.Value)
			v := rawOf(target[o.Column])
			if target[o.Column] == nil {
				continue
			}
			if n == ActorKey && e.rnd.Intn(100) < 25 { // 别人(这个人的行一行都不该碰到)
				v = e.otherActor(fmt.Sprint(v))
			}
			set(n, v)
		}
	}
	for _, name := range command.InputNames(op.Cond) {
		if c := e.condCandidates(name, op, target); len(c) > 0 {
			set(name, c[e.rnd.Intn(len(c))])
		}
	}
}

// manyNullCols: 多行的操作的条件里 列 为空 的列(表.列)。准备数据时多一些为空的行: 一个人的 ≥ 2 行都满足条件。
func (e *progEnv) manyNullCols() map[string]bool {
	out := map[string]bool{}
	for _, op := range e.ops {
		if !op.Many() {
			continue
		}
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			if x.Op == "isnull" && len(x.Args) == 1 && x.Args[0].Op == "col" {
				out[op.Table+"."+x.Args[0].Name] = true
			}
		})
	}
	return out
}

// multiOwner: 「属于谁」的列的值出现 ≥ 2 次的行。
func multiOwner(rows []command.Row, col string) []command.Row {
	n := map[string]int{}
	for _, r := range rows {
		n[fmt.Sprint(r[col])]++
	}
	var out []command.Row
	for _, r := range rows {
		if r[col] != nil && n[fmt.Sprint(r[col])] >= 2 {
			out = append(out, r)
		}
	}
	return out
}

// manyOwnerRoots: 多行的操作的「属于谁」的列(文本)。load 把它们和连着的列(同一个登录者 / 输入)连起来,用同一套值。
func (e *progEnv) manyOwnerRoots() []string {
	var out []string
	for _, op := range e.ops {
		if !op.Many() {
			continue
		}
		for _, o := range command.OwnerClauses(op.Cond) {
			if c := e.cat[op.Table].Col(o.Column); c != nil && c.Type == "text" {
				out = append(out, op.Table+"."+o.Column)
			}
		}
	}
	return out
}

// gatedManyTables: 带 仅当 的多行操作写的表 → 它的「属于谁」的列(文本)。
// 仅当 = 前面的操作真的做了才执行,那个操作多半按同一个主人找另一张表的行;初始状态里每个主人在多行的表里都有行的话,
// 「执行了、一行都没碰到」(零行)造不出来。load 给这些列的值域去掉最后 emptyOwners 个主人: 这几个人在别的表里有行、在这张表里没有。
func (e *progEnv) gatedManyTables() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, op := range e.ops {
		if !op.Many() || op.Only == "" {
			continue
		}
		for _, o := range command.OwnerClauses(op.Cond) {
			if c := e.cat[op.Table].Col(o.Column); c != nil && c.Type == "text" {
				if out[op.Table] == nil {
					out[op.Table] = map[string]bool{}
				}
				out[op.Table][o.Column] = true
			}
		}
	}
	return out
}

// limits: 每个多行的操作: 正好超过上限一行 → TOO_MANY_ROWS、状态不变;删掉一行(正好到上限)→ 成功、全部改。
func (e *progEnv) limits() []Result {
	var results []Result
	for i, op := range e.ops {
		if !op.Many() {
			continue
		}
		for rep := 1; rep <= limitReps; rep++ {
			results = append(results, e.limitCase(i, op, rep)...)
		}
	}
	return results
}

func (e *progEnv) limitCase(i int, op ir.CommandOp, rep int) []Result {
	name := fmt.Sprintf("上限: %s(%d 行)#%d", op.Name, op.Limit, rep)
	fail := func(f string, a ...any) []Result {
		return []Result{diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: fmt.Sprintf(f, a...)})}
	}
	var req map[string]any
	var hit []command.Row
	// 带 仅当 的操作: 前面的操作要先成功(按另一张表的行),随机的初始状态里合适的请求少 → 多换几份初始状态
	tries, finds := 6, 1
	if op.Only != "" {
		tries, finds = 24, 4
	}
	for try := 0; try < tries && req == nil; try++ {
		if try > 0 {
			if err := e.load(); err != nil {
				return fail("初始状态: %v", err)
			}
		}
		for k := 0; k < finds && req == nil; k++ { // 成功、而且碰到了行的请求(一行都没碰到的不能当模板: 换一个再找)
			cand := e.find(progAim{i, command.OK, 0})
			if cand == nil {
				break
			}
			if r := e.run(e.state.Clone(), cand); r.Outcome == command.OK {
				if h := e.state.Matches(e.ops, i, e.inputs(cand), e.now()); len(h) > 0 {
					req, hit = cand, h
				}
			}
		}
	}
	if req == nil || len(hit) == 0 {
		return fail("造不出 %s 碰到行的成功的请求", op.Name)
	}
	ts := e.state.Tables[op.Table]
	ct := ts.T
	h := e.helper[op.Table]
	tmpl := hit[0]
	generated := len(ct.PK) == 1 && ct.Col(ct.PK[0]).Default != nil && ct.Col(ct.PK[0]).Default.Generated
	var added []command.Row // 加的行的主键(之后删掉一行)
	for k := 0; len(hit)+len(added) <= op.Limit && k < op.Limit*3; k++ {
		row := map[string]any{}
		for _, c := range ct.Cols {
			if tmpl[c.Name] == nil || (generated && c.Name == ct.PK[0]) {
				continue
			}
			v := rawOf(tmpl[c.Name])
			if s, ok := v.(string); ok && (contains(ct.PK, c.Name) || uniqueCols(ct)[c.Name]) { // 键 / 唯一的列: 每行不同
				v = fmt.Sprintf("%s-L%d%04d", s, rep, k)
			} else if contains(ct.PK, c.Name) && isIntSQL(c.Type) {
				n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
				v = n + int64(100000*rep+k+1)
			}
			row[c.Name] = v
		}
		if err := h.insertRaw(row); err != nil {
			continue
		}
		key := command.Row{}
		for _, c := range ct.PK {
			key[c] = row[c]
		}
		added = append(added, key)
	}
	db, err := e.readState()
	if err != nil {
		return fail("%v", err)
	}
	e.syncState(db)
	n := len(e.state.Matches(e.ops, i, e.inputs(req), e.now()))
	if n != op.Limit+1 || len(added) == 0 {
		return fail("造不出正好 %d 行(现在 %d 行,加了 %d 行)", op.Limit+1, n, len(added))
	}
	var out []Result
	res, want, _ := e.step(name+": 超过一行 → "+command.TooManyRows+"、什么都不改", clone(req))
	if !(want.Outcome == command.Unmet && want.Reason == command.TooManyRows) {
		res.Passed = false
		res.Detail = fmt.Sprintf("模型的结果不是 %s: %s | %s", command.TooManyRows, outcomeText(want), res.Detail)
	}
	out = append(out, res)
	last := added[len(added)-1] // 删掉一行: 正好到上限
	var conds []string
	var args []any
	for _, c := range ct.PK {
		v := last[c]
		if generated {
			continue
		}
		args = append(args, v)
		conds = append(conds, fmt.Sprintf("%s = $%d", pgx.Identifier{c}.Sanitize(), len(args)))
	}
	if len(conds) == 0 { // 序号的主键: 删掉加的行里主键最大的一行
		pk := pgx.Identifier{ct.PK[0]}.Sanitize()
		conds = append(conds, fmt.Sprintf("%s = (SELECT max(%s) FROM %s)", pk, pk, pgx.Identifier{ct.Name}.Sanitize()))
	}
	if _, err := e.conn.Exec(e.ctx, fmt.Sprintf("DELETE FROM %s WHERE %s", pgx.Identifier{ct.Name}.Sanitize(), strings.Join(conds, " AND ")), args...); err != nil {
		return append(out, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: err.Error()}))
	}
	if db, err = e.readState(); err != nil {
		return append(out, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: err.Error()}))
	}
	e.syncState(db)
	res, want, _ = e.step(name+": 正好到上限 → 全部改", clone(req))
	if want.Outcome == command.OK && (len(want.Ops) <= i || want.Ops[i].Count != op.Limit) {
		res.Passed = false
		res.Detail = fmt.Sprintf("模型碰到的行数不是上限 %d | %s", op.Limit, res.Detail)
	}
	return append(out, res)
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// burstEmits: 并发(burst)之后 outbox 新增的消息 vs 串行执行 s 次的消息(s = 成功的次数;有并发冲突的错误时 ≤)。
func (e *progEnv) burstEmits(req map[string]any, rs []command.ProgResult, s, sMax int) []string {
	if e.msg == nil {
		return nil
	}
	want := 0
	ok := 0
	for _, r := range rs {
		if r.Outcome != command.OK {
			continue
		}
		if ok == s {
			break
		}
		ok++
		want += len(command.RunEmits(e.api.Command, e.inputs(req), e.now(), r.Ops))
	}
	rows, err := e.msg.newRows()
	if err != nil {
		return []string{err.Error()}
	}
	switch {
	case s == sMax && len(rows) != want:
		return []string{fmt.Sprintf("outbox 新增 %d 条消息,串行执行 %d 次是 %d 条(重复发 / 漏发)", len(rows), s, want)}
	case len(rows) > want:
		return []string{fmt.Sprintf("outbox 新增 %d 条消息,多于串行执行 %d 次的 %d 条", len(rows), s, want)}
	}
	return nil
}
