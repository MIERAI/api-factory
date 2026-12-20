package design

// R7(docs/design/r7-aggregates.md §6): 聚合的声明(领域的 聚合.yaml)和 聚合命令 / 聚合读取 的设计稿 → spec + proto。
//
//	聚合:
//	  counters:
//	    说明: 一个计数器
//	    键: { counter_id: { 类型: 文本 } }      # 文本 / 整数64
//	    状态: counter.Counter                    # 项目里的规则包 internal/rules/counter;或者项目外的包的完整路径 example.com/x/rules/cart.Cart
//	    初始: counter.New                        # func(aggregate.Env) 状态
//	    结构版本: 1
//	    迁移: counter.Migrate                    # 结构版本 > 1 必须写: func(旧版本号 int, 旧状态的 JSON []byte) (状态, error)
//	    迁移例子:                                # 结构版本 > 1 必须写(每个旧的结构版本至少一个): 旧的状态 → 迁移之后
//	      - { 说明: …, 结构版本: 1, 旧: { … }, 新: { … } }
//	    视图: counter.View                       # 聚合命令的响应里的视图(可选): func(状态, aggregate.Env) 视图
//	    大小上限: 4KB
//	    原因码: [ LIMIT_REACHED ]
//
// 请求 = request_id(聚合命令;客户端生成的 UUID,必填 ⚖️ A5)+ 输入。响应 = version + result / view(JSON 的文字:
// 类型就是规则包里的 Go 类型,客户端可以用同一个包解开;见 PR 说明的「和设计稿的差异」)。

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"apifactory/factory/compiler"
	"apifactory/factory/exits"
	"apifactory/factory/spec"
)

// AggregatesFile: 领域里声明聚合的文件。
const AggregatesFile = "聚合.yaml"

// RulesDir: 项目里的规则包放在 internal/rules/<包名>(状态写成 包名.类型 时)。
const RulesDir = "internal/rules"

// AggDecl: 一种聚合的声明。
type AggDecl struct {
	Name, Desc         string
	KeyColumn, KeyType string // 键的列 / SQL 类型(text / bigint)
	KeyKind            string // 设计稿的类型(文本 / 整数64)
	Package            string // 导入路径(项目里的: 相对模块)
	External           bool
	Alias              string // 包名(函数写成 包名.函数)
	State, New         string
	Migrate, View      string
	Schema, MaxBytes   int
	Reasons            []string
	Line               int
	MigrateExamples    []spec.AggMigrateExample // R7-3
}

// AggregateKeys: 聚合.yaml 里一种聚合可以写的键(design-language.md 由注册表生成)。
func AggregateKeys() []string {
	return []string{"说明", "键", "状态", "初始", "结构版本", "迁移", "迁移例子", "视图", "大小上限", "原因码"}
}

// MigrateCaseKeys: 迁移例子可以写的键。
func MigrateCaseKeys() []string { return []string{"说明", "结构版本", "旧", "新"} }

// AggregateCaseKeys: 聚合命令 / 聚合读取的用例可以写的键。
func AggregateCaseKeys() []string {
	return []string{"说明", "之前", "之前结构版本", "输入", "参考", "种子", "现在", "登录者", "结果", "视图", "错误", "之后", "发出"}
}

var (
	reGoIdent  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reSize     = regexp.MustCompile(`^(\d+)\s*(B|KB|MB)$`)
	reasonCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// loadAggregates: 领域的 聚合.yaml(没有 → nil)。
func loadAggregates(dir string) (map[string]*AggDecl, error) {
	p := path.Join(dir, AggregatesFile)
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return nil, nil
	}
	root, err := readYAML(p)
	if err != nil {
		return nil, err
	}
	e := &errs{file: p}
	checkKeys(e, root, "聚合.yaml", "聚合")
	out := map[string]*AggDecl{}
	for _, a := range pairs(get(root, "聚合")) {
		where := "聚合 " + a.Key
		checkKeys(e, a.Val, where, AggregateKeys()...)
		d := &AggDecl{Name: a.Key, Desc: str(a.Val, "说明"), Line: a.Line, Migrate: str(a.Val, "迁移"), View: str(a.Val, "视图")}
		if !reGoIdent.MatchString(a.Key) || strings.ToLower(a.Key) != a.Key || strings.HasPrefix(a.Key, "factory_") {
			e.add(a.Line, "%s: 聚合名 = 表名,写成小写英文和 _(不能以 factory_ 开头)", where)
		}
		keys := pairs(get(a.Val, "键"))
		if len(keys) != 1 {
			e.add(a.Line, "%s: 键 写成一列: { 列名: { 类型: 文本 } }(文本 / 整数64)", where)
		} else {
			d.KeyColumn, d.KeyKind = keys[0].Key, str(keys[0].Val, "类型")
			switch d.KeyKind {
			case "文本":
				d.KeyType = "text"
			case "整数64":
				d.KeyType = "bigint"
			default:
				e.add(keys[0].Line, "%s: 键的类型只能是 文本 / 整数64(现在是 %q)", where, d.KeyKind)
			}
			if !reGoIdent.MatchString(d.KeyColumn) || strings.ToLower(d.KeyColumn) != d.KeyColumn {
				e.add(keys[0].Line, "%s: 键的列名写成小写英文和 _", where)
			}
		}
		st := str(a.Val, "状态")
		i := strings.LastIndex(st, ".")
		if i <= 0 || !reGoIdent.MatchString(st[i+1:]) {
			e.add(a.Line, "%s: 状态 写成 包名.类型(项目里的 %s/<包名>)或 导入路径.类型(项目外的包)", where, RulesDir)
		} else {
			pkg := st[:i]
			d.State = st[i+1:]
			switch {
			case !strings.Contains(pkg, "/"):
				d.Package, d.Alias = RulesDir+"/"+pkg, pkg
			case strings.Contains(strings.Split(pkg, "/")[0], "."):
				d.Package, d.Alias, d.External = pkg, path.Base(pkg), true
			default:
				d.Package, d.Alias = pkg, path.Base(pkg)
			}
			if !reGoIdent.MatchString(d.Alias) {
				e.add(a.Line, "%s: 包名 %q 不是 Go 的标识符", where, d.Alias)
			}
		}
		fn := func(key, v string, required bool) string {
			if v == "" {
				if required {
					e.add(a.Line, "%s: 缺少 %s(写成 %s.函数名)", where, key, d.Alias)
				}
				return ""
			}
			name, err := funcIn(d.Alias, v)
			if err != nil {
				e.add(a.Line, "%s: %s: %v", where, key, err)
			}
			return name
		}
		d.New = fn("初始", str(a.Val, "初始"), true)
		d.Migrate = fn("迁移", d.Migrate, false)
		d.View = fn("视图", d.View, false)
		d.Schema = 1
		if v := str(a.Val, "结构版本"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				e.add(a.Line, "%s: 结构版本 是从 1 开始的整数", where)
			}
			d.Schema = n
		}
		if d.Schema > 1 && d.Migrate == "" {
			e.add(a.Line, "%s: 结构版本 %d > 1,要写 迁移(旧版本的状态 → 当前的状态)", where, d.Schema)
		}
		d.MigrateExamples = migrateExamples(e, a.Val, where, d.Schema)
		if d.Migrate == "" && len(d.MigrateExamples) > 0 {
			e.add(a.Line, "%s: 写了 迁移例子,但没有 迁移", where)
		}
		if m := reSize.FindStringSubmatch(str(a.Val, "大小上限")); m == nil {
			e.add(a.Line, "%s: 大小上限 写成 64KB / 512B / 1MB(状态的 JSON 的大小;超过 → STATE_TOO_LARGE)", where)
		} else {
			n, _ := strconv.Atoi(m[1])
			d.MaxBytes = n * map[string]int{"B": 1, "KB": 1 << 10, "MB": 1 << 20}[m[2]]
			if d.MaxBytes <= 0 || d.MaxBytes > 1<<20 {
				e.add(a.Line, "%s: 大小上限 在 1B ~ 1MB 之间(更大的状态请拆成几种聚合)", where)
			}
		}
		d.Reasons = strs(e, get(a.Val, "原因码"), where+" 的原因码")
		for _, r := range d.Reasons {
			if !reasonCode.MatchString(r) {
				e.add(a.Line, "%s: 原因码 %q 写成大写英文、数字和 _", where, r)
			}
			if r == "REQUEST_ID_REUSED" || r == "STATE_TOO_LARGE" {
				e.add(a.Line, "%s: 原因码 %s 是平台的,不能声明", where, r)
			}
		}
		out[a.Key] = d
	}
	if err := e.err(); err != nil {
		return nil, err
	}
	return out, nil
}

// migrateExamples: 迁移例子(R7-3)。结构版本 > 1 时每个旧的结构版本(1 … 当前 - 1)至少一个。
func migrateExamples(e *errs, decl *yaml.Node, where string, schema int) []spec.AggMigrateExample {
	n := get(decl, "迁移例子")
	var out []spec.AggMigrateExample
	seen := map[int]bool{}
	if n != nil {
		if n.Kind != yaml.SequenceNode {
			e.add(n.Line, "%s: 迁移例子 写成列表: - { 说明, 结构版本: 旧的, 旧: {…}, 新: {…} }", where)
			return nil
		}
		for _, c := range n.Content {
			checkKeys(e, c, where+" 的迁移例子", MigrateCaseKeys()...)
			x := spec.AggMigrateExample{Name: str(c, "说明")}
			if x.Name == "" {
				e.add(c.Line, "%s 的迁移例子: 缺少 说明", where)
			}
			v, err := strconv.Atoi(str(c, "结构版本"))
			if err != nil || v < 1 || v >= schema {
				e.add(c.Line, "%s 的迁移例子 %q: 结构版本 = 旧的版本(1 ~ %d)", where, x.Name, schema-1)
			}
			x.From, seen[v] = v, true
			for _, kd := range []struct {
				key string
				dst *any
			}{{"旧", &x.Old}, {"新", &x.New}} {
				vn := get(c, kd.key)
				if vn == nil {
					e.add(c.Line, "%s 的迁移例子 %q: 缺少 %s", where, x.Name, kd.key)
					continue
				}
				if *kd.dst, err = jsonValue(vn); err != nil {
					e.add(vn.Line, "%s 的迁移例子 %q 的 %s: %v", where, x.Name, kd.key, err)
				}
			}
			out = append(out, x)
		}
	}
	for v := 1; v < schema; v++ {
		if !seen[v] {
			e.add(decl.Line, "%s: 结构版本 %d → %d 要写 迁移例子(旧的状态 → 迁移之后;结构版本: %d)", where, v, schema, v)
		}
	}
	return out
}

// funcIn: "包名.函数" → 函数名(包名必须是这个聚合的规则包)。
func funcIn(alias, v string) (string, error) {
	pkg, name, ok := strings.Cut(v, ".")
	if !ok || pkg != alias || !reGoIdent.MatchString(name) {
		return "", fmt.Errorf("写成 %s.函数名(函数在聚合的规则包里),现在是 %q", alias, v)
	}
	return name, nil
}

// compileAggregate: 聚合命令 / 聚合读取的设计稿 → spec + rpc。
func (c *ctx) compileAggregate(a *API) (*spec.Spec, string, error) {
	e := &errs{file: a.Path}
	p := a.Pattern.Aggregate
	d := c.d.Aggregates[p.Name]
	if d == nil {
		e.add(1, "聚合 %q 没有在 %s 里声明", p.Name, AggregatesFile)
		return nil, "", e.err()
	}
	p.KeyColumn, p.KeyType, p.Package, p.External, p.State, p.New, p.Migrate = d.KeyColumn, d.KeyType, d.Package, d.External, d.State, d.New, d.Migrate
	p.Schema, p.MaxBytes, p.Reasons, p.TimeZone = d.Schema, d.MaxBytes, d.Reasons, c.d.TZ
	p.MigrateExamples = d.MigrateExamples
	if name, err := funcIn(d.Alias, p.Func); err != nil {
		e.add(1, "函数: %v", err)
	} else {
		p.Func = name
	}
	p.Sensitive = nil
	for _, in := range a.Inputs { // G6: 敏感的输入 + 预处理
		if in.Sensitive {
			p.Sensitive = append(p.Sensitive, in.Name)
		}
	}
	switch {
	case p.Prepare != "" && p.Kind != "command":
		e.add(1, "预处理 只用于聚合命令")
	case p.Prepare != "":
		if name, err := funcIn(d.Alias, p.Prepare); err != nil {
			e.add(1, "预处理: %v", err)
		} else {
			p.Prepare = name
		}
		if len(p.Sensitive) == 0 {
			e.add(1, "预处理: 至少一个输入写 敏感: 是(预处理是为了不把敏感的值存下来;没有敏感的输入就不用)")
		}
	case len(p.Sensitive) > 0:
		e.add(1, "输入 %s 写了 敏感: 是: 要写 预处理(%s.函数: 原样的输入 + 参考 → 命令的输入;只有它的结果落库)", strings.Join(p.Sensitive, " / "), d.Alias)
	}
	for _, n := range p.Sensitive {
		if n == p.Key {
			e.add(1, "键 %s 不能是敏感的输入(键要落库)", n)
		}
		for _, r := range p.Refs {
			if contains(r.Inputs, n) {
				e.add(1, "参考 %s 的键 %s 不能是敏感的输入", r.Name, n)
			}
		}
	}
	if p.Kind == "command" {
		switch {
		case p.View == "":
			p.View = d.View
		default:
			if name, err := funcIn(d.Alias, p.View); err != nil {
				e.add(1, "视图: %v", err)
			} else {
				p.View = name
			}
		}
	}
	if a.Source != "" {
		e.add(1, "%s 没有 数据来源(数据在聚合的表 %s 里)", a.Exit.Name, d.Name)
	}
	if len(a.Outputs) > 0 {
		e.add(1, "%s 不写 输出: 响应 = version + 结果 / 视图(规则包里的类型)", a.Exit.Name)
	}

	if p.Kind == "message" { // 聚合消息处理: 输入 = 收到的契约的字段(和 消息处理 一样;message.go)
		c.handlerInputs(a, e)
		if d := p.Dedup; d != "" && !hasInput(a.Inputs, d) {
			e.add(1, "去重: 消息.%s 不是契约的字段", d)
		}
	}
	req := &message{Name: a.Name + "Request", Desc: a.Desc}
	if p.Kind == "command" {
		req.Fields = append(req.Fields, &field{Name: exits.AggRequestID, Type: "string", kind: "string",
			Desc:  "请求编号(客户端生成的 UUID;同一个请求重发时不变: 处理过的请求返回第一次的响应,不再执行)",
			Rules: []string{"required = true", "string.uuid = true"}})
	}
	for _, in := range a.Inputs {
		if in.Name == exits.AggRequestID {
			e.add(in.Line, "输入 %s 是工厂加的(聚合命令的请求编号)", in.Name)
			continue
		}
		switch t := strings.TrimSuffix(in.Type, "列表"); {
		case t == "小数":
			e.add(in.Line, "输入 %s: 聚合的输入不能是 小数(规则里禁止浮点 ⚖️ A3;用 整数 或 十进制)", in.Name)
			continue
		case in.Type == GroupListType || strings.HasSuffix(in.Type, "列表"):
			e.add(in.Line, "输入 %s: 聚合的输入还不支持列表(R7-1)", in.Name)
			continue
		case c.d.Enum(t) != nil:
			e.add(in.Line, "输入 %s: 聚合的输入还不支持枚举(R7-1;用 文本)", in.Name)
			continue
		}
		if in.Filter != "" || in.Write != "" || in.Key != "" || in.Lock != "" {
			e.add(in.Line, "输入 %s: 聚合的输入不写 筛选 / 写入 / 键 / 乐观锁(整个输入交给纯函数)", in.Name)
		}
		if f := c.inputField(a, in, e); f != nil {
			req.Fields = append(req.Fields, f)
		}
	}
	if p.Key == exits.AggActorKey {
		if d.KeyType != "text" {
			e.add(1, "键: 登录者 只能用于键是 文本 的聚合")
		}
		if a.Access != "signed_in" {
			e.add(1, "键: 登录者: 访问 要写 登录者(没有登录的调用没有登录者)")
		}
	} else {
		var kin *Input
		for _, in := range a.Inputs {
			if in.Name == p.Key {
				kin = in
			}
		}
		switch {
		case kin == nil:
			e.add(1, "键: 输入.%s 不是输入", p.Key)
		case p.Kind == "message" && d.KeyKind == "文本" && strings.HasPrefix(kin.Type, "整数"): // 消息的整数 → 文本的键(十进制)
		case kin.Type != d.KeyKind:
			e.add(kin.Line, "输入 %s: 是聚合 %s 的键,类型要和键一样(%s)", kin.Name, d.Name, d.KeyKind)
		case !kin.Required:
			e.add(kin.Line, "输入 %s: 是聚合的键,必填 要写 是", kin.Name)
		}
	}
	c.aggRefs(a, p, d, e)
	for _, t := range p.Emits {
		if p.Kind == "view" {
			e.add(1, "聚合读取 不写 发出")
			break
		}
		c.emitContract(a, t, e)
	}
	resp := &message{Name: a.Name + "Response", Desc: a.Desc}
	if p.Kind != "message" { // 消息处理器: 没有响应(空的 Response)
		desc := "聚合的版本(每次写回 + 1)"
		if p.Kind == "view" && p.Create { // 不存在时: 初始 → 版本 0;报错 → 找不到(版本不会是 0)
			desc = "聚合的版本(每次写回 + 1;不存在 = 0,视图是初始状态的)"
		}
		resp.Fields = append(resp.Fields, &field{Name: "version", Type: "int64", kind: "int", Desc: desc})
	}
	if p.Kind == "command" {
		resp.Fields = append(resp.Fields, &field{Name: "result", Type: "string", kind: "string", Desc: "纯函数的结果(JSON;类型 = 规则包的 " + d.Alias + " 里的结果类型)"})
	}
	if p.Kind == "view" || (p.Kind == "command" && p.View != "") {
		resp.Fields = append(resp.Fields, &field{Name: "view", Type: "string", kind: "string", Desc: "视图(JSON;类型 = 规则包的 " + d.Alias + " 里的视图类型)"})
	}
	if err := e.err(); err != nil {
		return nil, "", err
	}
	c.addMessage(req)
	c.addMessage(resp)

	s := &spec.Spec{SpecVersion: spec.Version}
	s.API = spec.API{RPC: c.pkg + "." + c.service + "/" + a.Name, Owner: a.Owner, RiskLevel: a.Risk, Access: a.Access, Description: a.Background}
	s.Pattern = a.Pattern
	s.Pattern.Kind = a.Kind
	for _, r := range a.Rules {
		s.Behavior = append(s.Behavior, spec.Behavior{When: r.When, Then: r.Then})
	}
	for _, qa := range a.Reviewed {
		s.ReviewDecisions = append(s.ReviewDecisions, spec.ReviewDecision{Question: qa.Question, Decision: qa.Answer})
	}
	if err := c.aggregateExamples(a, d, req, p); err != nil {
		return nil, "", err
	}
	if p.Kind == "message" {
		s.API.RPC = c.pkg + "." + c.handlerService() + "/" + a.Name
		c.handlerRPCs = append(c.handlerRPCs, c.handlerRPC(a, req, resp))
		return s, "", nil
	}
	return s, fmt.Sprintf("  // %s\n  rpc %s(%s) returns (%s);", oneLine(a.Desc), a.Name, req.Name, resp.Name), nil
}

// aggregateExamples: 用例 → spec 的例子。之前 / 结果 / 之后 是 JSON 的样子(状态 / 结果 = 规则包的类型序列化之后)。
func (c *ctx) aggregateExamples(a *API, d *AggDecl, req *message, p *spec.Aggregate) error {
	e := &errs{file: a.Path}
	if len(a.Cases) == 0 {
		e.add(1, "例子.用例: 至少一个(纯函数的单元测试和经过服务器的验收都用它)")
	}
	for _, n := range a.Cases {
		x := spec.AggExample{Name: str(n, "说明")}
		where := fmt.Sprintf("用例 %q", x.Name)
		if x.Name == "" {
			e.add(n.Line, "用例: 缺少 说明")
		}
		if b := get(n, "之前"); b != nil && !(b.Kind == yaml.ScalarNode && b.Value == "不存在") {
			v, err := jsonValue(b)
			if err != nil {
				e.add(b.Line, "%s 的 之前: %v", where, err)
			}
			x.Before = v
		} else if b == nil {
			e.add(n.Line, "%s: 要写 之前(聚合之前的状态,或者 不存在)", where)
		}
		if v := str(n, "之前结构版本"); v != "" { // 旧的结构版本的状态: 执行器先迁移(R7-3)
			k, err := strconv.Atoi(v)
			switch {
			case err != nil || k < 1 || k > d.Schema:
				e.add(n.Line, "%s 的 之前结构版本: 1 ~ %d(聚合 %s 的结构版本)", where, d.Schema, d.Name)
			case x.Before == nil:
				e.add(n.Line, "%s: 之前 不存在 时不写 之前结构版本", where)
			case k < d.Schema:
				x.BeforeSchema = k
			}
		}
		if in := get(n, "输入"); in != nil {
			r, err := c.request(req, in)
			if err != nil {
				e.add(in.Line, "%s 的 输入: %v", where, err)
			}
			x.Request = r
		} else {
			x.Request = map[string]any{}
		}
		if _, ok := x.Request[exits.AggRequestID]; ok {
			e.add(n.Line, "%s: 输入 不写 request_id(验收每次生成新的)", where)
		}
		now := str(n, "现在")
		if now == "" {
			now = a.Now
		}
		if now == "" {
			now = "2026-01-01 00:00"
		}
		t, err := c.parseTime(now)
		if err != nil {
			e.add(n.Line, "%s 的 现在: %v", where, err)
		}
		x.Now = utc(t)
		if s := str(n, "种子"); s != "" {
			if x.Seed, err = strconv.ParseUint(s, 10, 64); err != nil {
				e.add(n.Line, "%s 的 种子: 0 以上的整数", where)
			}
		}
		if rn := get(n, "参考"); rn != nil {
			v, err := jsonValue(rn)
			m, ok := v.(map[string]any)
			if err != nil || !ok {
				e.add(rn.Line, "%s 的 参考: 写成 { 参考名: 值 }(没写的参考 = 找不到)%v", where, errSuffix(err))
			}
			for k := range m {
				if !hasRef(p.Refs, k) {
					e.add(rn.Line, "%s 的 参考: %s 不是这个命令的参考", where, k)
				}
			}
			x.Refs = m
		} else if len(p.Refs) > 0 && p.Kind != "view" {
			x.Refs = map[string]any{}
		}
		if en := get(n, "发出"); en != nil {
			x.EmitsSet = true
			ems, err := aggEmitted(en, p.Emits)
			if err != nil {
				e.add(en.Line, "%s 的 发出: %v", where, err)
			}
			x.Emits = ems
		}
		x.Actor = str(n, "登录者")
		if p.Key == exits.AggActorKey && x.Actor == "" {
			e.add(n.Line, "%s: 键是 登录者,用例要写 登录者", where)
		}
		for _, kd := range []struct {
			key string
			dst *any
		}{{"结果", &x.Result}, {"视图", &x.View}} {
			key, dst := kd.key, kd.dst
			if v := get(n, key); v != nil {
				if *dst, err = jsonValue(v); err != nil {
					e.add(v.Line, "%s 的 %s: %v", where, key, err)
				}
			}
		}
		x.Error = str(n, "错误")
		switch x.Error {
		case "":
		case "找不到":
			x.Error = "NOT_FOUND"
			if p.Create {
				e.add(n.Line, "%s: 不存在时 = %s,不会 找不到", where, map[string]string{"command": "新建", "view": "初始"}[p.Kind])
			}
		default:
			if p.Kind == "view" || (x.Error != "STATE_TOO_LARGE" && !contains(d.Reasons, x.Error)) {
				e.add(n.Line, "%s: 错误 %s 不是聚合 %s 声明的原因码(%s)/ STATE_TOO_LARGE / 找不到", where, x.Error, d.Name, strings.Join(d.Reasons, " / "))
			}
		}
		if x.Error != "" && (x.Result != nil || x.View != nil) {
			e.add(n.Line, "%s: 写了 错误 就不写 结果 / 视图", where)
		}
		if p.Kind == "view" {
			if get(n, "之后") != nil || get(n, "视图") != nil || get(n, "种子") != nil {
				e.add(n.Line, "%s: 聚合读取的用例只写 之前 / 输入 / 结果(= 视图)/ 错误", where)
			}
			if x.Error == "" && x.Result == nil {
				e.add(n.Line, "%s: 要写 结果(视图)或 错误", where)
			}
			x.View, x.Result = x.Result, nil
		} else {
			if x.Error == "" && x.Result == nil && p.Kind == "command" {
				e.add(n.Line, "%s: 要写 结果 或 错误", where)
			}
			if x.Error != "" && len(x.Emits) > 0 {
				e.add(n.Line, "%s: 错误 时什么都不发出", where)
			}
			switch af := get(n, "之后"); {
			case af == nil:
				e.add(n.Line, "%s: 要写 之后(之后的状态,或者 不变)", where)
			case af.Kind == yaml.ScalarNode && af.Value == "不变":
				x.Unchanged = true
			case af.Kind == yaml.ScalarNode && af.Value == "不存在":
				x.Unchanged = x.Before == nil
				if x.Before != nil {
					e.add(af.Line, "%s: 之后 不存在 只能用于 之前 不存在", where)
				}
			default:
				if x.Error != "" {
					e.add(af.Line, "%s: 错误 时 之后 写 不变", where)
				}
				if x.After, err = jsonValue(af); err != nil {
					e.add(af.Line, "%s 的 之后: %v", where, err)
				}
			}
			if x.View != nil && p.View == "" {
				e.add(n.Line, "%s: 写了 视图,但命令没有视图函数", where)
			}
		}
		p.Examples = append(p.Examples, x)
	}
	return e.err()
}

func hasInput(ins []*Input, name string) bool {
	for _, in := range ins {
		if in.Name == name {
			return true
		}
	}
	return false
}

func hasRef(refs []spec.AggRef, name string) bool {
	for _, r := range refs {
		if r.Name == name {
			return true
		}
	}
	return false
}

func errSuffix(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}

// aggEmitted: 例子的 发出: [ { 类型: { data } } ](或者 [])。
func aggEmitted(n *yaml.Node, declared []string) ([]spec.AggEmitted, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("写成列表: [ { 类型: { 字段: 值 } } ](一条都不发 = [])")
	}
	out := []spec.AggEmitted{}
	for _, it := range n.Content {
		if it.Kind != yaml.MappingNode || len(it.Content) != 2 {
			return nil, fmt.Errorf("第 %d 行: 每项写成 { 类型: { 字段: 值 } }", it.Line)
		}
		typ := it.Content[0].Value
		found := false
		for _, t := range declared {
			found = found || t == typ
		}
		if !found {
			return nil, fmt.Errorf("第 %d 行: %s 不在命令的 发出 里", it.Line, typ)
		}
		v, err := jsonValue(it.Content[1])
		if err != nil {
			return nil, err
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("第 %d 行: %s 的 data 写成 { 字段: 值 }", it.Line, typ)
		}
		out = append(out, spec.AggEmitted{Type: typ, Data: m})
	}
	return out, nil
}

// aggRefs: 参考的检查(§3.4): 最多 4 个;表 = 主键 / 唯一键的全部列;聚合 = 声明过 + 视图函数;找不到时的原因码 = 声明过的。
func (c *ctx) aggRefs(a *API, p *spec.Aggregate, d *AggDecl, e *errs) {
	if len(p.Refs) == 0 {
		return
	}
	if p.Kind == "view" {
		e.add(1, "聚合读取 不写 参考")
		return
	}
	if len(p.Refs) > exits.AggMaxRefs {
		e.add(1, "参考: 最多 %d 个(现在 %d 个)", exits.AggMaxRefs, len(p.Refs))
	}
	inputType := map[string]string{}
	for _, in := range a.Inputs {
		inputType[in.Name] = in.Type
	}
	uniques, err := compiler.UniqueKeys()
	if err != nil {
		e.add(1, "%v", err)
	}
	for i := range p.Refs {
		r := &p.Refs[i]
		where := "参考 " + r.Name
		for _, in := range r.Inputs {
			if _, ok := inputType[in]; !ok {
				e.add(1, "%s: %s 不是输入", where, in)
			}
		}
		if r.Missing != "" && !contains(d.Reasons, r.Missing) {
			e.add(1, "%s 的 找不到时: 原因码 %s 没有在聚合 %s 的 原因码 里声明", where, r.Missing, d.Name)
		}
		if r.Table != "" {
			t := c.d.Tables[r.Table]
			if _, ok := c.cat[r.Table]; !ok || t == nil {
				e.add(1, "%s: 表 %s 不在 db/schema 里", where, r.Table)
				continue
			}
			if !isUniqueKey(uniques[r.Table], t.PrimaryKey, r.Columns) {
				e.add(1, "%s 的 键 %v: 必须正好是表 %s 的主键或唯一键(参考只能按键读)", where, r.Columns, r.Table)
			}
			continue
		}
		rd := c.d.Aggregates[r.Aggregate]
		if rd == nil {
			e.add(1, "%s: 聚合 %s 没有在 %s 里声明", where, r.Aggregate, AggregatesFile)
			continue
		}
		if len(r.Inputs) == 1 && inputType[r.Inputs[0]] != "" && inputType[r.Inputs[0]] != rd.KeyKind {
			e.add(1, "%s 的 键: 输入 %s 的类型要和聚合 %s 的键一样(%s)", where, r.Inputs[0], rd.Name, rd.KeyKind)
		}
		if name, err := funcIn(rd.Alias, r.View); err != nil {
			e.add(1, "%s 的 视图: %v", where, err)
		} else {
			r.View = name
		}
		r.AggKeyColumn, r.AggPackage, r.AggExternal, r.AggState, r.AggNew, r.AggMigrate = rd.KeyColumn, rd.Package, rd.External, rd.State, rd.New, rd.Migrate
		r.AggSchema, r.AggMaxBytes = rd.Schema, rd.MaxBytes
	}
}

// jsonValue: YAML → JSON 的值(对象的键排序在序列化时做;整数 → int64;浮点 → 错误: 规则里没有浮点)。
func jsonValue(n *yaml.Node) (any, error) {
	switch n.Kind {
	case yaml.DocumentNode:
		return jsonValue(n.Content[0])
	case yaml.MappingNode:
		m := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			v, err := jsonValue(n.Content[i+1])
			if err != nil {
				return nil, err
			}
			m[n.Content[i].Value] = v
		}
		return m, nil
	case yaml.SequenceNode:
		out := []any{}
		for _, x := range n.Content {
			v, err := jsonValue(x)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.AliasNode:
		return jsonValue(n.Alias)
	}
	switch n.Tag {
	case "!!int":
		v, err := strconv.ParseInt(n.Value, 0, 64)
		if err != nil {
			return nil, fmt.Errorf("第 %d 行: %q 不是 64 位的整数", n.Line, n.Value)
		}
		return v, nil
	case "!!float":
		return nil, fmt.Errorf("第 %d 行: %s 是小数: 聚合的状态和结果里不用浮点(⚖️ A3;用整数或定点数)", n.Line, n.Value)
	case "!!bool":
		return n.Value == "true", nil
	case "!!null":
		return nil, nil
	}
	return n.Value, nil
}
