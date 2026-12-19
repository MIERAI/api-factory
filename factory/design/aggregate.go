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
}

// AggregateKeys: 聚合.yaml 里一种聚合可以写的键(design-language.md 由注册表生成)。
func AggregateKeys() []string {
	return []string{"说明", "键", "状态", "初始", "结构版本", "迁移", "视图", "大小上限", "原因码"}
}

// AggregateCaseKeys: 聚合命令 / 聚合读取的用例可以写的键。
func AggregateCaseKeys() []string {
	return []string{"说明", "之前", "输入", "种子", "现在", "登录者", "结果", "视图", "错误", "之后"}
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
	if name, err := funcIn(d.Alias, p.Func); err != nil {
		e.add(1, "函数: %v", err)
	} else {
		p.Func = name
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
		case kin.Type != d.KeyKind:
			e.add(kin.Line, "输入 %s: 是聚合 %s 的键,类型要和键一样(%s)", kin.Name, d.Name, d.KeyKind)
		case !kin.Required:
			e.add(kin.Line, "输入 %s: 是聚合的键,必填 要写 是", kin.Name)
		}
	}
	resp := &message{Name: a.Name + "Response", Desc: a.Desc}
	resp.Fields = append(resp.Fields, &field{Name: "version", Type: "int64", kind: "int", Desc: "聚合的版本(每次写回 + 1;聚合读取时不存在 = 0)"})
	if p.Kind == "command" {
		resp.Fields = append(resp.Fields, &field{Name: "result", Type: "string", kind: "string", Desc: "纯函数的结果(JSON;类型 = 规则包的 " + d.Alias + " 里的结果类型)"})
	}
	if p.Kind == "view" || p.View != "" {
		resp.Fields = append(resp.Fields, &field{Name: "view", Type: "string", kind: "string", Desc: "视图(JSON;类型 = 规则包的 " + d.Alias + " 里的视图类型)"})
	}
	if err := e.err(); err != nil {
		return nil, "", err
	}
	c.addMessage(req)
	c.addMessage(resp)

	s := &spec.Spec{SpecVersion: spec.Version}
	s.API = spec.API{RPC: c.pkg + "." + c.service + "/" + a.Name, Owner: a.Owner, RiskLevel: a.Risk, Description: a.Background}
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
			if x.Error == "" && x.Result == nil {
				e.add(n.Line, "%s: 要写 结果 或 错误", where)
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
