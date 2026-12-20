package golang

// 聚合命令 / 聚合读取(R7)的 Go handler: 请求 → (请求编号, 键, 输入的 map)→ 运行时的 aggexec(读、锁、纯函数、
// 写回、防重复提交、操作记录)→ 响应(version + 结果 / 视图的 JSON)。纯函数在规则包里(人或 AI 写),这里只生成外壳。
//
// 每个服务一个 aggregates_gen.go: 聚合的声明(aggexec.Aggregate)。每个 API 一个 <method>_gen.go: 输入的映射、命令 / 读取、
// handler;一个 <method>_examples_gen_test.go: 设计稿的例子直接调用纯函数(和验收的测试入口同一段代码: aggexec.Apply)。

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"apifactory/factory/exits"
	"apifactory/factory/ir"
)

func init() {
	handlerGens["aggregate_command"] = genAggregate
	handlerGens["aggregate_view"] = genAggregate
	handlerGens["aggregate_message"] = genAggregate
}

// aggAlias: 规则包在生成的代码里的名字(包的最后一段 + rules,不和 handler 包里的名字撞)。
func aggAlias(x *ir.Aggregate) string { return path.Base(x.Package) + "rules" }

func aggVar(name string) string { return "agg" + goCamelCase(name) }

// aggInputExpr: 请求字段 → 交给纯函数的值(JSON 化之前的 Go 值)。
func aggInputExpr(f *ir.Field) (string, error) {
	get := "m.Get" + goCamelCase(f.Name) + "()"
	switch {
	case f.List || f.Kind == "message" || f.Kind == "enum":
		return "", fmt.Errorf("aggregate input %s: kind %s is not supported yet", f.Name, f.Kind)
	case f.Kind == "timestamp":
		return get + ".AsTime()", nil
	case f.Kind == "double" || f.Kind == "float":
		return "", fmt.Errorf("aggregate input %s: no floats in rules (A3)", f.Name)
	}
	return get, nil
}

func genAggregate(g *genCtx) (string, error) {
	x := g.api.Aggregate
	if x == nil {
		return "", fmt.Errorf("aggregate: no aggregate in the IR")
	}
	m := g.api.Method
	alias := aggAlias(x)
	g.use(runtimeModule+"/aggexec", "")
	g.use(x.Package, alias)
	var b strings.Builder

	// 输入的映射(handler 和例子的单元测试共用)
	fmt.Fprintf(&b, "// %sInput: 请求 → 交给纯函数的输入(设计稿的输入名 → 值;JSON 化之后解到规则包的输入类型)。\n", lowerFirst(m))
	fmt.Fprintf(&b, "func %sInput(m *%s) map[string]any {\n\tin := map[string]any{}\n", lowerFirst(m), g.pbType(&g.api.Request))
	for _, name := range x.Inputs {
		f := g.api.Request.Field(name)
		if f == nil {
			return "", fmt.Errorf("aggregate input %s is not a request field", name)
		}
		e, err := aggInputExpr(f)
		if err != nil {
			return "", err
		}
		if f.Optional {
			fmt.Fprintf(&b, "\tif m.%s != nil {\n\t\tin[%q] = %s\n\t}\n", goCamelCase(f.Name), f.Name, e)
		} else {
			fmt.Fprintf(&b, "\tin[%q] = %s\n", f.Name, e)
		}
	}
	b.WriteString("\treturn in\n}\n\n")

	// 键
	key := ""
	if x.Kind == "message" {
		kf := g.api.Request.Field(x.Key)
		if kf == nil {
			return "", fmt.Errorf("aggregate key %s is not a message field", x.Key)
		}
		switch {
		case x.KeyType == "text" && (kf.Kind == "int64" || kf.Kind == "int32"):
			g.use("strconv", "")
			key = fmt.Sprintf("key := strconv.FormatInt(int64(m.Get%s()), 10) // 消息的整数 → 文本的键\n", goCamelCase(x.Key))
		default:
			key = fmt.Sprintf("key := m.Get%s()\n", goCamelCase(x.Key))
		}
	} else if x.Key == exits.AggActorKey {
		g.use(runtimeModule+"/actor", "")
		g.use("errors", "")
		key = "key := actor.From(ctx)\n\tif key == \"\" {\n\t\treturn nil, connect.NewError(connect.CodeUnauthenticated, errors.New(\"no signed-in user\"))\n\t}\n"
	} else {
		key = fmt.Sprintf("key := m.Get%s()\n", goCamelCase(x.Key))
	}

	resp := g.pbType(&g.api.Response)
	domain := g.api.ProtoPackage
	if x.Kind == "command" || x.Kind == "message" {
		view := "nil"
		if x.View != "" && x.Kind == "command" {
			view = fmt.Sprintf("aggexec.ViewFunc(%s.%s)", alias, x.View)
		}
		ctor := fmt.Sprintf("aggexec.NewCommand(%q, %s, %s.%s, %v, %s)", m, aggVar(x.Name), alias, x.Func, x.Create, view)
		if len(x.Refs) > 0 {
			refs, err := aggRefsCode(g, x)
			if err != nil {
				return "", err
			}
			ctor = fmt.Sprintf("aggexec.NewCommandRefs(%q, %s, %s.%s, %v, %s, %s)", m, aggVar(x.Name), alias, x.Func, x.Create, view, refs)
		}
		if len(x.Emits) > 0 {
			emits, err := aggEmitsCode(g, x)
			if err != nil {
				return "", err
			}
			g.use(runtimeModule+"/outbox", "")
			ctor += fmt.Sprintf(".WithEmits(outbox.NewWriter(%q), %s)", strings.Split(g.api.ProtoPackage, ".")[0], emits)
		}
		if x.Prepare != "" { // G6: 预处理(原样的输入只在内存里;敏感的输入不参与请求编号的比较)
			fn := "WithPrepareNoRefs"
			if len(x.Refs) > 0 {
				fn = "WithPrepare"
			}
			var names []string
			for _, n := range x.Sensitive {
				names = append(names, strconv.Quote(n))
			}
			ctor = fmt.Sprintf("aggexec.%s(%s, %s.%s, %s)", fn, ctor, alias, x.Prepare, strings.Join(names, ", "))
		}
		what := "命令"
		if x.Kind == "message" {
			what = "消息处理"
		}
		fmt.Fprintf(&b, "// %s: 聚合 %s 的%s(纯函数 %s.%s;不存在时%s)。\nvar %s = %s\n\n",
			aggVar(m), x.Name, what, path.Base(x.Package), x.Func, map[bool]string{true: "新建", false: " NOT_FOUND"}[x.Create], aggVar(m), ctor)
	}
	if x.Kind == "message" {
		g.use(runtimeModule+"/consume", "")
		g.use(runtimeModule+"/message", "")
		g.use("github.com/jackc/pgx/v5", "")
		delete(g.imports, "connectrpc.com/connect")
		df := g.api.Request.Field(x.Dedup)
		if df == nil {
			return "", fmt.Errorf("dedup %s is not a message field", x.Dedup)
		}
		fmt.Fprintf(&b, "// %s %s\n// 聚合消息处理(consume.Handler): 平台在同一个事务里做消息的去重,提交之后才确认;同一个 %s 只执行一次(聚合的请求编号);\n// 业务拒绝 = 确认 + 业务结果 rejected:<原因码>;聚合不存在 / 同一个 %s 不同的内容 = 毒消息\n",
			m, oneLineDoc(g.api.Summary), x.Dedup, x.Dedup)
		fmt.Fprintf(&b, "func (h *Handler) %s(ctx context.Context, tx pgx.Tx, env message.Envelope) error {\n", m)
		fmt.Fprintf(&b, "\tm := &%s{}\n\tif err := message.DecodeData(env, m); err != nil { // 解不开 / 违反契约 = 毒消息\n\t\treturn consume.Poison(err)\n\t}\n", g.pbType(&g.api.Request))
		fmt.Fprintf(&b, "\t%s", key)
		fmt.Fprintf(&b, "\treturn %s.Handle(ctx, tx, aggexec.MessageRequestID(%q, m.Get%s()), key, %sInput(m))\n}\n", aggVar(m), m, goCamelCase(x.Dedup), lowerFirst(m))
		if err := writeAggExamples(g); err != nil {
			return "", err
		}
		return g.header(b.String()), nil
	}
	if x.Kind == "command" {
		fmt.Fprintf(&b, "// %s %s\nfunc (h *Handler) %s(ctx context.Context, req *connect.Request[%s]) (*connect.Response[%s], error) {\n",
			m, oneLineDoc(g.api.Summary), m, g.pbType(&g.api.Request), resp)
		fmt.Fprintf(&b, "\tm := req.Msg\n\t%s", key)
		fmt.Fprintf(&b, "\tout, err := %s.Run(ctx, h.tx, m.GetRequestId(), key, %sInput(m))\n", aggVar(m), lowerFirst(m))
		fmt.Fprintf(&b, "\tif err != nil {\n\t\treturn nil, aggexec.ConnectError(err, %q)\n\t}\n", domain)
		viewField := ""
		if x.View != "" {
			viewField = " View: string(out.View),"
		}
		fmt.Fprintf(&b, "\treturn connect.NewResponse(&%s{Version: out.Version, Result: string(out.Result),%s}), nil\n}\n", resp, viewField)
	} else {
		fmt.Fprintf(&b, "// %s: 聚合 %s 的读取(视图 %s.%s;不存在时%s)。\nvar %s = aggexec.NewView(%q, %s, %s.%s, %v)\n\n",
			aggVar(m), x.Name, path.Base(x.Package), x.Func, map[bool]string{true: "用初始状态", false: " NOT_FOUND"}[x.Create],
			aggVar(m), m, aggVar(x.Name), alias, x.Func, x.Create)
		fmt.Fprintf(&b, "// %s %s\nfunc (h *Handler) %s(ctx context.Context, req *connect.Request[%s]) (*connect.Response[%s], error) {\n",
			m, oneLineDoc(g.api.Summary), m, g.pbType(&g.api.Request), resp)
		fmt.Fprintf(&b, "\tm := req.Msg\n\t_ = %sInput(m) // 读取的输入只有键\n\t%s", lowerFirst(m), key)
		fmt.Fprintf(&b, "\tversion, view, err := %s.Run(ctx, h.tx, key)\n", aggVar(m))
		fmt.Fprintf(&b, "\tif err != nil {\n\t\treturn nil, aggexec.ConnectError(err, %q)\n\t}\n", domain)
		fmt.Fprintf(&b, "\treturn connect.NewResponse(&%s{Version: version, View: string(view)}), nil\n}\n", resp)
	}
	if err := writeAggExamples(g); err != nil {
		return "", err
	}
	return g.header(b.String()), nil
}

func oneLineDoc(s string) string { return strings.Join(strings.Fields(s), " ") }

// writeAggregates: 每个服务一个 aggregates_gen.go(聚合的声明)。没有聚合的服务 → 删掉旧的。
func writeAggregates(svc service, plan *ir.Plan) error {
	p := filepath.Join("internal/handler", svc.Domain, "aggregates_gen.go")
	byName := map[string]*ir.Aggregate{}
	for i := range plan.APIs {
		a := &plan.APIs[i]
		if a.Aggregate != nil && a.ProtoPackage == svc.ProtoPackage && (a.Service == svc.Service || a.Command.Receive != nil) {
			byName[a.Aggregate.Name] = a.Aggregate
		}
	}
	for i := range plan.APIs { // 参考的聚合(R7-2): 同一个包里要有它的声明
		a := &plan.APIs[i]
		if a.Aggregate == nil || a.ProtoPackage != svc.ProtoPackage {
			continue
		}
		for _, r := range a.Aggregate.Refs {
			if r.Ref != nil && byName[r.Ref.Name] == nil {
				byName[r.Ref.Name] = r.Ref
			}
		}
	}
	if len(byName) == 0 {
		_ = os.Remove(p)
		_ = os.Remove(migrateTestPath(svc))
		return nil
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	if err := writeMigrateExamples(svc, names, byName); err != nil {
		return err
	}
	imports := map[string]string{runtimeModule + "/aggexec": "", runtimeModule + "/aggregate": ""}
	var body strings.Builder
	usesTime := false
	for _, n := range names {
		x := byName[n]
		alias := aggAlias(x)
		imports[x.Package] = alias
		migrate := "nil"
		if x.Migrate != "" {
			migrate = alias + "." + x.Migrate
		}
		loc := "nil"
		if x.TimeZone != "" && x.TimeZone != "UTC" {
			loc = fmt.Sprintf("mustLocation(%q)", x.TimeZone)
			usesTime = true
		}
		reasons := make([]string, len(x.Reasons))
		for i, r := range x.Reasons {
			reasons[i] = fmt.Sprintf("%q", r)
		}
		fmt.Fprintf(&body, `// %s: 聚合 %s(状态 %s.%s,结构版本 %d,大小上限 %d 字节)。
var %s = &aggexec.Aggregate[%s.%s]{
	Name: %q, KeyColumn: %q, Schema: %d, MaxBytes: %d,
	New: func(env aggregate.Env) %s.%s { return %s.%s(env) },
	Migrate: %s,
	Reasons: []string{%s},
	Location: %s,
	Rules: %q,
}

`, aggVar(n), n, path.Base(x.Package), x.State, x.Schema, x.MaxBytes, aggVar(n), alias, x.State, n, x.KeyColumn, x.Schema, x.MaxBytes,
			alias, x.State, alias, x.New, migrate, strings.Join(reasons, ", "), loc, x.Package)
	}
	if usesTime {
		imports["time"] = ""
		body.WriteString("func mustLocation(name string) *time.Location {\n\tl, err := time.LoadLocation(name)\n\tif err != nil {\n\t\tpanic(err)\n\t}\n\treturn l\n}\n")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by factory. DO NOT EDIT.\n\npackage %s\n\nimport (\n", svc.Domain)
	b.WriteString(importBlock(imports))
	b.WriteString(")\n\n")
	b.WriteString(body.String())
	return writeGo(p, []byte(b.String()))
}

func migrateTestPath(svc service) string {
	return filepath.Join("internal/handler", svc.Domain, "aggregates_examples_gen_test.go")
}

// writeMigrateExamples: 聚合.yaml 的 迁移例子 → 迁移函数的单元测试(R7-3)。没有 → 删掉旧的。
func writeMigrateExamples(svc service, names []string, byName map[string]*ir.Aggregate) error {
	p := migrateTestPath(svc)
	var body strings.Builder
	for _, n := range names {
		x := byName[n]
		if len(x.MigrateExamples) == 0 || x.Migrate == "" {
			continue
		}
		fmt.Fprintf(&body, "// 聚合 %s 的迁移函数(结构版本 → %d)。\nfunc Test%sMigrateExamples(t *testing.T) {\n\tfor _, ex := range []testkit.MigrateExample{\n", n, x.Schema, goCamelCase(n))
		for _, m := range x.MigrateExamples {
			old, err := jsonText(m.Old)
			if err != nil {
				return err
			}
			nw, err := jsonText(m.New)
			if err != nil {
				return err
			}
			fmt.Fprintf(&body, "\t\t{Name: %q, From: %d, Old: %q, New: %q},\n", m.Name, m.From, old, nw)
		}
		fmt.Fprintf(&body, "\t} {\n\t\tt.Run(ex.Name, func(t *testing.T) { testkit.RunMigrateExample(t, %s.Migrate, ex) })\n\t}\n}\n\n", aggVar(n))
	}
	if body.Len() == 0 {
		_ = os.Remove(p)
		return nil
	}
	src := fmt.Sprintf("// Code generated by factory. DO NOT EDIT.\n\npackage %s\n\nimport (\n\t\"testing\"\n\n\t%q\n)\n\n%s", svc.Domain, runtimeModule+"/testkit", strings.TrimSuffix(body.String(), "\n"))
	return writeGo(p, []byte(src))
}

// writeAggExamples: 设计稿的例子 → 纯函数的单元测试(go test ./internal/...;不经过数据库)。
func writeAggExamples(g *genCtx) error {
	x := g.api.Aggregate
	p := filepath.Join("internal/handler", g.svc.Domain, snake(g.api.Method)+"_examples_gen_test.go")
	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by factory from %s. DO NOT EDIT.\n\npackage %s\n\nimport (\n\t\"testing\"\n\n\t\"google.golang.org/protobuf/encoding/protojson\"\n\n\t%q\n\n\t%s %q\n)\n\n",
		g.api.SpecPath, g.svc.Domain, runtimeModule+"/testkit", g.pbAlias, g.svcPBPath())
	fmt.Fprintf(&b, "// 设计稿的例子直接调用纯函数(和验收的参考模型同一段代码: aggexec 的 Apply)。\nfunc Test%sExamples(t *testing.T) {\n", g.api.Method)
	fmt.Fprintf(&b, "\tfor _, ex := range []testkit.AggExample{\n")
	for _, e := range x.Examples {
		req, err := jsonText(e.Request)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "\t\t{Name: %q, Request: %q, Now: %q, Seed: %d, Actor: %q, Error: %q, Unchanged: %v", e.Name, req, e.Now, e.Seed, e.Actor, e.Error, e.Unchanged)
		for _, kv := range []struct {
			k string
			v any
		}{{"Before", e.Before}, {"Result", e.Result}, {"View", e.View}, {"After", e.After}, {"Refs", refsOrNil(e.Refs)}, {"Emits", emitsOrNil(e)}} { // 固定的顺序: 生成物逐字节确定
			k, v := kv.k, kv.v
			if v == nil {
				continue
			}
			s, err := jsonText(v)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, ", %s: %q", k, s)
		}
		if e.BeforeSchema > 0 {
			fmt.Fprintf(&b, ", BeforeSchema: %d", e.BeforeSchema)
		}
		b.WriteString("},\n")
	}
	b.WriteString("\t} {\n\t\tt.Run(ex.Name, func(t *testing.T) {\n")
	fmt.Fprintf(&b, "\t\t\tvar m %s\n\t\t\tif err := protojson.Unmarshal([]byte(ex.Request), &m); err != nil {\n\t\t\t\tt.Fatalf(\"request: %%v\", err)\n\t\t\t}\n", g.pbType(&g.api.Request))
	fmt.Fprintf(&b, "\t\t\ttestkit.RunAggExample(t, %s, %sInput(&m), ex)\n\t\t})\n\t}\n}\n", aggVar(g.api.Method), lowerFirst(g.api.Method))
	return writeGo(p, []byte(b.String()))
}

// svcPBPath: 这个 API 的 proto Go 包。
func (g *genCtx) svcPBPath() string {
	return modulePath + "/gen/" + strings.ReplaceAll(g.api.ProtoPackage, ".", "/")
}

// jsonText: 值 → JSON 的文字(对象的键排好序)。
func jsonText(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func refsOrNil(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}

func emitsOrNil(e ir.AggExample) any {
	if !e.EmitsSet {
		return nil
	}
	if e.Emits == nil {
		return []ir.AggEmitted{}
	}
	return e.Emits
}

// aggRefsCode: 参考 → []aggexec.Ref 的字面量。
func aggRefsCode(g *genCtx, x *ir.Aggregate) (string, error) {
	var b strings.Builder
	b.WriteString("[]aggexec.Ref{\n")
	for _, r := range x.Refs {
		if r.Ref == nil {
			fmt.Fprintf(&b, "\taggexec.TableRef(%q, %q, %s, %s, %q),\n", r.Name, r.Table, goStrings(r.Columns), goStrings(r.Inputs), r.Missing)
			continue
		}
		ra := aggAlias(r.Ref)
		g.use(r.Ref.Package, ra)
		fmt.Fprintf(&b, "\taggexec.AggregateRef(%q, %s, %s.%s, %q, %q),\n", r.Name, aggVar(r.Ref.Name), ra, r.View, r.Inputs[0], r.Missing)
	}
	b.WriteString("}")
	return b.String(), nil
}

func goStrings(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = fmt.Sprintf("%q", x)
	}
	return "[]string{" + strings.Join(q, ", ") + "}"
}

// aggEmitsCode: 发出 → map[string]aggexec.Emit 的字面量(契约: 种类 / 版本 / 主体 / 字段的 JSON 类型)。
func aggEmitsCode(g *genCtx, x *ir.Aggregate) (string, error) {
	cts := map[string]ir.Contract{}
	for _, ct := range g.api.Command.Contracts {
		cts[ct.Type] = ct
	}
	g.use(runtimeModule+"/message", "")
	var b strings.Builder
	b.WriteString("map[string]aggexec.Emit{\n")
	for _, t := range x.Emits {
		ct, ok := cts[t]
		if !ok {
			return "", fmt.Errorf("emit %s: no contract", t)
		}
		kind := "message.Event"
		if ct.Kind == "command" {
			kind = "message.Command"
		}
		fmt.Fprintf(&b, "\t%q: {Kind: %s, Version: %d, Subject: %q, Fields: []aggexec.Field{\n", t, kind, ct.Version, ct.Subject)
		for _, f := range ct.Message.Fields {
			jt, err := contractJSONType(&f)
			if err != nil {
				return "", fmt.Errorf("emit %s: %w", t, err)
			}
			req := false
			for _, r := range ct.Required {
				req = req || r == f.Name
			}
			fmt.Fprintf(&b, "\t\t{Name: %q, Type: %q, Required: %v},\n", f.Name, jt, req)
		}
		b.WriteString("\t}},\n")
	}
	b.WriteString("}")
	return b.String(), nil
}

// contractJSONType: proto 字段 → protojson 的 JSON 类型(int64 = 十进制字符串)。
func contractJSONType(f *ir.Field) (string, error) {
	switch {
	case f.List:
		return "array", nil
	case f.Kind == "message":
		return "object", nil
	case f.Kind == "int64" || f.Kind == "uint64":
		return "int64", nil
	case f.Kind == "int32" || f.Kind == "uint32":
		return "integer", nil
	case f.Kind == "bool":
		return "boolean", nil
	case f.Kind == "double" || f.Kind == "float":
		return "", fmt.Errorf("field %s: no floats in aggregate events (A3)", f.Name)
	}
	return "string", nil // string / 十进制 / 时间 / 枚举(名字)
}
