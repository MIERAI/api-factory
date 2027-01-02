package golang

// 组合命令(命令工厂 R3-2)的 Go handler: 按顺序的写操作(txn.Op 的列表)交给运行时的事务执行器,一个事务。
// 条件更新 = Cond + Unmet(业务原因码);幂等新建 = Conflict + Created;后面的操作引用前面的返回值 = txn.Later
// (执行到那个操作时才取值)。全部确定性生成,AI 不写。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"apifactory/factory/ir"
)

func init() { handlerGens["command"] = genComposite }

var compositeKinds = map[string]string{"insert": "txn.Insert", "insert_idempotent": "txn.Insert", "update": "txn.Update", "delete": "txn.Delete",
	"update_many": "txn.UpdateMany", "delete_many": "txn.DeleteMany", // G13: 按条件改 / 删多行
	"check": "txn.CheckRow", "upsert": "txn.Upsert"} // G7: 只读的检查 / 新建或更新

// cmdGen: 组合命令 / 消息处理器的操作 → txn.Op 的 Go 代码(两种出口共用)。
type cmdGen struct {
	g    *genCtx
	idx  map[string]int // 操作名 → 第几个(变量 r1, r2 …)
	item *ir.Message    // 每项: 元素的 message(变量 it);nil = 没有 每项
	// R5(状态机): 发出里的 载入.名字(读好的子行的变量);ret = 发出的 return 前面另外的返回值(超时的 Fire: "sm.Fired{…}, ")
	loads map[string]*loadGen
	ret   string
}

func newCmdGen(g *genCtx) *cmdGen {
	cg := &cmdGen{g: g, idx: map[string]int{}}
	for i, op := range g.api.Command.Ops {
		cg.idx[op.Name] = i + 1
	}
	return cg
}

// value: 叶子的表达式 → Go 的值(参数)
func (cg *cmdGen) value(x *ir.CmdExpr) (string, error) {
	g, in := cg.g, &cg.g.api.Request
	switch x.Op {
	case "input":
		f := in.Field(x.Name)
		if f == nil {
			return "", fmt.Errorf("command: 输入.%s is not a request field", x.Name)
		}
		if f.Kind == "enum" {
			m, err := g.compositeEnum(x.Table, x.Column)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%sToDB(m.Get%s())", m.Helper, goCamelCase(f.Name)), nil
		}
		goType, ok := goOfSQL(x.Type)
		if !ok {
			return "", fmt.Errorf("command: 输入.%s: type %s is not supported", x.Name, x.Type)
		}
		return g.reqExpr(f, goType)
	case "ref":
		i, ok := cg.idx[x.Ref]
		if !ok {
			return "", fmt.Errorf("command: %s is not an op", x.Ref)
		}
		return fmt.Sprintf("txn.Later(func() any { return r%d.%s })", i, goCamelCase(x.Name)), nil
	case "const":
		return constLit(x)
	case "now":
		g.use(runtimeModule+"/clock", "")
		return "clock.Now(ctx)", nil
	case "item": // 每项的当前元素(变量 it)
		return cg.itemValue(x)
	case "env": // 消息的 id
		return "env.ID", nil
	case "actor": // 登录者(handler 开头从 ctx 取出: me)
		return "me", nil
	case "operator": // 运营者(G5;handler 开头从 ctx 取出: opr)
		return "opr", nil
	case "flag": // 操作名.已更新 / 操作名.新建(G5): 执行到这个操作时才知道
		i, ok := cg.idx[x.Ref]
		if !ok {
			return "", fmt.Errorf("command: %s is not an op", x.Ref)
		}
		v := "updated"
		switch x.Name {
		case "新建":
			v = "created"
		case "行数": // G13: 更新多行 / 删除多行 碰到了几行
			v = "count"
		}
		return fmt.Sprintf("txn.Later(func() any { return %s%d })", v, i), nil
	case "gen": // 生成.名字(G2): 这次尝试的码(变量 gen<名字>)
		return genVar(x.Name), nil
	case "verified": // 验证.名字(G7): 事务之前核对过的码的字段(变量 vr)
		switch {
		case x.Name == "$method":
			return "vr.Method", nil
		case x.Name == "$tag":
			return "vr.Tag", nil
		case x.Type == "int4":
			return fmt.Sprintf("vr.Int32(%q)", x.Name), nil
		case x.Type == "int8":
			return fmt.Sprintf("vr.Int64(%q)", x.Name), nil
		}
		return fmt.Sprintf("vr.Text(%q)", x.Name), nil
	case "digest", "sign": // 摘要 / 签名摘要(G2): 在 Go 里算
		g.use(runtimeModule+"/secret", "")
		var parts []string
		if x.Op == "sign" {
			parts = append(parts, strconv.Quote(x.Name))
		}
		for _, a := range x.Args {
			v, err := cg.value(a)
			if err != nil {
				return "", err
			}
			parts = append(parts, v)
		}
		if x.Op == "digest" {
			return "secret.Digest(" + parts[0] + ")", nil
		}
		return "secret.MustSign(" + strings.Join(parts, ", ") + ")", nil
	case "today": // 今天: 同一个 clock.Now(ctx) 在领域的时区里的日期
		g.use(runtimeModule+"/localdate", "")
		return fmt.Sprintf("localdate.Today(ctx, %q)", x.Name), nil
	case "now_add": // 现在 ± 时长(G2)
		g.use(runtimeModule+"/clock", "")
		g.use("time", "")
		return fmt.Sprintf("clock.Now(ctx).Add(%s * time.Second)", x.Value), nil
	case "null":
		return "nil", nil
	case "go": // 状态机的生成器自己组装的值(Go 的表达式;不出现在 IR 里)
		return x.Value, nil
	case "if": // 如果 条件 则 a 否则 b(条件只看 输入 / 项 / 常量,在 Go 里算)
		c, err := cg.cond(x.Args[0])
		if err != nil {
			return "", err
		}
		a, err := cg.value(x.Args[1])
		if err != nil {
			return "", err
		}
		b, err := cg.value(x.Args[2])
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("func() any {\n\tif %s {\n\t\treturn %s\n\t}\n\treturn %s\n}()", c, a, b), nil
	}
	return "", fmt.Errorf("command: %s is not a value", x.Op)
}

// expr: 表达式 → txn.Expr 的构造
func (cg *cmdGen) expr(x *ir.CmdExpr) (string, error) {
	switch x.Op {
	case "col":
		return fmt.Sprintf("txn.C(%q)", x.Name), nil
	case "+", "-":
		a, err := cg.expr(x.Args[0])
		if err != nil {
			return "", err
		}
		b, err := cg.expr(x.Args[1])
		if err != nil {
			return "", err
		}
		fn := map[string]string{"+": "Add", "-": "Sub"}[x.Op]
		return fmt.Sprintf("txn.%s(%s, %s)", fn, a, b), nil
	case "*": // 乘(R5): 两边常常都是参数,写明参数的类型(Postgres 推不出 $1 * $2 的类型)
		var parts [2]string
		for i, a := range x.Args {
			s, err := cg.expr(a)
			if err != nil {
				return "", err
			}
			if a.Op != "col" {
				s = fmt.Sprintf("txn.T(%s, %q)", s, a.Type)
			}
			parts[i] = s
		}
		return fmt.Sprintf("txn.Mul(%s, %s)", parts[0], parts[1]), nil
	case "=", "<>", "<", "<=", ">", ">=":
		a, err := cg.expr(x.Args[0])
		if err != nil {
			return "", err
		}
		b, err := cg.expr(x.Args[1])
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("txn.Cmp(%q, %s, %s)", x.Op, a, b), nil
	case "isnull", "notnull": // 列 为空 / 列 不为空(G5)
		a, err := cg.expr(x.Args[0])
		if err != nil {
			return "", err
		}
		fn := map[string]string{"isnull": "IsNull", "notnull": "IsNotNull"}[x.Op]
		return fmt.Sprintf("txn.%s(%s)", fn, a), nil
	case "and":
		var parts []string
		for _, a := range x.Args {
			p, err := cg.expr(a)
			if err != nil {
				return "", err
			}
			parts = append(parts, p)
		}
		return "txn.And(" + strings.Join(parts, ", ") + ")", nil
	}
	v, err := cg.value(x)
	if err != nil {
		return "", err
	}
	return "txn.V(" + v + ")", nil
}

func (cg *cmdGen) col(v ir.CommandVal) (string, error) {
	switch v.Expr.Op {
	case "input", "ref", "const", "now", "item", "env", "actor", "operator", "flag", "null", "if", "go", "gen", "digest", "sign", "now_add", "today", "verified":
		x, err := cg.value(v.Expr)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("{Name: %q, Value: %s},", v.Column, x), nil
	}
	x, err := cg.expr(v.Expr)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("{Name: %q, Expr: %s},", v.Column, x), nil
}

// op: 第 n 个操作 → txn.Op 的字面值;vars = 返回值 / 新建标志的变量,pre = 组装值的语句(可以不传的输入)。
func (cg *cmdGen) op(op ir.CommandOp, n int) (lit string, vars, pre []string, err error) {
	g, in := cg.g, &cg.g.api.Request
	var lines []string
	lines = append(lines, "Kind: "+compositeKinds[op.Kind]+",", fmt.Sprintf("Table: %q,", op.Target()))
	if len(op.Values) > 0 || op.Lock != nil {
		var cs, optional []string
		for _, v := range op.Values {
			if f := in.Field(v.Expr.Name); v.Expr.Op == "input" && f != nil && f.Optional && f.Kind != "enum" { // 不传 = 不写这一列
				goType, ok := goOfSQL(v.Expr.Type)
				if !ok {
					return "", nil, nil, fmt.Errorf("op %s: 输入.%s: type %s is not supported", op.Name, f.Name, v.Expr.Type)
				}
				e, err := g.reqExpr(f, "*"+goType)
				if err != nil {
					return "", nil, nil, err
				}
				optional = append(optional, fmt.Sprintf("if v := %s; v != nil { // 不传 = 不写这一列(默认值)\n\t\tvals%d = append(vals%d, txn.Col{Name: %q, Value: *v})\n\t}", e, n, n, v.Column))
				continue
			}
			c, err := cg.col(v)
			if err != nil {
				return "", nil, nil, fmt.Errorf("op %s: %w", op.Name, err)
			}
			cs = append(cs, c)
		}
		if op.Kind == "update" && op.Lock != nil { // 乐观锁: 版本 + 1
			cs = append(cs, fmt.Sprintf("txn.Incr1(%q),", op.Lock.Column))
		}
		switch {
		case len(optional) > 0:
			pre = append(pre, fmt.Sprintf("vals%d := []txn.Col{ // %s 的值\n%s\n}", n, op.Name, strings.Join(cs, "\n")))
			pre = append(pre, optional...)
			lines = append(lines, fmt.Sprintf("Values: vals%d,", n))
		case len(cs) > 0:
			lines = append(lines, "Values: []txn.Col{\n"+strings.Join(cs, "\n")+"\n},")
		}
	}
	if len(op.Key) > 0 {
		var cs []string
		for _, v := range op.Key {
			c, err := cg.col(v)
			if err != nil {
				return "", nil, nil, fmt.Errorf("op %s: key: %w", op.Name, err)
			}
			cs = append(cs, c)
		}
		lines = append(lines, "Key: []txn.Col{\n"+strings.Join(cs, "\n")+"\n},")
	}
	if op.Lock != nil {
		x, err := cg.value(op.Lock.Expr)
		if err != nil {
			return "", nil, nil, err
		}
		lines = append(lines, fmt.Sprintf("Version: &txn.Col{Name: %q, Value: %s},", op.Lock.Column, x))
	}
	if op.Cond != nil {
		x, err := cg.expr(op.Cond)
		if err != nil {
			return "", nil, nil, fmt.Errorf("op %s: cond: %w", op.Name, err)
		}
		unmet := op.Unmet
		if op.Skip { // 不满足: 跳过(R4): 运行时要一个原因码,生成的代码按 Unmet 跳过
			unmet = "SKIP"
		}
		if op.Many() { // G13: 条件 = 选哪些行(没有原因码: 没有碰到行 = 行数 0)
			lines = append(lines, "Cond: "+x+",")
		} else {
			lines = append(lines, "Cond: "+x+",", fmt.Sprintf("Unmet: %q,", unmet))
		}
	}
	if op.Many() { // G13: 主键的顺序锁行、上限、碰到了几行
		var qs []string
		for _, c := range op.Order {
			qs = append(qs, strconv.Quote(c))
		}
		vars = append(vars, fmt.Sprintf("var count%d int64 // %s: 碰到了几行", n, op.Name))
		lines = append(lines, "Order: []string{"+strings.Join(qs, ", ")+"},", fmt.Sprintf("Limit: %d,", op.Limit), fmt.Sprintf("Count: &count%d,", n))
	}
	if len(op.Conflict) > 0 {
		var qs []string
		for _, c := range op.Conflict {
			qs = append(qs, strconv.Quote(c))
		}
		lines = append(lines, "Conflict: []string{"+strings.Join(qs, ", ")+"},")
	}
	if op.Created {
		vars = append(vars, fmt.Sprintf("var created%d bool // %s: 是否真的插入了(幂等新建)", n, op.Name))
		lines = append(lines, fmt.Sprintf("Created: &created%d,", n))
	}
	if len(op.Returning) > 0 {
		var fields, names, into []string
		for _, c := range op.Returning {
			goType, ok := goOfSQL(c.Type)
			if !ok {
				return "", nil, nil, fmt.Errorf("op %s: returning column %s: type %s is not supported", op.Name, c.Name, c.Type)
			}
			goType = ptr(goType, !c.NotNull)
			if strings.Contains(goType, "time.") {
				g.use("time", "")
			}
			fields = append(fields, fmt.Sprintf("%s %s", goCamelCase(c.Name), goType))
			names = append(names, strconv.Quote(c.Name))
			into = append(into, fmt.Sprintf("&r%d.%s", n, goCamelCase(c.Name)))
		}
		vars = append(vars, fmt.Sprintf("var r%d struct { // %s(%s)的返回值\n%s\n}", n, op.Name, op.Table, strings.Join(fields, "\n")))
		lines = append(lines, "Returning: []string{"+strings.Join(names, ", ")+"},", "Into: []any{"+strings.Join(into, ", ")+"},")
	}
	if op.Kind == "update" || op.Kind == "delete" || op.Kind == "check" {
		msg, err := g.message(op.NotFound)
		if err != nil {
			return "", nil, nil, err
		}
		lines = append(lines, "NotFound: "+msg+",")
		if op.NotFoundCode != "" { // G7: 找不到时 的原因码(错误码: commands_gen.go 的 reasonCodes)
			lines = append(lines, fmt.Sprintf("NotFoundCode: %q,", op.NotFoundCode))
		}
	}
	return fmt.Sprintf("txn.Op{ // %s\n%s\n},", op.Name, strings.Join(lines, "\n")), vars, pre, nil
}

func genComposite(g *genCtx) (string, error) {
	cmd := g.api.Command
	in, out := &g.api.Request, &g.api.Response
	g.use(runtimeModule+"/txn", "")
	cg := newCmdGen(g)
	idx := cg.idx

	var vars, pre, ops []string
	blockVars := map[int][]string{} // 每项 的操作(R5): 循环里的变量
	hasEach := false
	for i, op := range cmd.Ops {
		cg.item = nil
		if op.Each != "" && (op.Only != "" || op.Skip || op.NotFoundSkip) {
			return "", fmt.Errorf("op %s: 每项 的操作不支持 仅当 / 不满足: 跳过 / 找不到时: 跳过", op.Name)
		}
		if op.Each != "" {
			hasEach = true
			lf := in.Field(op.Each)
			if lf == nil || lf.Message == nil {
				return "", fmt.Errorf("op %s: 每项 %s is not a list of messages", op.Name, op.Each)
			}
			cg.item = lf.Message
		}
		lit, v, p, err := cg.op(op, i+1)
		if err != nil {
			return "", err
		}
		if op.Each != "" {
			if len(p) > 0 {
				return "", fmt.Errorf("op %s: optional inputs in a 每项 op are not supported", op.Name)
			}
			blockVars[i] = v
			ops = append(ops, lit)
			continue
		}
		vars, pre, ops = append(vars, v...), append(pre, p...), append(ops, lit)
	}
	cg.item = nil

	var res []string
	for i, o := range cmd.Outputs {
		f := &out.Fields[i]
		n := idx[o.Op]
		if o.Gen != "" { // 生成的码: 原文只在这次的响应里
			res = append(res, fmt.Sprintf("%s: %s,", goCamelCase(f.Name), genVar(o.Gen)))
			continue
		}
		if o.Created {
			res = append(res, fmt.Sprintf("%s: created%d,", goCamelCase(f.Name), n))
			continue
		}
		if o.Updated { // G5: 更新 是否真的更新了
			res = append(res, fmt.Sprintf("%s: updated%d,", goCamelCase(f.Name), n))
			continue
		}
		if o.Count { // G13: 碰到了几行(≤ 上限)
			res = append(res, fmt.Sprintf("%s: int32(count%d),", goCamelCase(f.Name), n))
			continue
		}
		goType, _ := goOfSQL(o.Type)
		goType = ptr(goType, !o.NotNull)
		if f.Kind == "enum" { // 枚举的映射按来源的表.列
			m, err := g.compositeEnum(o.Table, o.Column)
			if err != nil {
				return "", err
			}
			g.enums[f.Name] = m
		}
		e, err := g.resExpr(fmt.Sprintf("r%d.%s", n, goCamelCase(o.Column)), goType, f)
		if err != nil {
			return "", fmt.Errorf("output %s: %w", f.Name, err)
		}
		res = append(res, fmt.Sprintf("%s: %s,", goCamelCase(f.Name), e))
	}

	var b strings.Builder
	var run string // 执行写操作的表达式(返回 error)
	keys := cmd.SignKeys()
	if v := cmd.Verify; v != nil { // 验证(G7): 方式的密钥也在启动时检查
		seen := map[string]bool{}
		for _, k := range keys {
			seen[k] = true
		}
		for _, m := range v.Methods {
			if !seen[m.Key] {
				seen[m.Key] = true
				keys = append(keys, m.Key)
			}
		}
		sort.Strings(keys)
		if v.HasCounter() {
			g.use(runtimeModule+"/clock", "")
		}
		set, err := verifySet(g, v)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "// %s: %s 的码的核对(G7;方式按顺序认,第一个认得这个形状的方式决定结果)\nvar %s = %s\n\n", verifyVar(g.api.Method), g.api.Method, verifyVar(g.api.Method), set)
	}
	if len(keys) > 0 { // 签名摘要 / 验证 的密钥: 服务器启动时检查(读不到 = 不启动)
		g.use(runtimeModule+"/secret", "")
		var qs []string
		for _, k := range keys {
			qs = append(qs, strconv.Quote(k))
		}
		fmt.Fprintf(&b, "func init() { secret.Require(%s) }\n\n", strings.Join(qs, ", "))
	}
	fmt.Fprintf(&b, "// %s %s\nfunc (h *Handler) %s(ctx context.Context, req *connect.Request[%s]) (*connect.Response[%s], error) {\n\tm := req.Msg\n",
		g.api.Method, g.api.Summary, g.api.Method, g.pbType(in), g.pbType(out))
	if len(in.Fields) == 0 { // 没有输入(例: 只用 登录者 和 生成 的码)
		b.WriteString("\t_ = m\n")
	}
	if cmd.UsesActor() { // 登录者: 运行库认证的(访问: 登录者 已经检查过;这里再挡一次没有登录者的调用)
		g.use(runtimeModule+"/actor", "")
		g.use("errors", "")
		b.WriteString("\tme := actor.From(ctx)\n\tif me == \"\" {\n\t\treturn nil, connect.NewError(connect.CodeUnauthenticated, errors.New(\"no signed-in user\"))\n\t}\n")
	}
	if v := cmd.Verify; v != nil { // 验证(G7): 事务之前核对码(不碰数据库);不通过 = 设计稿的原因码和错误码,不带输入的值
		code := in.Field(v.Code)
		if code == nil {
			return "", fmt.Errorf("verify: 输入.%s is not a request field", v.Code)
		}
		fmt.Fprintf(&b, "\tvr, verr := %s.Verify(m.Get%s())\n\tif verr != nil {\n\t\treturn nil, ReasonError(%q, %q)\n\t}\n",
			verifyVar(g.api.Method), goCamelCase(code.Name), v.Invalid.Reason, v.Invalid.Reason+": the code is not valid")
	}
	if cmd.UsesOperator() { // 运营者(G5): 运行库认证的运营(访问: 运营 已经检查过;这里再挡一次别的调用方)
		g.use(runtimeModule+"/actor", "")
		g.use("errors", "")
		b.WriteString("\tp := actor.PrincipalFrom(ctx)\n\tif p.Level != actor.Operator {\n\t\treturn nil, connect.NewError(connect.CodePermissionDenied, errors.New(\"operator only\"))\n\t}\n\topr := p.ID\n")
	}
	if hk := hotKeyLine(g.api); hk != "" { // 热键监控(同时抢: 不确定;docs/design/hotspots.md §5)
		g.use("github.com/MIERAI/api-factory/runtime/metrics", "")
		g.use("fmt", "")
		g.use("time", "")
		fmt.Fprintf(&b, "\t%s\n", hk)
	}
	for _, v := range vars {
		fmt.Fprintf(&b, "\t%s\n", v)
	}
	if len(cmd.Gens) == 0 { // 生成(G2)的码: 组装值的语句要在每次尝试生成码之后(见下面的循环)
		for _, p := range pre {
			fmt.Fprintf(&b, "\t%s\n", p)
		}
	}
	onlyOps := map[string]bool{} // 仅当 / 找不到时: 跳过 的操作可能没有执行: 后面不能引用它的返回值(值是空的)
	for _, op := range cmd.Ops {
		if (op.Only != "" || op.NotFoundSkip) && op.Each == "" {
			onlyOps[op.Name] = true
		}
	}
	for _, op := range cmd.Ops {
		var xs []*ir.CmdExpr
		for _, v := range append(append([]ir.CommandVal{}, op.Values...), op.Key...) {
			xs = append(xs, v.Expr)
		}
		xs = append(xs, op.Cond)
		for _, x := range xs {
			if r := refTo(x, onlyOps); r != "" {
				return "", fmt.Errorf("op %s: %s 有 仅当(可能没有执行),不能引用它的返回值", op.Name, r)
			}
		}
	}
	for _, o := range cmd.Outputs {
		if onlyOps[o.Op] && !o.Created && !o.Updated {
			return "", fmt.Errorf("output %s: %s 有 仅当(可能没有执行),不能输出它的返回值", o.Field, o.Op)
		}
	}
	flow := false // 仅当 / 不满足: 跳过(B4): 按顺序一个个执行(和消息处理器同样的写法)
	for _, op := range cmd.Ops {
		if op.Each == "" && (op.Only != "" || op.Skip || op.NotFoundSkip || op.Updated) {
			flow = true
		}
		if op.Updated {
			fmt.Fprintf(&b, "\tvar updated%d bool // %s: 真的更新了(仅当 / 输出 / 值 用)\n", idx[op.Name], op.Name)
		}
	}
	if hasEach || flow { // 每项(R5): 一个事务里按顺序执行,连续的同一个 每项 的操作 = 一个循环
		g.use("github.com/jackc/pgx/v5", "")
		var body strings.Builder
		for i := 0; i < len(cmd.Ops); {
			op := cmd.Ops[i]
			if op.Each == "" {
				body.WriteString(flowOp(op, i+1, ops[i], idx))
				i++
				continue
			}
			j := i
			for j < len(cmd.Ops) && cmd.Ops[j].Each == op.Each {
				j++
			}
			lf := in.Field(op.Each)
			items := fmt.Sprintf("items%d", i+1)
			if len(op.EachKey) > 0 {
				g.use("slices", "")
				g.use("cmp", "")
				var keys []string
				for _, k := range op.EachKey {
					keys = append(keys, fmt.Sprintf("cmp.Compare(a.Get%s(), b.Get%s())", goCamelCase(k), goCamelCase(k)))
				}
				cmpExpr := keys[0]
				if len(keys) > 1 {
					cmpExpr = "cmp.Or(" + strings.Join(keys, ", ") + ")"
				}
				fmt.Fprintf(&body, "\t\t%s := slices.Clone(m.Get%s())\n\t\tslices.SortStableFunc(%s, func(a, b *%s) int { return %s }) // 按元素的唯一键的顺序执行\n",
					items, goCamelCase(op.Each), items, g.pbType(lf.Message), cmpExpr)
			} else {
				fmt.Fprintf(&body, "\t\t%s := m.Get%s()\n", items, goCamelCase(op.Each))
			}
			fmt.Fprintf(&body, "\t\t// 每项 输入.%s\n\t\tfor _, it := range %s {\n", op.Each, items)
			for k := i; k < j; k++ {
				for _, v := range blockVars[k] {
					fmt.Fprintf(&body, "\t\t\t%s\n", v)
				}
				fmt.Fprintf(&body, "\t\t\tif err := txn.RunIn(ctx, tx,\n%s\n\t\t\t); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n", ops[k])
			}
			body.WriteString("\t\t}\n")
			i = j
		}
		emit, err := cg.emits(cmd.Emits, "\t\t")
		if err != nil {
			return "", err
		}
		run = fmt.Sprintf("h.tx.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {\n%s%s%s\t})", counterIn(cmd), body.String(), emit)
	} else if len(cmd.Emits) > 0 { // 发出(R4): 写操作和 outbox 同一个事务(message.go)
		emit, err := cg.emits(cmd.Emits, "\t\t")
		if err != nil {
			return "", err
		}
		g.use("github.com/jackc/pgx/v5", "")
		run = fmt.Sprintf("h.tx.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {\n%s\t\tif err := txn.RunIn(ctx, tx,\n%s\n\t\t); err != nil {\n\t\t\treturn err\n\t\t}\n%s\t})",
			counterIn(cmd), strings.Join(ops, "\n"), emit)
	} else if cmd.Verify.HasCounter() { // 计数标签(G7): 计数器是第一个写操作(静态的码 = 没有)
		g.use(runtimeModule+"/clock", "")
		run = fmt.Sprintf("h.tx.Run(ctx, append(vr.CounterOps(%q, clock.Now(ctx)),\n%s\n\t)...)", cmd.Verify.Replay.Reason, strings.Join(ops, "\n"))
	} else {
		run = fmt.Sprintf("h.tx.Run(ctx,\n%s\n\t)", strings.Join(ops, "\n"))
	}
	if len(cmd.Gens) == 0 {
		fmt.Fprintf(&b, "\tif err := %s; err != nil {\n\t\treturn nil, writeError(err)\n\t}\n", run)
	} else { // 生成(G2): 每次尝试新的码;唯一约束冲突(码撞了)→ 整个事务用下一个码重来,最多 secret.Attempts 次
		g.use(runtimeModule+"/secret", "")
		var decl, gen []string
		for _, x := range cmd.Gens {
			decl = append(decl, genVar(x.Name))
			gen = append(gen, fmt.Sprintf("\t\tif %s, err = secret.Code(ctx, %q, %d, attempt); err != nil {\n\t\t\treturn nil, connect.NewError(connect.CodeInternal, err)\n\t\t}\n", genVar(x.Name), x.Name, x.Len))
			if x.Prefix != "" { // G5: 固定的前缀
				gen = append(gen, fmt.Sprintf("\t\t%s = %q + %s\n", genVar(x.Name), x.Prefix, genVar(x.Name)))
			}
		}
		for _, p := range pre { // 可以不传的输入的值(G5 之前: 在生成码之前组装,值里的码是空的)
			gen = append(gen, "\t\t"+strings.ReplaceAll(p, "\n", "\n\t")+"\n")
		}
		fmt.Fprintf(&b, "\tvar %s string // 生成的码: 原文只进响应,不进数据库 / 日志\n\tvar err error\n\tfor attempt := 0; attempt < secret.Attempts; attempt++ {\n%s\t\tif err = %s; txn.ReasonOf(err) != txn.Unique {\n\t\t\tbreak\n\t\t}\n\t}\n\tif err != nil {\n\t\treturn nil, writeError(err)\n\t}\n",
			strings.Join(decl, ", "), strings.Join(gen, ""), run)
	}
	fmt.Fprintf(&b, "\treturn connect.NewResponse(&%s{\n%s\n\t}), nil\n}\n", g.pbType(out), strings.Join(res, "\n"))
	return g.header(b.String()), nil
}

// flowOp: 不在 每项 里的一个操作(按顺序执行): 仅当 = 前面的幂等新建真的插入了 / 前面的更新真的更新了才执行;
// 不满足: 跳过 = 条件不成立不是错误(updatedN = false)。
func flowOp(op ir.CommandOp, n int, lit string, idx map[string]int) string {
	var b strings.Builder
	ind := "\t\t"
	if op.Only != "" {
		flag := "created"
		if op.OnlyFlag == "已更新" {
			flag = "updated"
		}
		fmt.Fprintf(&b, "%sif %s%d { // 仅当 %s.%s\n", ind, flag, idx[op.Only], op.Only, op.OnlyFlag)
		ind += "\t"
	}
	var skip, why []string // 不是错误的原因: 不满足: 跳过 / 找不到时: 跳过(G5)
	if op.Skip {
		skip, why = append(skip, "txn.Unmet"), append(why, "条件不成立")
	}
	if op.NotFoundSkip {
		skip, why = append(skip, "txn.NotFound"), append(why, "找不到")
	}
	note := strings.Join(why, " / ") + ": 跳过"
	notSkip := "true"
	if len(skip) > 0 {
		var cs []string
		for _, r := range skip {
			cs = append(cs, "txn.ReasonOf(err) != "+r)
		}
		notSkip = strings.Join(cs, " && ")
	}
	switch {
	case len(skip) > 0 && op.Updated:
		fmt.Fprintf(&b, "%sif err := txn.RunIn(ctx, tx,\n%s\n%s); err == nil {\n%s\tupdated%d = true\n%s} else if %s { // %s\n%s\treturn err\n%s}\n",
			ind, lit, ind, ind, n, ind, notSkip, note, ind, ind)
	case len(skip) > 0:
		fmt.Fprintf(&b, "%sif err := txn.RunIn(ctx, tx,\n%s\n%s); err != nil && %s { // %s\n%s\treturn err\n%s}\n",
			ind, lit, ind, notSkip, note, ind, ind)
	default:
		fmt.Fprintf(&b, "%sif err := txn.RunIn(ctx, tx,\n%s\n%s); err != nil {\n%s\treturn err\n%s}\n", ind, lit, ind, ind, ind)
		switch {
		case op.Updated && op.Many(): // G13: 已更新 = 碰到了至少一行
			fmt.Fprintf(&b, "%supdated%d = count%d > 0\n", ind, n, n)
		case op.Updated:
			fmt.Fprintf(&b, "%supdated%d = true\n", ind, n)
		}
	}
	if op.Only != "" {
		b.WriteString("\t\t}\n")
	}
	return b.String()
}

// refTo: 表达式引用了 ops 里的哪个操作的返回值(没有 = "")。
func refTo(x *ir.CmdExpr, ops map[string]bool) string {
	if x == nil {
		return ""
	}
	if x.Op == "ref" && ops[x.Ref] {
		return x.Ref
	}
	for _, a := range x.Args {
		if r := refTo(a, ops); r != "" {
			return r
		}
	}
	return ""
}

// genVar: 生成.名字 的变量。
func genVar(name string) string { return "gen" + goCamelCase(name) }

// compositeEnum: 表.列 的枚举映射(组合命令写多张表: 不按 API 的表查;newGenCtx 按 表.列 登记)。
func (g *genCtx) compositeEnum(table, column string) (*enumMapping, error) {
	if m, ok := g.enums[table+"."+column]; ok {
		return m, nil
	}
	return nil, fmt.Errorf("command: no enum mapping for %s.%s", table, column)
}

// constLit: 常量 → Go 的字面值(按值的 SQL 类型)。
func constLit(x *ir.CmdExpr) (string, error) {
	switch x.Type {
	case "int2", "int4":
		return "int32(" + x.Value + ")", nil
	case "int8":
		return "int64(" + x.Value + ")", nil
	case "numeric", "text":
		return strconv.Quote(x.Value), nil
	case "bool":
		return x.Value, nil
	}
	return "", fmt.Errorf("command: a constant of type %s is not supported", x.Type)
}

// hotKeyLine: 热键监控(IR 的 HotKeys: 同时抢 = 不确定)→ 每次请求记录写的键(runtime/metrics.HotKey)。
func hotKeyLine(api *ir.API) string {
	if len(api.HotKeys) == 0 {
		return ""
	}
	var parts []string
	for _, f := range api.HotKeys {
		parts = append(parts, "m.Get"+goCamelCase(f)+"()")
	}
	return fmt.Sprintf("defer metrics.HotKey(%q, fmt.Sprint(%s), time.Now()) // 热键监控: 同时抢 = 不确定(写入集中度 → 告警 → 建议分桶)", api.ID, strings.Join(parts, `, "|", `))
}

// verifyVar: 验证的变量名(每个 API 一个)。
func verifyVar(method string) string { return "verify" + method }

// verifySet: 验证(G7)→ verify.Set 的字面值。
func verifySet(g *genCtx, v *ir.Verify) (string, error) {
	g.use(runtimeModule+"/verify", "")
	var fs, ms []string
	for _, f := range v.Fields {
		fs = append(fs, fmt.Sprintf("{Name: %q, Int: %v, Min: %d, Max: %d},", f.Name, f.Type != "text", f.Min, f.Max))
	}
	for _, m := range v.Methods {
		switch m.Kind {
		case "signed":
			ms = append(ms, fmt.Sprintf("verify.Signed{Label: %q, Key: %q, Domain: %q, Path: %q, SigBytes: %d, Bare: %v},", m.Name, m.Key, m.Domain, m.Path, m.SigBytes, m.Bare))
		case "sun":
			window := ""
			if m.Window > 0 {
				window = fmt.Sprintf(", Window: %d", m.Window)
			}
			ms = append(ms, fmt.Sprintf("verify.SUN{Label: %q, Key: %q, Path: %q%s},", m.Name, m.Key, m.Path, window))
		default:
			return "", fmt.Errorf("verify: method %s: kind %q", m.Name, m.Kind)
		}
	}
	return fmt.Sprintf("verify.Set{\n\tFields: []verify.Field{\n%s\n\t},\n\tMethods: []verify.Method{\n%s\n\t},\n}", strings.Join(fs, "\n"), strings.Join(ms, "\n")), nil
}

// counterIn: 按顺序执行(InTx)时的计数器(G7: 计数标签的码 = 第一个写操作;静态的码 = 没有)。
func counterIn(cmd *ir.Command) string {
	if !cmd.Verify.HasCounter() {
		return ""
	}
	return fmt.Sprintf("\t\tif err := txn.RunIn(ctx, tx, vr.CounterOps(%q, clock.Now(ctx))...); err != nil { // 计数器只增不减(重放)\n\t\t\treturn err\n\t\t}\n", cmd.Verify.Replay.Reason)
}
