package accept

// 验证(G7,docs/design/g7-code-verify.md §5): 码的抽样(签名码 / 计数标签;新旧密钥、篡改、截断、重放)、
// 覆盖条件(不通过 / 计数器的新建 / 前进 / 倒退)、码不落库不进日志的检查。

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"apifactory/factory/command"
	"apifactory/factory/ir"
)

// verifyUIDs: 计数标签的 UID(几个固定的: 同一个标签的计数器前进 / 倒退都造得出)。
var verifyUIDs = []string{"04DE5F1EACC040", "04A1B2C3D4E5F6", "0411223344556F"}

// tagUIDs: 存了 UID 的列(验证.标签)的值域: 上面的几个 + 另外 40 个。
func tagUIDs() []any {
	var out []any
	for _, u := range verifyUIDs {
		out = append(out, u)
	}
	for i := 1; i <= 40; i++ {
		out = append(out, fmt.Sprintf("04%012X", i*0x1F3D5B79))
	}
	return out
}

// tagCols: 一个操作里和 验证.标签 比较 / 写进 的列。
func tagCols(op ir.CommandOp) []string {
	var out []string
	isTag := func(x *ir.CmdExpr) bool { return x != nil && x.Op == "verified" && x.Name == command.TagField }
	for _, k := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
		if isTag(k.Expr) {
			out = append(out, k.Column)
		}
	}
	walkExpr(op.Cond, func(x *ir.CmdExpr) {
		if len(x.Args) == 2 {
			for i, a := range x.Args {
				if isTag(a) && x.Args[1-i].Op == "col" {
					out = append(out, x.Args[1-i].Name)
				}
			}
		}
	})
	return out
}

// codeHost: 码的 URL 的主机(任何主机都认)。
const codeHost = "https://codes.example.test"

// verifyGate: 核对请求里的码(模型的独立实现)。不通过 → 结果 = 设计稿的 不通过(没有执行任何操作)。
func (e *progEnv) verifyGate(req map[string]any) (command.Verified, *command.ProgResult) {
	v := e.api.Command.Verify
	raw, _ := req[v.Code].(string)
	r, ok := command.VerifyCode(v, raw)
	if !ok {
		return r, &command.ProgResult{Outcome: command.Unmet, Failed: -1, Reason: v.Invalid.Reason, Status: v.Invalid.Status,
			Detail: "验证: 不通过"}
	}
	return r, nil
}

// verifyCands: 验证.名字 的候选值(和它比较 / 写进的列: 现有的行的值 + 值域)。
func (e *progEnv) verifyCands(name string) []string {
	var out []string
	add := func(table, col string) {
		if ts := e.state.Tables[table]; ts != nil {
			for _, r := range ts.Rows {
				if r[col] != nil {
					s := fmt.Sprint(r[col])
					out = append(out, s)
					if n, err := strconv.ParseInt(s, 10, 64); err == nil { // 整数: 旁边的值(版本不一致)
						out = append(out, strconv.FormatInt(n+1, 10))
					}
				}
			}
		}
		if h := e.helper[table]; h != nil {
			for _, p := range h.pools[col] {
				out = append(out, fmt.Sprint(p))
			}
		}
	}
	isV := func(x *ir.CmdExpr) bool { return x != nil && x.Op == "verified" && x.Name == name }
	for _, op := range e.ops {
		for _, k := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
			if isV(k.Expr) {
				add(op.Table, k.Column)
			}
		}
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			if len(x.Args) == 2 {
				for i, a := range x.Args {
					if isV(a) && x.Args[1-i].Op == "col" {
						add(op.Table, x.Args[1-i].Name)
					}
				}
			}
		})
	}
	return out
}

// verifyRow: 验证的字段都和同一张表的列比较 / 写进同一张表时,随机一行的那些列(字段名 → 值;没有 → nil)。
// 这张表按 摘要(输入.x) 找行时(例: 凭票确认),第二个结果 = 这一行的原文(输入名 → 原文): 码和票来自同一行,成功的请求才造得出。
func (e *progEnv) verifyRow() (map[string]string, map[string]string) {
	v := e.api.Command.Verify
	var table string
	cols := map[string]string{}
	for _, op := range e.ops {
		bind := func(x *ir.CmdExpr, col string) {
			if x != nil && x.Op == "verified" && cols[x.Name] == "" && (table == "" || table == op.Table) {
				table, cols[x.Name] = op.Table, col
			}
		}
		for _, k := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
			if op.Kind == "check" || op.Kind == "update" || op.Kind == "delete" {
				bind(k.Expr, k.Column)
			}
		}
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			if len(x.Args) == 2 && x.Op == "=" && (op.Kind == "check" || op.Kind == "update") {
				for i, a := range x.Args {
					if x.Args[1-i].Op == "col" {
						bind(a, x.Args[1-i].Name)
					}
				}
			}
		})
	}
	ts := e.state.Tables[table]
	bound := 0
	for _, f := range v.Fields {
		if cols[f.Name] != "" {
			bound++
		}
	}
	if table == "" || ts == nil || len(ts.Rows) == 0 || bound < len(v.Fields) {
		return nil, nil
	}
	r := ts.Rows[e.rnd.Intn(len(ts.Rows))]
	out := map[string]string{}
	for f, c := range cols {
		if r[c] != nil {
			out[f] = fmt.Sprint(r[c])
		}
	}
	plain := map[string]string{}
	for _, op := range e.ops {
		for _, k := range op.Key {
			if in, ok := command.DigestInput(k.Expr); ok && op.Table == table {
				if p, ok := e.pre[fmt.Sprint(r[k.Column])]; ok {
					plain[in] = p
				}
			}
		}
	}
	return out, plain
}

// fieldOK: 码里的字段能写成这个值吗(和 command.codeFields 一致)。
func fieldOK(f ir.VerifyField, s string) bool {
	if f.Type != "text" {
		n, err := strconv.ParseInt(s, 10, 64)
		return err == nil && strconv.FormatInt(n, 10) == s && n >= f.Min && n <= f.Max
	}
	if int64(len(s)) < f.Min || int64(len(s)) > f.Max {
		return false
	}
	return strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

// sampleCode: 一个码(多数合法;旧密钥 3 成;两成坏的: 篡改签名 / 截断 / 不规范的数字 / 别的路径)。
func (e *progEnv) sampleCode(req map[string]any) string {
	v := e.api.Command.Verify
	fields := make([]string, len(v.Fields))
	rowUID := ""                                                         // 那一行登记的 UID(操作里用了 验证.标签)
	if row, plain := e.verifyRow(); row != nil && e.rnd.Intn(100) < 60 { // 全部字段来自同一行(例: 地点和它现在的版本)
		for in, p := range plain {
			req[in] = p
		}
		rowUID = row[command.TagField]
		for i, f := range v.Fields {
			if c := row[f.Name]; c != "" && fieldOK(f, c) {
				fields[i] = c
			}
		}
	}
	for i, f := range v.Fields {
		if fields[i] != "" {
			continue
		}
		var cs []string
		for _, c := range e.verifyCands(f.Name) {
			if fieldOK(f, c) {
				cs = append(cs, c)
			}
		}
		if len(cs) > 0 && e.rnd.Intn(100) < 85 {
			fields[i] = cs[e.rnd.Intn(len(cs))]
			continue
		}
		if f.Type != "text" {
			fields[i] = strconv.FormatInt(f.Min+e.rnd.Int63n(min(f.Max-f.Min+1, 5)), 10)
		} else {
			n := int(max(f.Min, min(f.Max, 6)))
			b := make([]byte, n)
			for j := range b {
				b[j] = "abcdefXYZ019_-"[e.rnd.Intn(14)]
			}
			fields[i] = string(b)
		}
	}
	mi := e.rnd.Intn(len(v.Methods))
	if v.HasCounter() && e.rnd.Intn(3) == 0 { // 计数标签多一些(重放 / 倒退要有状态)
		for i, m := range v.Methods {
			if m.Kind == "sun" {
				mi = i
			}
		}
	}
	m := v.Methods[mi]
	old := e.rnd.Intn(100) < 30
	var code, kind string
	switch m.Kind {
	case "sun":
		if m.Window > 0 {
			var k string
			code, k = e.sampleWindow(m, old, rowUID, fields)
			kind = k
			break
		}
		uid := verifyUIDs[e.rnd.Intn(len(verifyUIDs))]
		last := int64(-1)
		if ts := e.state.Tables[command.CounterTable]; ts != nil {
			var seen []string // 认过的标签(六成用它们: 重放 / 倒退才造得出)
			for _, r := range ts.Rows {
				if fmt.Sprint(r["method"]) == m.Name && slices.Contains(verifyUIDs, fmt.Sprint(r["tag"])) {
					seen = append(seen, fmt.Sprint(r["tag"]))
				}
			}
			if len(seen) > 0 && e.rnd.Intn(100) < 80 {
				uid = seen[e.rnd.Intn(len(seen))]
			}
			if r := findRow(ts, command.Row{"method": m.Name, "tag": uid}); r != nil {
				last, _ = strconv.ParseInt(fmt.Sprint(r["counter"]), 10, 64)
			}
		}
		ctr := last + 1 + int64(e.rnd.Intn(2))
		if last < 0 { // 新的标签: 计数器从 0 ~ 4 开始(之后倒退造得出)
			ctr = int64(e.rnd.Intn(5))
		}
		switch p := e.rnd.Intn(100); {
		case last >= 0 && p < 30: // 重放: 同一个计数
			ctr, kind = last, kindReplay
		case last > 0 && p < 60: // 倒退
			ctr, kind = last-1-int64(e.rnd.Intn(int(min(last, 3)))), kindBack
		}
		code = codeHost + command.IssueTag(m, old, uid, ctr, fields...)
	default:
		body := command.IssueSigned(m, old, fields...)
		code = codeHost + m.Path + body
		if m.Bare && e.rnd.Intn(4) == 0 {
			code = body
		}
	}
	if e.rnd.Intn(100) < 35 { // 坏的码(一半是篡改签名: 不校验签名的实现只在这种码上不同)
		switch k := e.rnd.Intn(8); {
		case k < 4: // 篡改签名的一个字符(不改最后一个: base64 的最后一个字符有不用的位,改了是解码失败、不是签名不对)
			i := len(code) - 2 - e.rnd.Intn(4)
			c := byte('A')
			if code[i] == 'A' {
				c = 'B'
			}
			code = code[:i] + string(c) + code[i+1:]
			kind = fmt.Sprintf("%s%d", kindTamper, mi+1)
		case k == 4: // 截断(少一个字符)/ 多一个字符
			if e.rnd.Intn(2) == 0 {
				code = code[:len(code)-1]
			} else {
				code += "A"
			}
		case k == 5: // 别的路径
			code = strings.Replace(code, m.Path, "/zz/", 1)
		default: // 不规范的数字 / 空的字段
			code = strings.Replace(code, m.Path+fields[0]+".", m.Path+"0"+fields[0]+".", 1)
		}
	}
	if kind != "" {
		if e.kinds == nil {
			e.kinds = map[string]string{}
		}
		e.kinds[code] = kind
	}
	return code
}

// sampleWindow: 可以乱序的计数标签的码: 三分之二接着认过的那些行来(重放 / 晚到的 / 太旧 / 往前走一点 / 跳很多)。
func (e *progEnv) sampleWindow(m ir.VerifyMethod, old bool, rowUID string, fields []string) (code, kind string) {
	uid := rowUID
	if uid == "" || e.rnd.Intn(100) < 15 { // 登记的不是这个 UID
		uid = verifyUIDs[e.rnd.Intn(len(verifyUIDs))]
	}
	ctr := int64(e.rnd.Intn(3 * m.Window)) // 新的行: 从哪里开始都行(之后晚到的、太旧的造得出)
	var rows []command.Row
	if ts := e.state.Tables[command.WindowTable]; ts != nil {
		for _, r := range ts.Rows {
			if fmt.Sprint(r["method"]) == m.Name {
				rows = append(rows, r)
			}
		}
	}
	if len(rows) > 0 && e.rnd.Intn(3) > 0 {
		r := rows[e.rnd.Intn(len(rows))]
		uid, fields = fmt.Sprint(r["tag"]), strings.Split(fmt.Sprint(r["code"]), ".")
		top, _ := strconv.ParseInt(fmt.Sprint(r["counter"]), 10, 64)
		seen, _ := strconv.ParseInt(fmt.Sprint(r["seen"]), 10, 64)
		size := int64(m.Window)
		var used, late []int64
		for d := int64(0); d < size && d <= top; d++ {
			if seen&(1<<d) != 0 {
				used = append(used, top-d)
			} else {
				late = append(late, top-d)
			}
		}
		switch p := e.rnd.Intn(100); {
		case p < 25:
			ctr, kind = used[e.rnd.Intn(len(used))], kindReplay
		case p < 55 && len(late) > 0:
			ctr, kind = late[e.rnd.Intn(len(late))], kindLate
			if e.rnd.Intn(3) == 0 { // 最旧的、还认的那个(边界)
				ctr = late[len(late)-1]
			}
		case p < 75 && top >= size:
			ctr, kind = top-size-int64(e.rnd.Intn(int(min(top-size+1, 2)))), kindBack
		case p < 92:
			ctr = top + 1 + int64(e.rnd.Intn(4))
		default: // 跳过整个窗口(边界: 正好 size)
			ctr = top + size - 1 + int64(e.rnd.Intn(3))
		}
	}
	return codeHost + command.IssueTag(m, old, uid, ctr, fields...), kind
}

// 码的种类(覆盖条件用;sampleCode 记下,runOps 放进结果的 Via)。
const (
	kindTamper = "篡改"  // + 第几个方式: 只改了签名的一个字符(不校验签名的实现只在这种码上不同)
	kindReplay = "#重放" // 计数器 = 上次
	kindBack   = "#倒退" // 计数器 < 上次(乱序: 落后整个窗口以上)
	kindLate   = "#晚到" // 乱序: 比最大的小、窗口里还没用过
)

// 验证的覆盖条件(G7)。
const (
	viaOld                    = "|旧"
	viaAny    command.Outcome = "旧密钥通过"
	viaMethod command.Outcome = "方式通过" // clause = 第几个方式(从 1 开始)
	viaTamper command.Outcome = "篡改签名" // clause = 第几个方式
	viaKind   command.Outcome = "计数器"  // clause 1 = 重放(= 上次),2 = 倒退(< 上次),3 = 晚到的(乱序)
)

// verifyNeeds: 覆盖条件: 码不通过、每种方式认出来、旧的密钥认出来 都要出现。
func (e *progEnv) verifyNeeds() []progAim {
	v := e.api.Command.Verify
	out := []progAim{{op: -1, out: command.Unmet}, {op: -1, out: viaAny}}
	if v.HasCounter() {
		out = append(out, progAim{op: -1, out: viaKind, clause: 1}, progAim{op: -1, out: viaKind, clause: 2})
	}
	if v.Window() > 0 {
		out = append(out, progAim{op: -1, out: viaKind, clause: 3})
	}
	for i := range v.Methods {
		out = append(out, progAim{op: -1, out: viaMethod, clause: i + 1}, progAim{op: -1, out: viaTamper, clause: i + 1})
	}
	return out
}

// leaks: 码不落库、不进日志(敏感)。签名的部分(签名码的最后一段 / 计数标签的 cmac)不能出现在任何表或者服务器日志里。
func (e *progEnv) leaks(after string) []Result {
	var secrets []string
	for _, c := range e.sent {
		var s string
		if i := strings.LastIndex(c, "cmac="); i >= 0 {
			s = c[i+len("cmac="):]
		} else if i := strings.LastIndexAny(c, "./"); i >= 0 {
			s = c[i+1:]
		}
		if len(s) >= 16 {
			secrets = append(secrets, s)
		}
	}
	name := "敏感: 码不落库、不进日志(" + after + " 之后)"
	if len(secrets) == 0 {
		return []Result{diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: "没有发过码"})}
	}
	var problems []string
	rows, err := e.conn.Query(e.ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		return []Result{diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: err.Error()})}
	}
	var tables []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			tables = append(tables, t)
		}
	}
	rows.Close()
	for _, t := range tables {
		var dump string
		q := fmt.Sprintf(`SELECT coalesce(string_agg(x::text, E'\n'), '') FROM %s x`, quoteIdent(t))
		if err := e.conn.QueryRow(e.ctx, q).Scan(&dump); err != nil {
			problems = append(problems, t+": "+err.Error())
			continue
		}
		for _, s := range secrets {
			if strings.Contains(dump, s) {
				problems = append(problems, fmt.Sprintf("表 %s 里有码的签名部分", t))
				break
			}
		}
	}
	logs := 0
	if p := os.Getenv("FACTORY_SERVER_LOG"); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			logs = len(b)
			for _, s := range secrets {
				if strings.Contains(string(b), s) {
					problems = append(problems, "服务器日志里有码的签名部分")
					break
				}
			}
		}
	}
	detail := fmt.Sprintf("码 %d 个 / 表 %d 张 / 日志 %d 字节", len(secrets), len(tables), logs)
	if logs == 0 {
		problems = append(problems, "读不到服务器日志(FACTORY_SERVER_LOG)")
	}
	if len(problems) > 0 {
		return []Result{diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: detail + " | " + strings.Join(problems, " | ")})}
	}
	return []Result{diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: detail})}
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// viaOf: 结果的 Via(验证的方式 / 旧密钥 / 码的种类;覆盖条件用)。
func (e *progEnv) viaOf(req map[string]any, r command.Verified, ok bool) string {
	v := e.api.Command.Verify
	raw, _ := req[v.Code].(string)
	kind := e.kinds[raw]
	if !ok {
		return "!" + kind
	}
	via := ""
	for i, m := range v.Methods {
		if m.Name == r.Method {
			via = strconv.Itoa(i+1) + ":" + m.Name
		}
	}
	if r.Old {
		via += viaOld
	}
	if strings.HasPrefix(kind, "#") {
		via += kind
	}
	return via
}

// hitsVia: 验证的覆盖条件的目标(G7)。
func hitsVia(r command.ProgResult, a progAim) bool {
	switch a.out {
	case viaAny:
		return strings.Contains(r.Via, viaOld)
	case viaMethod:
		return strings.HasPrefix(r.Via, strconv.Itoa(a.clause)+":")
	case viaTamper:
		return r.Via == "!"+kindTamper+strconv.Itoa(a.clause)
	case viaKind:
		return strings.HasSuffix(r.Via, []string{kindReplay, kindBack, kindLate}[a.clause-1])
	}
	return false
}
