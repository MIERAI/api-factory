package command

import (
	"fmt"
	"strings"
	"testing"

	"apifactory/factory/ir"
)

func testScope(rowCols bool) Scope {
	cols := map[string]string{"available": "int4", "price": "numeric", "status": "int4", "sku": "text", "n8": "int8", "ok": "bool"}
	sc := Scope{
		Table: "stock",
		Ref: func(op, col string) (string, error) {
			if op == "库存" && col == "id" {
				return "int8", nil
			}
			return "", fmt.Errorf("no %s.%s", op, col)
		},
		Input: func(name string) (string, error) {
			t, ok := map[string]string{"delta": "int4", "big": "int8", "amount": "numeric", "s": "enum", "sku": "text"}[name]
			if !ok {
				return "", fmt.Errorf("no input %s", name)
			}
			return t, nil
		},
		Enum: func(table, col, name string) (string, bool) {
			if col == "status" && name == "HELD" {
				return "1", true
			}
			return "", false
		},
		EnumOf: func(table, col string) bool { return col == "status" },
	}
	if rowCols {
		sc.Column = func(n string) (string, bool) { t, ok := cols[n]; return t, ok }
	}
	return sc
}

func TestConditions(t *testing.T) {
	ok := map[string]string{ // 设计稿的写法 → 规范化之后(spec)
		"available + 输入.delta >= 0":           "available + 输入.delta >= 0",
		"available>=输入.delta":                 "available >= 输入.delta",
		"status = HELD 并且 available - 1 >= 0": "status = 1 并且 available - 1 >= 0",
		"status = 输入.s":                       "status = 输入.s",
		"price >= 输入.amount":                  "price >= 输入.amount",
		"price + 1.5 > 0":                     "price + 1.5 > 0",
		"sku <> 'x''y'":                       "sku <> 'x''y'",
		"available > -1":                      "available > -1",
	}
	for src, want := range ok {
		x, err := ParseExpr(src, true)
		if err == nil {
			err = Resolve(x, testScope(true), "", "", "")
		}
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := Format(x); got != want {
			t.Errorf("%s: got %q, want %q", src, got, want)
		}
	}
	bad := map[string]string{
		"输入.delta >= 0":         "要用到这一行的列",
		"sku > 'a'":             "只能用 = / <>",
		"status = 3":            "写值名",
		"status = DONE":         "不是枚举",
		"available >= 输入.big":   "比对方(int4)宽",
		"available + sku > 0":   "加减只用于",
		"available = 输入.amount": "", // int 和 numeric 可以比较
		"available >= ":         "不完整",
		"available ~ 1":         "无法识别",
		"nope > 1":              "至少要有一个列",
		"available + 输入.x > 0":  "no input",
		"库存.id > 1 或者 x":        "多余",
	}
	for src, want := range bad {
		x, err := ParseExpr(src, true)
		if err == nil {
			err = Resolve(x, testScope(true), "", "", "")
		}
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", src, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want error containing %q, got %v", src, want, err)
		}
	}
}

func TestValues(t *testing.T) {
	cases := []struct {
		src, want, col string
		rowCols        bool
		bad            string
	}{
		{"available + 输入.delta", "int4", "int4", true, ""},
		{"库存.id", "int8", "int8", false, ""},
		{"现在", "timestamptz", "timestamptz", false, ""},
		{"HELD", "", "enum:stock.status", false, ""},
		{"available", "", "int4", false, "不能引用列"},
		{"库存.id", "", "int4", false, "不能写进"},
		{"输入.amount", "", "int4", false, "不能写进"},
		{"其他.id", "", "int8", false, "no 其他.id"},
	}
	for _, c := range cases {
		x, err := ParseExpr(c.src, false)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		wt, wc := "", ""
		if strings.HasPrefix(c.col, "enum:") {
			wt, wc = "stock", "status"
		}
		err = Resolve(x, testScope(c.rowCols), c.col, wt, wc)
		switch {
		case c.bad == "" && err != nil:
			t.Errorf("%s: %v", c.src, err)
		case c.bad != "" && (err == nil || !strings.Contains(err.Error(), c.bad)):
			t.Errorf("%s: want error %q, got %v", c.src, c.bad, err)
		case c.bad == "" && c.want != "" && x.Type != c.want:
			t.Errorf("%s: type %s, want %s", c.src, x.Type, c.want)
		}
	}
	// spec 的写法(枚举已经是数据库值)在编译器里重新解析: 不需要 Enum
	x, _ := ParseExpr("status = 1", true)
	sc := testScope(true)
	sc.Enum = nil
	if err := Resolve(x, sc, "", "", ""); err != nil {
		t.Errorf("normalized enum: %v", err)
	}
}

// 模型: 条件更新的判定顺序、SET 用更新之前的值、幂等新建、后面的操作引用前面的返回值、失败时状态不变。
func TestRun(t *testing.T) {
	stock := &Table{Name: "stock", PK: []string{"sku"}, Uniques: [][]string{{"sku"}},
		Cols: []Column{{Name: "sku", Type: "text", NotNull: true}, {Name: "n", Type: "int4", NotNull: true}, {Name: "version", Type: "int4", NotNull: true}}}
	logs := &Table{Name: "logs", PK: []string{"id"}, Uniques: [][]string{{"id"}, {"ref"}},
		Cols: []Column{{Name: "id", Type: "int8", NotNull: true, Default: &Default{Generated: true}}, {Name: "sku", Type: "text", NotNull: true}, {Name: "ref", Type: "text"}}}
	st := &State{Tables: map[string]*TableState{
		"stock": {T: stock, Rows: []Row{{"sku": "A", "n": "5", "version": "1"}}},
		"logs":  {T: logs},
	}}
	in := func(n string) *ir.CmdExpr {
		return &ir.CmdExpr{Op: "input", Name: n, Type: map[string]string{"sku": "text", "d": "int4", "v": "int4", "ref": "text"}[n]}
	}
	col := func(n string) *ir.CmdExpr { return &ir.CmdExpr{Op: "col", Name: n, Type: "int4"} }
	sum := &ir.CmdExpr{Op: "+", Type: "int4", Args: []*ir.CmdExpr{col("n"), in("d")}}
	upd := ir.CommandOp{Name: "扣", Kind: "update", Table: "stock",
		Key:    []ir.CommandVal{{Column: "sku", Type: "text", Expr: in("sku")}},
		Values: []ir.CommandVal{{Column: "n", Type: "int4", Expr: sum}},
		Lock:   &ir.CommandVal{Column: "version", Type: "int4", Expr: in("v")},
		Cond:   &ir.CmdExpr{Op: ">=", Args: []*ir.CmdExpr{sum, {Op: "const", Value: "0", Type: "int4"}}}, Unmet: "LOW"}
	ins := ir.CommandOp{Name: "记", Kind: "insert_idempotent", Table: "logs", Conflict: []string{"ref"},
		Values: []ir.CommandVal{{Column: "sku", Type: "text", Expr: &ir.CmdExpr{Op: "ref", Ref: "扣", Name: "sku", Type: "text"}}, {Column: "ref", Type: "text", Expr: in("ref")}}}
	ops := []ir.CommandOp{upd, ins}
	run := func(sku string, d, v int, ref string) ProgResult {
		return st.Run(ops, Inputs{"sku": sku, "d": d, "v": v, "ref": ref}, "2026-11-22T00:00:00Z")
	}
	if r := run("Z", -1, 1, "r1"); r.Outcome != NotFound || r.Failed != 0 {
		t.Errorf("missing: %+v", r)
	}
	if r := run("A", -9, 2, "r1"); r.Outcome != Conflict { // 版本 先于 条件
		t.Errorf("stale version + unmet: %+v", r)
	}
	if r := run("A", -9, 1, "r1"); r.Outcome != Unmet || r.Reason != "LOW" || r.Code() != "FAILED_PRECONDITION" {
		t.Errorf("unmet: %+v", r)
	}
	r := run("A", -5, 1, "r1")
	if r.Outcome != OK || r.Ops[0].Row["n"] != "0" || r.Ops[0].Row["version"] != "2" || !r.Ops[1].Created || r.Ops[1].Row["sku"] != "A" {
		t.Fatalf("ok: %+v", r)
	}
	if r := run("A", 0, 2, "r1"); r.Outcome != OK || r.Ops[1].Created { // 幂等命中: 已有的行
		t.Errorf("hit: %+v", r)
	}
	if n := len(st.Tables["logs"].Rows); n != 1 {
		t.Errorf("logs: %d rows", n)
	}
	before := st.Tables["stock"].Rows[0]["n"]
	if r := run("A", -1, 3, "r2"); r.Outcome != Unmet { // n = 0: 失败 → 状态不变
		t.Errorf("unmet at 0: %+v", r)
	}
	if st.Tables["stock"].Rows[0]["n"] != before || len(st.Tables["logs"].Rows) != 1 {
		t.Error("a failed command changed the state")
	}
	big := run("A", 2147483647, 3, "r3") // 0 + max = max: 没有溢出
	over := st.Clone().Run(ops, Inputs{"sku": "A", "d": 1, "v": 4, "ref": "r4"}, "2026-11-22T00:00:00Z")
	if big.Outcome != OK || over.Outcome != Check {
		t.Errorf("int4 overflow: %s %s", big.Outcome, over.Outcome)
	}
}

// 登录者: 只有 Scope.Actor 时能写(请求的命令);类型是文本;模型从 输入的 ActorInput 读,没有 = 错误。
func TestActorValue(t *testing.T) {
	x, err := ParseExpr(ActorWord, false)
	if err != nil {
		t.Fatal(err)
	}
	sc := testScope(false)
	if err := Resolve(x, sc, "text", "", ""); err == nil || !strings.Contains(err.Error(), ActorWord) {
		t.Errorf("没有 Scope.Actor: err = %v", err)
	}
	sc.Actor = true
	if err := Resolve(x, sc, "text", "", ""); err != nil || x.Op != "actor" || x.Type != "text" {
		t.Errorf("登录者: %v %+v", err, x)
	}
	x, _ = ParseExpr(ActorWord, false)
	if err := Resolve(x, sc, "int4", "", ""); err == nil {
		t.Error("登录者 写进整数的列: 应该报错")
	}
	cmd := &ir.Command{Op: "composite", Ops: []ir.CommandOp{{Kind: "insert", Table: "t", Values: []ir.CommandVal{{Column: "owner", Expr: &ir.CmdExpr{Op: "actor", Type: "text"}}}}}}
	if !cmd.UsesActor() {
		t.Error("Command.UsesActor")
	}
}

// G2: 生成 / 摘要 / 签名摘要 / 现在 ± 时长。
func TestG2Values(t *testing.T) {
	sc := testScope(false)
	sc.Actor = true
	sc.Gen = func(n string) bool { return n == "code" }
	ok := map[string][2]string{ // 写法 → 规范化之后, 列的类型
		"生成.code":     {"生成.code", "text"},
		"摘要(生成.code)": {"摘要(生成.code)", "text"},
		"摘要（输入.sku）":  {"摘要(输入.sku)", "text"},
		"签名摘要(TRANSFER_KEY, 'v1', 登录者, 生成.code)": {"签名摘要(TRANSFER_KEY, 'v1', 登录者, 生成.code)", "text"},
		"现在 + 24 小时":        {"now() + 86400 秒", "timestamptz"},
		"现在+15分钟":           {"now() + 900 秒", "timestamptz"},
		"now() - 1 天 + 2 秒": {"now() - 86398 秒", "timestamptz"},
		"now() + 86400 秒":   {"now() + 86400 秒", "timestamptz"},
	}
	for src, want := range ok {
		x, err := ParseExpr(src, false)
		if err == nil {
			err = Resolve(x, sc, want[1], "", "")
		}
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := Format(x); got != want[0] {
			t.Errorf("%s: %q, want %q", src, got, want[0])
		}
		y, err := ParseExpr(Format(x), false) // spec 的写法再读一遍
		if err != nil || Resolve(y, sc, want[1], "", "") != nil || Format(y) != want[0] {
			t.Errorf("%s: round trip %v", src, err)
		}
	}
	bad := map[string]string{
		"生成.other":            "没有声明",
		"摘要(生成.code, 输入.sku)": "只有一个值",
		"签名摘要(key, 生成.code)":  "环境变量的名字",
		"签名摘要(K, available)":  "只能写",
		"摘要(输入.delta)":        "要是文本",
		"摘要(1)":               "常量写成",
		"24 小时":               "时长只能写在",
		"输入.delta + 1 小时":     "时长只能写在",
		"签名摘要(TRANSFER_KEY)":  "签名摘要 写成",
		"摘要 生成.code":          "摘要 写成",
	}
	for src, want := range bad {
		x, err := ParseExpr(src, false)
		if err == nil {
			err = Resolve(x, sc, "text", "", "")
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", src, err, want)
		}
	}
	noGen := testScope(false) // 消息处理 / 状态机: 没有 生成
	for _, src := range []string{"生成.code", "摘要(输入.sku)", "现在 + 1 小时"} {
		x, err := ParseExpr(src, false)
		if err == nil {
			err = Resolve(x, noGen, "text", "", "")
		}
		if err == nil {
			t.Errorf("%s: want an error without 生成", src)
		}
	}
}

// G2: 参考模型的 摘要 / 签名摘要 / 现在 ± 时长 / 生成 的重来。
func TestG2Model(t *testing.T) {
	x, _ := ParseExpr("签名摘要(K, 'v1', 输入.c)", false)
	v, err := EvalValue(x, Inputs{"c": "ABC"}, "2026-11-02T00:00:00Z")
	if err != nil || v != secretSign("K", "v1", "ABC") {
		t.Fatalf("sign %v %v", v, err)
	}
	y, _ := ParseExpr("现在 + 1 小时", false)
	v, err = EvalValue(y, nil, "2026-11-02T00:00:00Z")
	if err != nil || v != "2026-11-02T01:00:00Z" {
		t.Fatalf("now_add %v %v", v, err)
	}
	if n, ok := DigestInput(x); !ok || n != "c" {
		t.Fatalf("digest input %q", n)
	}
}

// 仅当 / 不满足: 跳过(G4,B4): 请求的组合命令也生效 —— 幂等命中时 仅当 的更新不做;跳过的条件不成立不是失败。
func TestRunOnlyAndSkip(t *testing.T) {
	links := &Table{Name: "links", PK: []string{"a"}, Uniques: [][]string{{"a"}},
		Cols: []Column{{Name: "a", Type: "text", NotNull: true}}}
	counts := &Table{Name: "counts", PK: []string{"k"}, Uniques: [][]string{{"k"}},
		Cols: []Column{{Name: "k", Type: "text", NotNull: true}, {Name: "n", Type: "int4", NotNull: true}}}
	st := &State{Tables: map[string]*TableState{
		"links":  {T: links},
		"counts": {T: counts, Rows: []Row{{"k": "c", "n": "0"}}},
	}}
	in := &ir.CmdExpr{Op: "input", Name: "a", Type: "text"}
	n := &ir.CmdExpr{Op: "col", Name: "n", Type: "int4"}
	one := &ir.CmdExpr{Op: "const", Value: "1", Type: "int4"}
	key := []ir.CommandVal{{Column: "k", Type: "text", Expr: &ir.CmdExpr{Op: "const", Value: "c", Type: "text"}}}
	ops := []ir.CommandOp{
		{Name: "甲", Kind: "insert_idempotent", Table: "links", Conflict: []string{"a"}, Values: []ir.CommandVal{{Column: "a", Type: "text", Expr: in}}},
		{Name: "加", Kind: "update", Table: "counts", Only: "甲", OnlyFlag: "新建", Key: key,
			Values: []ir.CommandVal{{Column: "n", Type: "int4", Expr: &ir.CmdExpr{Op: "+", Type: "int4", Args: []*ir.CmdExpr{n, one}}}},
			Cond:   &ir.CmdExpr{Op: "<", Args: []*ir.CmdExpr{n, {Op: "const", Value: "2", Type: "int4"}}}, Unmet: "LIMIT"},
		{Name: "减", Kind: "update", Table: "counts", Key: key, Skip: true,
			Values: []ir.CommandVal{{Column: "n", Type: "int4", Expr: n}},
			Cond:   &ir.CmdExpr{Op: ">", Args: []*ir.CmdExpr{n, {Op: "const", Value: "5", Type: "int4"}}}, Unmet: "SKIP"},
	}
	run := func(a string) ProgResult { return st.Run(ops, Inputs{"a": a}, "2026-11-22T00:00:00Z") }
	if r := run("x"); r.Outcome != OK || !r.Ops[1].Ran || r.Ops[2].Ran || r.Ops[2].Row == nil {
		t.Fatalf("new: %+v", r)
	}
	if r := run("x"); r.Outcome != OK || r.Ops[1].Ran { // 幂等命中: 不加
		t.Fatalf("hit: %+v", r)
	}
	if got := st.Tables["counts"].Rows[0]["n"]; got != "1" {
		t.Fatalf("n = %s, want 1 (retry must not add)", got)
	}
	run("y")
	if r := run("z"); r.Outcome != Unmet || r.Reason != "LIMIT" {
		t.Fatalf("limit: %+v", r)
	}
}

// G5: 列 为空 / 不为空、操作名.已更新 / 新建、运营者。
func TestG5Syntax(t *testing.T) {
	sc := testScope(true)
	sc.Actor = true
	sc.Flag = func(op, flag string) error {
		if op != "库存" {
			return fmt.Errorf("no op %s", op)
		}
		return nil
	}
	conds := map[string]string{
		"sku 为空":                     "sku 为空",
		"available > 0 并且 price 不为空": "available > 0 并且 price 不为空",
		"sku = 登录者 并且 ok 为空":         "sku = 登录者 并且 ok 为空",
	}
	for src, want := range conds {
		x, err := ParseExpr(src, true)
		if err == nil {
			err = Resolve(x, sc, "", "", "")
		}
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := Format(x); got != want {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
	for src, want := range map[string]string{
		"输入.sku 为空": "这一行的列",
		"nope 为空":   "不是表",
	} {
		x, err := ParseExpr(src, true)
		if err == nil {
			err = Resolve(x, sc, "", "", "")
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", src, err, want)
		}
	}
	vals := map[string][2]string{
		"库存.已更新": {"库存.已更新", "bool"},
		"库存.新建":  {"库存.新建", "bool"},
		"运营者":    {"运营者", "text"},
	}
	for src, want := range vals {
		x, err := ParseExpr(src, false)
		if err == nil {
			err = Resolve(x, sc, want[1], "", "")
		}
		if err != nil || Format(x) != want[0] {
			t.Errorf("%s: %v %q", src, err, Format(x))
		}
	}
	noFlag := testScope(false) // 消息处理 / 条件: 不能写 已更新;消息处理: 没有 运营者
	for _, src := range []string{"库存.已更新", "运营者"} {
		x, _ := ParseExpr(src, false)
		if err := Resolve(x, noFlag, "text", "", ""); err == nil {
			t.Errorf("%s: want an error", src)
		}
	}
}

// G5: 参考模型的 找不到时: 跳过、操作名.已更新、运营者、为空、生成 的前缀。
func TestG5Model(t *testing.T) {
	locks := &Table{Name: "locks", PK: []string{"u"}, Uniques: [][]string{{"u"}},
		Cols: []Column{{Name: "u", Type: "text", NotNull: true}, {Name: "until", Type: "timestamptz"}}}
	audit := &Table{Name: "audit", PK: []string{"u"}, Uniques: [][]string{{"u"}},
		Cols: []Column{{Name: "u", Type: "text", NotNull: true}, {Name: "by", Type: "text", NotNull: true}, {Name: "was", Type: "bool", NotNull: true}}}
	st := &State{Tables: map[string]*TableState{
		"locks": {T: locks, Rows: []Row{{"u": "a", "until": "2026-11-22T00:00:00Z"}, {"u": "b", "until": nil}}},
		"audit": {T: audit},
	}}
	in := &ir.CmdExpr{Op: "input", Name: "u", Type: "text"}
	until := &ir.CmdExpr{Op: "col", Name: "until", Type: "timestamptz"}
	ops := []ir.CommandOp{
		{Name: "解锁", Kind: "update", Table: "locks", Key: []ir.CommandVal{{Column: "u", Type: "text", Expr: in}},
			Values: []ir.CommandVal{{Column: "until", Type: "timestamptz", Expr: &ir.CmdExpr{Op: "null"}}},
			Cond:   &ir.CmdExpr{Op: "notnull", Args: []*ir.CmdExpr{until}}, Unmet: "SKIP", Skip: true, NotFoundSkip: true},
		{Name: "审计", Kind: "insert", Table: "audit", Values: []ir.CommandVal{
			{Column: "u", Type: "text", Expr: in},
			{Column: "by", Type: "text", Expr: &ir.CmdExpr{Op: "operator", Type: "text"}},
			{Column: "was", Type: "bool", Expr: &ir.CmdExpr{Op: "flag", Ref: "解锁", Name: FlagUpdated, Type: "bool"}}}},
	}
	for _, c := range []struct {
		u        string
		ran, mis bool
		was      string
	}{{"a", true, false, "true"}, {"b", false, false, "false"}, {"z", false, true, "false"}} {
		r := st.Run(ops, Inputs{"u": c.u}, "2026-11-22T00:00:00Z")
		if r.Outcome != OK || r.Ops[0].Ran != c.ran || r.Ops[0].Missing != c.mis {
			t.Fatalf("%s: %+v", c.u, r)
		}
		row := findTestRow(st.Tables["audit"].Rows, c.u)
		if row == nil || row["was"] != c.was || row["by"] != TestOperator {
			t.Fatalf("%s: audit %v", c.u, row)
		}
	}
	r := (&State{Tables: map[string]*TableState{"locks": {T: locks}}}).RunGen(nil, []ir.Gen{{Name: "id", Len: 8, Prefix: "P"}}, Inputs{}, "2026-11-22T00:00:00Z",
		func(string, int, int) any { return "ABCDEFGH" })
	if r.Gens["id"] != "PABCDEFGH" {
		t.Fatalf("prefix: %v", r.Gens)
	}
}

func findTestRow(rows []Row, u string) Row {
	for _, r := range rows {
		if r["u"] == u {
			return r
		}
	}
	return nil
}
