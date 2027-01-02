package exits

// 命令工厂(写入,R3-1): 新建 / 按键更新 / 按键删除。
//
// 和查询的出口不同: 没有查询(Cell 为空、没有流水线),handler 把写操作作为数据交给运行时的事务执行器
// (api-factory-runtime/txn)。输入用 写入 / 键 / 乐观锁 对应到列(设计编译器解析,factory/design),
// 这里只登记种类、种类自己的键(设置 / 找不到时)和规格检查。
// 验收: 人写的例子(带 之后 的状态)+ 状态差分测试(factory/command: 内存里的模型状态 vs 数据库)。

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"apifactory/factory/ir"
	"apifactory/factory/spec"
)

// ⚖️ D1(命令工厂设计稿 §3.2,待负责人确认): 乐观锁的版本冲突 → ABORTED(gRPC / Connect 的惯例: 并发冲突,
// 调用方重读之后重试)。备选 FAILED_PRECONDITION。改这里: 设计稿的 错误: 版本冲突、生成代码的错误映射
// (adapters/golang/command.go)、模型状态的期待值(factory/command)都用这个常量。
const ConflictCode = "ABORTED"

// CommandErrors: 例子的 错误: 的写法 → 错误码(也可以直接写错误码)。
var CommandErrors = map[string]string{
	"找不到": "NOT_FOUND", "版本冲突": ConflictCode, "已存在": "ALREADY_EXISTS",
	"参数错误": "INVALID_ARGUMENT", "前提不满足": "FAILED_PRECONDITION",
}

// CommandKeys: 命令的种类在设计稿里另外可以写的键。
var CommandKeys = []string{"设置", "找不到时"}

func init() {
	for _, k := range []struct{ kind, name string }{{"insert", "新建"}, {"update", "按键更新"}, {"delete", "按键删除"}} {
		kind := k.kind
		keys := CommandKeys
		if kind == "insert" {
			keys = []string{"设置"}
		}
		if kind == "delete" {
			keys = []string{"找不到时"}
		}
		Register(&Exit{
			Kind: kind, Name: k.name, Cardinality: "one", Command: true, FromTable: true,
			DesignKeys: keys,
			ScalarKeys: []string{"找不到时"},
			Parse: func(d Design, p *spec.Pattern) {
				if p.Command == nil {
					p.Command = &spec.Command{}
				}
				if kind != "insert" {
					p.NotFoundMessage = d.Str("找不到时")
					if p.NotFoundMessage == "" {
						d.Err("%s: 缺少 找不到时(行不存在时返回的消息,例: \"product not found: {sku}\")", k.name)
					}
				}
				if n := d.Node("设置"); n != nil {
					if n.Kind != yaml.MappingNode {
						d.Err("设置: 写成 { 列: 值 }(值 = 现在 / 固定值 / 枚举的值名)")
						return
					}
					for i := 0; i+1 < len(n.Content); i += 2 {
						p.Command.Set = append(p.Command.Set, spec.SetCol{Column: n.Content[i].Value, Value: strings.TrimSpace(n.Content[i+1].Value)})
					}
				}
			},
			Check: func(s *spec.Spec) []string { return checkCommand(kind, s) },
			IR: func(s *spec.Spec, api *ir.API) error {
				api.Command = &ir.Command{Op: kind, Table: s.Datasource.Table, NotFound: s.Pattern.NotFoundMessage}
				return nil
			},
		})
	}
}

func checkCommand(kind string, s *spec.Spec) []string {
	var out []string
	add := func(f string, a ...any) { out = append(out, fmt.Sprintf("pattern "+kind+": "+f, a...)) }
	c := s.Pattern.Command
	if c == nil {
		return []string{"pattern " + kind + ": command is required"}
	}
	if s.Datasource.SQL != "" || len(s.Datasource.Filters) > 0 || len(s.Datasource.Lookups) > 0 || len(s.Datasource.Where) > 0 {
		add("a command writes one table: datasource.sql / filters / lookups / where are for queries")
	}
	switch kind {
	case "insert":
		if len(c.Key) > 0 || c.Lock != nil {
			add("key / lock are for update and delete (insert writes the key columns with write)")
		}
		if len(c.Write) == 0 && len(c.Set) == 0 {
			add("write or set is required")
		}
	case "update":
		if len(c.Key) == 0 {
			add("key is required")
		}
		if len(c.Write) == 0 && len(c.Set) == 0 {
			add("write or set is required (what does the update change?)")
		}
	case "delete":
		if len(c.Key) == 0 {
			add("key is required")
		}
		if len(c.Write) > 0 || len(c.Set) > 0 {
			add("write / set are for insert and update")
		}
	}
	if kind != "insert" && s.Pattern.NotFoundMessage == "" {
		add("not_found_message is required")
	}
	seen := map[string]string{}
	cols := func(what string, bs ...spec.Binding) {
		for _, b := range bs {
			if b.Field == "" || b.Column == "" {
				add("%s: field and column are required", what)
			}
			if prev, dup := seen[b.Column]; dup {
				add("column %s is used twice (%s, %s)", b.Column, prev, what)
			}
			seen[b.Column] = what
		}
	}
	cols("key", c.Key...)
	cols("write", c.Write...)
	if c.Lock != nil {
		cols("lock", *c.Lock)
	}
	for _, x := range c.Set {
		if prev, dup := seen[x.Column]; dup {
			add("column %s is used twice (%s, set)", x.Column, prev)
		}
		seen[x.Column] = "set"
		if x.Value == "" {
			add("set.%s: value is required", x.Column)
		}
	}
	for _, cs := range s.Acceptance.Cases {
		if cs.After == nil {
			add("acceptance.cases[%q]: after is required for commands (the state after the request; unchanged is allowed)", cs.Name)
		}
		if len(cs.Steps) > 0 {
			add("acceptance.cases[%q]: steps are not supported for commands (each case starts from the fixtures)", cs.Name)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 组合命令(R3-2): 一个请求里按顺序执行的多个写操作,一个事务。条件更新、幂等新建是其中的操作。
//
//	种类: 组合命令
//	操作:
//	  - 扣减: { 更新: stock, 键: { sku: 输入.sku }, 设置: { available: "available + 输入.delta" },
//	            条件: "available + 输入.delta >= 0", 不满足: INSUFFICIENT_STOCK, 找不到时: "…" }
//	  - 记录: { 新建: stock_adjustments, 值: { sku: 扣减.sku, delta: 输入.delta } }
//	  - 支付: { 幂等新建: payments, 键: [order_id], 值: { … } }
//	输出:
//	  available: { 说明: …, 来自: 扣减.available }
//	  created:   { 说明: …, 来自: 支付.新建 }
// ---------------------------------------------------------------------------

// OpKinds: 操作的写法 → 内部名。
var OpKinds = map[string]string{"新建": "insert", "幂等新建": "insert_idempotent", "更新": "update", "删除": "delete",
	"更新多行": "update_many", "删除多行": "delete_many", // G13: 按条件改 / 删多行(docs/design/g13-multi-row-writes.md)
	"检查": "check", "新建或更新": "upsert"} // G7: 只读的检查 / 没有就新建、有了就按条件更新(docs/design/g7-code-verify.md)

// StatusWords: 错误的写法(G7: 不满足 / 找不到时 / 不通过 / 重放 的 { 原因: …, 错误: … })→ 错误码。
var StatusWords = map[string]string{"参数错误": "INVALID_ARGUMENT", "前提不满足": "FAILED_PRECONDITION", "资源耗尽": "RESOURCE_EXHAUSTED", "找不到": "NOT_FOUND"}

// StatusOK: 业务原因码能用的错误码(G7)。
func StatusOK(s string) bool {
	for _, v := range StatusWords {
		if v == s {
			return true
		}
	}
	return false
}

// parseReject: { 原因: 原因码, 错误: 参数错误 | 前提不满足 | 资源耗尽 | 找不到 }(G7)。
func parseReject(d Design, where string, v *yaml.Node) (spec.Reject, bool) {
	if v == nil || v.Kind != yaml.MappingNode {
		d.Err("%s: 写成 { 原因: 原因码, 错误: 参数错误 / 前提不满足 / 资源耗尽 / 找不到 }", where)
		return spec.Reject{}, false
	}
	checkNodeKeys(d, v, where, "原因", "错误")
	var r spec.Reject
	if n := nodeChild(v, "原因"); n != nil {
		r.Reason = strings.TrimSpace(n.Value)
	}
	if n := nodeChild(v, "错误"); n != nil {
		r.Status = StatusWords[strings.TrimSpace(n.Value)]
		if r.Status == "" {
			d.Err("%s: 错误 写 参数错误 / 前提不满足 / 资源耗尽 / 找不到(不是 %s)", where, n.Value)
			return r, false
		}
	}
	if !reasonCode(r.Reason) || r.Status == "" {
		d.Err("%s: 原因 写原因码(大写英文字母、数字、_),错误 写 参数错误 / 前提不满足 / 资源耗尽 / 找不到", where)
		return r, false
	}
	return r, true
}

// VerifyKinds: 验证方式的写法 → 内部名(G7)。
var VerifyKinds = map[string]string{"签名码": "signed", "计数标签": "sun"}

// SigBytesDefault / SigBytesMin / SigBytesMax: 签名码的签名截断到几个字节。
const (
	SigBytesDefault = 16
	SigBytesMin     = 8
	SigBytesMax     = 32
)

// WindowMin / WindowMax: 计数标签的 乱序(落后最大的计数多少以内的还认)。1 = 只认比上次大的,和不写一样,所以从 2 开始。
const (
	WindowMin = 2
	WindowMax = 32
)

// parseVerify: 验证(G7): { 码: 输入.x, 得到: { 名字: { 类型, 长度 / 范围 } }, 方式: [ - 名字: { 签名码 / 计数标签: {…} } ], 不通过, 重放 }。
func parseVerify(d Design, n *yaml.Node) *spec.Verify {
	if n == nil {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		d.Err("验证: 写成 { 码: 输入.code, 得到: {…}, 方式: [...], 不通过: {…} }")
		return nil
	}
	checkNodeKeys(d, n, "验证", "码", "得到", "方式", "不通过", "重放")
	v := &spec.Verify{}
	if c := nodeChild(n, "码"); c != nil {
		name, ok := strings.CutPrefix(strings.TrimSpace(c.Value), "输入.")
		if !ok || name == "" {
			d.Err("验证: 码 写成 输入.名字(敏感的输入)")
		}
		v.Code = name
	} else {
		d.Err("验证: 缺少 码(输入.名字)")
	}
	if f := nodeChild(n, "得到"); f != nil && f.Kind == yaml.MappingNode && len(f.Content) > 0 {
		for i := 0; i+1 < len(f.Content); i += 2 {
			name, body := f.Content[i].Value, f.Content[i+1]
			where := "验证 得到 " + name
			checkNodeKeys(d, body, where, "类型", "长度", "范围", "说明")
			fd := spec.VerifyField{Name: name}
			if t := nodeChild(body, "类型"); t != nil {
				fd.Type = strings.TrimSpace(t.Value)
			}
			switch fd.Type {
			case "文本":
				fd.Min, fd.Max = 1, 64
				if l := nodeChild(body, "长度"); l != nil {
					lo, hi, ok := intRange(l.Value)
					if !ok || lo < 1 || hi > 64 || lo > hi {
						d.Err("%s: 长度 写 1~64 以内的 下限~上限", where)
					}
					fd.Min, fd.Max = lo, hi
				}
			case "整数32", "整数64":
				fd.Min, fd.Max = 1, 1<<31-1
				if fd.Type == "整数64" {
					fd.Max = 1<<53 - 1
				}
				if r := nodeChild(body, "范围"); r != nil {
					lo, hi, ok := intRange(r.Value)
					if !ok || lo < 1 || hi > fd.Max || lo > hi {
						d.Err("%s: 范围 写 1~%d 以内的 下限~上限(码里的整数是正数)", where, fd.Max)
					}
					fd.Min, fd.Max = lo, hi
				}
			default:
				d.Err("%s: 类型 写 文本 / 整数32 / 整数64", where)
			}
			v.Fields = append(v.Fields, fd)
		}
	} else {
		d.Err("验证: 缺少 得到(码里的字段: { 名字: { 类型: 文本, 长度: 1~16 } })")
	}
	if m := nodeChild(n, "方式"); m != nil && m.Kind == yaml.SequenceNode && len(m.Content) > 0 {
		for _, item := range m.Content {
			if item.Kind != yaml.MappingNode || len(item.Content) != 2 || item.Content[1].Kind != yaml.MappingNode || len(item.Content[1].Content) != 2 {
				d.Err("验证 方式 第 %d 行: 写成 - 名字: { 签名码: { … } } / - 名字: { 计数标签: { … } }", item.Line)
				continue
			}
			name := item.Content[0].Value
			kw, body := item.Content[1].Content[0].Value, item.Content[1].Content[1]
			kind, ok := VerifyKinds[kw]
			where := "验证 方式 " + name
			if !ok {
				d.Err("%s: 写 签名码 / 计数标签(不是 %s)", where, kw)
				continue
			}
			vm := spec.VerifyMethod{Name: name, Kind: kind}
			if kind == "signed" {
				checkNodeKeys(d, body, where, "密钥", "域", "路径", "签名")
				vm.SigBytes = SigBytesDefault
				if sb := nodeChild(body, "签名"); sb != nil {
					k, err := strconv.Atoi(strings.TrimSpace(sb.Value))
					if err != nil || k < SigBytesMin || k > SigBytesMax {
						d.Err("%s: 签名 写截断的字节数 %d~%d", where, SigBytesMin, SigBytesMax)
					}
					vm.SigBytes = k
				}
				if dm := nodeChild(body, "域"); dm != nil {
					vm.Domain = strings.TrimSpace(dm.Value)
				}
			} else {
				checkNodeKeys(d, body, where, "密钥", "路径", "乱序")
				if w := nodeChild(body, "乱序"); w != nil {
					k, err := strconv.Atoi(strings.TrimSpace(w.Value))
					if err != nil || k < WindowMin || k > WindowMax {
						d.Err("%s: 乱序 写最多落后几次还认 %d~%d(不写 = 计数器只增不减)", where, WindowMin, WindowMax)
					}
					vm.Window = k
				}
			}
			if k := nodeChild(body, "密钥"); k != nil {
				vm.Key = strings.TrimSpace(k.Value)
			}
			if p := nodeChild(body, "路径"); p != nil {
				vm.Path = strings.TrimSpace(p.Value)
			}
			v.Methods = append(v.Methods, vm)
		}
	} else {
		d.Err("验证: 缺少 方式(- 名字: { 签名码: { 密钥, 域, 路径, 签名 } } / - 名字: { 计数标签: { 密钥, 路径, 乱序? } })")
	}
	if r := nodeChild(n, "不通过"); r != nil {
		v.Invalid, _ = parseReject(d, "验证 不通过", r)
	} else {
		d.Err("验证: 缺少 不通过({ 原因: 原因码, 错误: 参数错误 })")
	}
	if r := nodeChild(n, "重放"); r != nil {
		x, _ := parseReject(d, "验证 重放", r)
		v.Replay = &x
	}
	return v
}

// intRange: "1~16" → 1, 16。
func intRange(s string) (int64, int64, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "~")
	if !ok {
		return 0, 0, false
	}
	lo, err1 := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	hi, err2 := strconv.ParseInt(strings.TrimSpace(b), 10, 64)
	return lo, hi, err1 == nil && err2 == nil
}

// OpKeys: 一个操作可以写的键(除了种类本身)。
var OpKeys = []string{"键", "值", "设置", "条件", "不满足", "乐观锁", "找不到时", "仅当", "每项", "上限"}

// SkipWord: 不满足: 跳过(R4: 条件不成立不是错误,这个操作不做)。UpdatedWord: 仅当 操作名.已更新(前面的更新真的更新了)。
const (
	SkipWord    = "跳过"
	UpdatedWord = "已更新"
)

// CreatedWord: 输出 来自 操作名.新建 = 幂等新建是否真的插入了。
const CreatedWord = "新建"

// CountWord: 输出 / 值 操作名.行数 = 更新多行 / 删除多行 碰到了几行(G13)。
const CountWord = "行数"

// ManyLimitMax: 更新多行 / 删除多行 的 上限 的最大值(= 运行库 txn.MaxLimit)。
const ManyLimitMax = 1000

func init() {
	Register(&Exit{
		Kind: "command", Name: "组合命令", Cardinality: "one", Command: true,
		DesignKeys: []string{"操作", "发出", "生成", "验证"},
		Parse: func(d Design, p *spec.Pattern) {
			parseOps(d, p)
			p.Command.Emit = parseEmits(d, d.Node("发出"), "发出")
			p.Command.Gens = parseGens(d, d.Node("生成"))
			p.Command.Verify = parseVerify(d, d.Node("验证"))
		},
		Check: checkComposite,
		IR: func(s *spec.Spec, api *ir.API) error {
			api.Command = &ir.Command{Op: "command"}
			return nil
		},
	})
}

// GenMin / GenMax: 随机码的字符数(每个字符 5 位: 8 个 = 40 位,64 个 = 320 位)。
const (
	GenMin = 8
	GenMax = 64
)

// GenPrefixMax: 生成的码的前缀最多几个字符(G5)。
const GenPrefixMax = 8

// GenPrefixOK: 生成的码的前缀(G5): 1~8 个英文字母、数字、. _ -(码在 URL、请求头里原样用,不需要转义)。
func GenPrefixOK(s string) bool {
	if s == "" || len(s) > GenPrefixMax {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// parseGens: 生成(G2,docs/design/g2-random-digest.md): { 名字: { 随机码: 字符数 } }。
func parseGens(d Design, n *yaml.Node) []spec.Gen {
	if n == nil {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		d.Err("生成: 写成 { 名字: { 随机码: 12 } }")
		return nil
	}
	var out []spec.Gen
	for i := 0; i+1 < len(n.Content); i += 2 {
		name, body := n.Content[i].Value, n.Content[i+1]
		checkNodeKeys(d, body, "生成 "+name, "随机码", "前缀")
		v := nodeChild(body, "随机码")
		k, err := strconv.Atoi(strings.TrimSpace(func() string {
			if v == nil {
				return ""
			}
			return v.Value
		}()))
		if err != nil || k < GenMin || k > GenMax {
			d.Err("生成 %s: 随机码 写字符数 %d~%d(Crockford base32,每个字符 5 位)", name, GenMin, GenMax)
			continue
		}
		g := spec.Gen{Name: name, Len: k}
		if p := nodeChild(body, "前缀"); p != nil { // G5: 固定的前缀(编号的种类 P / D、凭证的版本 tk1. …)
			g.Prefix = p.Value
			if !GenPrefixOK(g.Prefix) {
				d.Err("生成 %s: 前缀 写 1~%d 个英文字母、数字、. _ -(例: P、tk1.)", name, GenPrefixMax)
				continue
			}
		}
		out = append(out, g)
	}
	return out
}

// parseOps: 操作的列表 → spec(表达式保持设计稿的写法;设计编译器解释名字、换掉枚举的值名)。
func parseOps(d Design, p *spec.Pattern) {
	if p.Command == nil {
		p.Command = &spec.Command{}
	}
	n := d.Node("操作")
	if n == nil || n.Kind != yaml.SequenceNode || len(n.Content) == 0 {
		d.Err("组合命令: 缺少 操作(写操作的列表: - 名字: { 新建 / 幂等新建 / 更新 / 删除: 表, … })")
		return
	}
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 || item.Content[1].Kind != yaml.MappingNode {
			d.Err("操作 第 %d 行: 每个操作写成 - 名字: { 更新: 表, … }", item.Line)
			continue
		}
		name, body := item.Content[0].Value, item.Content[1]
		op := spec.CommandOp{Name: name}
		for i := 0; i+1 < len(body.Content); i += 2 {
			k, v := body.Content[i].Value, body.Content[i+1]
			if kind, ok := OpKinds[k]; ok {
				if op.Kind != "" {
					d.Err("操作 %s: 新建 / 幂等新建 / 更新 / 删除 / 更新多行 / 删除多行 只能写一个", name)
				}
				op.Kind, op.Table = kind, strings.TrimSpace(v.Value)
				continue
			}
			switch k {
			case "键":
				if v.Kind == yaml.SequenceNode { // 幂等新建: 键的列
					for _, c := range v.Content {
						op.Conflict = append(op.Conflict, strings.TrimSpace(c.Value))
					}
					continue
				}
				op.Key = append(op.Key, colExprs(d, name, k, v)...)
			case "值", "设置":
				op.Values = append(op.Values, colExprs(d, name, k, v)...)
			case "乐观锁":
				if xs := colExprs(d, name, k, v); len(xs) == 1 {
					op.Lock = &xs[0]
				} else {
					d.Err("操作 %s: 乐观锁 写成 { 版本列: 输入.version }", name)
				}
			case "条件":
				op.Cond = strings.TrimSpace(v.Value)
			case "不满足":
				if v.Kind == yaml.MappingNode { // G7: { 原因, 错误 }
					if r, ok := parseReject(d, "操作 "+name+" 不满足", v); ok {
						op.Unmet, op.UnmetStatus = r.Reason, r.Status
					}
					continue
				}
				if u := strings.TrimSpace(v.Value); u == SkipWord {
					op.Skip = true
				} else {
					op.Unmet = u
				}
			case "仅当":
				op.Only = strings.TrimSpace(v.Value)
			case "找不到时":
				if v.Kind == yaml.MappingNode { // G7: { 原因, 错误 }
					if r, ok := parseReject(d, "操作 "+name+" 找不到时", v); ok {
						op.NotFoundCode, op.NotFoundStatus = r.Reason, r.Status
						op.NotFound = "not found"
					}
					continue
				}
				if strings.TrimSpace(v.Value) == SkipWord { // G5: 行不存在不是错误,这个操作不做
					op.NotFoundSkip = true
					continue
				}
				op.NotFound = v.Value
			case "上限": // G13: 更新多行 / 删除多行 最多几行
				n, err := strconv.Atoi(strings.TrimSpace(v.Value))
				if err != nil || n < 1 || n > ManyLimitMax {
					d.Err("操作 %s: 上限 写 1~%d 的整数(最多改几行;超过 = 整个请求回滚,TOO_MANY_ROWS)", name, ManyLimitMax)
					continue
				}
				op.Limit = n
			case "每项":
				list, ok := strings.CutPrefix(strings.TrimSpace(v.Value), "输入.")
				if !ok || list == "" {
					d.Err("操作 %s: 每项 写成 输入.列表(组列表的输入)", name)
				}
				op.Each = list
			default:
				d.Err("操作 %s: 不认识的键 %s(可以写: 新建 / 幂等新建 / 更新 / 删除 + %s)", name, k, strings.Join(OpKeys, " / "))
			}
		}
		if op.Kind == "" {
			d.Err("操作 %s: 要写 新建 / 幂等新建 / 更新 / 删除 / 更新多行 / 删除多行 / 检查 / 新建或更新 中的一个(值 = 表)", name)
		}
		p.Command.Ops = append(p.Command.Ops, op)
	}
}

func colExprs(d Design, op, key string, v *yaml.Node) []spec.ColExpr {
	if v.Kind != yaml.MappingNode {
		d.Err("操作 %s: %s 写成 { 列: 值 }", op, key)
		return nil
	}
	var out []spec.ColExpr
	for i := 0; i+1 < len(v.Content); i += 2 {
		out = append(out, spec.ColExpr{Column: v.Content[i].Value, Expr: strings.TrimSpace(v.Content[i+1].Value)})
	}
	return out
}

// reasonCode: 业务原因码的写法(大写英文字母、数字、_)。
func reasonCode(s string) bool {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// IsReasonCode: 例子的 错误: 写的是业务原因码(不是错误码)。
// ReasonStatus: 原因码的错误码(G7: 设计稿写了 { 原因, 错误 } 的那个;没写的 = FAILED_PRECONDITION)。
func ReasonStatus(c *spec.Command, s string) string {
	if c != nil {
		for _, op := range c.Ops {
			if op.Unmet == s && op.UnmetStatus != "" {
				return op.UnmetStatus
			}
			if op.NotFoundCode == s && op.NotFoundStatus != "" {
				return op.NotFoundStatus
			}
		}
		if v := c.Verify; v != nil {
			if v.Invalid.Reason == s && v.Invalid.Status != "" {
				return v.Invalid.Status
			}
			if v.Replay != nil && v.Replay.Reason == s && v.Replay.Status != "" {
				return v.Replay.Status
			}
		}
	}
	return "FAILED_PRECONDITION"
}

func IsReasonCode(c *spec.Command, s string) bool {
	if c == nil {
		return false
	}
	for _, op := range c.Ops {
		if op.Unmet == s || op.NotFoundCode == s || (s == "TOO_MANY_ROWS" && (op.Kind == "update_many" || op.Kind == "delete_many")) {
			return true
		}
	}
	if v := c.Verify; v != nil && (v.Invalid.Reason == s || (v.Replay != nil && v.Replay.Reason == s)) {
		return true
	}
	return false
}

func checkComposite(s *spec.Spec) []string {
	var out []string
	add := func(f string, a ...any) { out = append(out, fmt.Sprintf("pattern command: "+f, a...)) }
	c := s.Pattern.Command
	if c == nil || len(c.Ops) == 0 {
		return []string{"pattern command: ops are required"}
	}
	if len(c.Key)+len(c.Write)+len(c.Set) > 0 || c.Lock != nil {
		add("key / write / lock / set are for 新建 / 按键更新 / 按键删除 (a composite command writes with ops)")
	}
	if s.Datasource.SQL != "" || s.Datasource.Table != "" || len(s.Datasource.Filters)+len(s.Datasource.Lookups)+len(s.Datasource.Where) > 0 {
		add("datasource is for queries (the ops name their tables)")
	}
	names := map[string]bool{}
	codes := map[string]bool{"OK": true, "NOT_FOUND": true, "ABORTED": true, "ALREADY_EXISTS": true, "INVALID_ARGUMENT": true,
		"FAILED_PRECONDITION": true, "INTERNAL": true, "UNAVAILABLE": true, "RESOURCE_EXHAUSTED": true}
	for i, op := range c.Ops {
		if op.Name == "" || names[op.Name] {
			add("ops[%d]: name %q is empty or used twice", i, op.Name)
		}
		names[op.Name] = true
		if op.Table == "" {
			add("ops[%d] %s: table is required", i, op.Name)
		}
		switch op.Kind {
		case "insert", "insert_idempotent":
			if len(op.Key) > 0 || op.Lock != nil || op.Cond != "" || op.NotFound != "" || op.NotFoundSkip {
				add("%s: key / lock / cond / not_found are for update and delete", op.Name)
			}
			if len(op.Values) == 0 {
				add("%s: values are required", op.Name)
			}
			if (op.Kind == "insert_idempotent") != (len(op.Conflict) > 0) {
				add("%s: conflict (the idempotency key) is required for insert_idempotent and only for it", op.Name)
			}
		case "check": // G7: 只读的检查
			if len(op.Key) == 0 || len(op.Values) > 0 || op.Lock != nil || len(op.Conflict) > 0 || op.Skip || op.NotFoundSkip || op.Each != "" {
				add("%s: check needs key (+ cond / unmet, not_found); no values / lock / conflict / skip / each", op.Name)
			}
			if op.NotFound == "" {
				add("%s: not_found is required for check", op.Name)
			}
		case "upsert": // G7: 没有就新建,有了就按条件更新
			if len(op.Key) > 0 || op.Lock != nil || op.NotFound != "" || op.NotFoundSkip || op.Skip || op.Each != "" {
				add("%s: upsert has conflict (the key) + values + cond / unmet; no key / lock / not_found / skip / each", op.Name)
			}
			if len(op.Conflict) == 0 || len(op.Values) <= len(op.Conflict) {
				add("%s: upsert needs conflict (the key) and values with at least one column besides the key", op.Name)
			}
		case "update", "delete":
			if len(op.Key) == 0 {
				add("%s: key is required", op.Name)
			}
			if (op.NotFound == "") == !op.NotFoundSkip {
				add("%s: not_found (or not_found_skip) is required, not both", op.Name)
			}
			if op.Kind == "update" && len(op.Values) == 0 {
				add("%s: values are required (what does the update change?)", op.Name)
			}
			if op.Kind == "delete" && (len(op.Values) > 0 || op.Cond != "") {
				add("%s: values / cond are for update", op.Name)
			}
			if len(op.Conflict) > 0 {
				add("%s: conflict is for insert_idempotent", op.Name)
			}
		case "update_many", "delete_many": // G13
			if len(op.Key) > 0 || op.Lock != nil || len(op.Conflict) > 0 || op.NotFound != "" || op.NotFoundSkip || op.Unmet != "" || op.Skip {
				add("%s: key / lock / conflict / not_found / unmet are not for %s (cond picks the rows)", op.Name, op.Kind)
			}
			if op.Cond == "" {
				add("%s: cond is required for %s (which rows; it must name the owner)", op.Name, op.Kind)
			}
			if op.Limit < 1 || op.Limit > ManyLimitMax {
				add("%s: limit %d (1..%d) is required for %s", op.Name, op.Limit, ManyLimitMax, op.Kind)
			}
			if op.Kind == "update_many" && len(op.Values) == 0 {
				add("%s: values are required (what does the update change?)", op.Name)
			}
			if op.Kind == "delete_many" && len(op.Values) > 0 {
				add("%s: values are for update_many", op.Name)
			}
			if op.Each != "" {
				add("%s: each is not for %s", op.Name, op.Kind)
			}
		default:
			add("%s: kind %q (insert / insert_idempotent / update / delete / update_many / delete_many / check / upsert)", op.Name, op.Kind)
		}
		if op.UnmetStatus != "" && (op.Unmet == "" || !StatusOK(op.UnmetStatus)) {
			add("%s: unmet_status %q needs unmet and one of %v", op.Name, op.UnmetStatus, StatusWords)
		}
		if (op.NotFoundCode != "") != (op.NotFoundStatus != "") || (op.NotFoundCode != "" && (!reasonCode(op.NotFoundCode) || !StatusOK(op.NotFoundStatus))) {
			add("%s: not_found_code and not_found_status go together (an UPPER_SNAKE reason and an error code)", op.Name)
		}
		if op.Limit != 0 && op.Kind != "update_many" && op.Kind != "delete_many" {
			add("%s: limit is for update_many / delete_many", op.Name)
		}
		if op.Kind == "update_many" || op.Kind == "delete_many" {
			// 条件选行,不需要原因码
		} else if (op.Cond != "") != (op.Unmet != "" || op.Skip) {
			add("%s: cond and unmet (or skip) go together (a condition needs the business reason code of its failure)", op.Name)
		}
		if op.Skip && op.Unmet != "" {
			add("%s: skip and unmet are exclusive", op.Name)
		}
		if op.Unmet != "" && (!reasonCode(op.Unmet) || codes[op.Unmet]) {
			add("%s: unmet %q must be an UPPER_SNAKE business reason code (not an error code)", op.Name, op.Unmet)
		}
	}
	out = append(out, checkMessaging(c, "pattern command: ")...)
	out = append(out, checkVerify(s, c)...)
	gens := map[string]bool{}
	for _, g := range c.Gens {
		if g.Len < GenMin || g.Len > GenMax {
			add("gens %s: len %d (%d..%d)", g.Name, g.Len, GenMin, GenMax)
		}
		if g.Prefix != "" && !GenPrefixOK(g.Prefix) {
			add("gens %s: prefix %q (1..%d of A-Z a-z 0-9 . _ -)", g.Name, g.Prefix, GenPrefixMax)
		}
		gens[g.Name] = true
	}
	for _, o := range c.Output {
		switch {
		case o.Gen != "" && !gens[o.Gen]:
			add("output %s: gen %q does not exist", o.Field, o.Gen)
		case o.Gen == "" && !names[o.Op]:
			add("output %s: op %q does not exist", o.Field, o.Op)
		case o.Created && o.Updated, o.Count && (o.Created || o.Updated):
			add("output %s: created / updated / count are exclusive", o.Field)
		}
	}
	for _, cs := range s.Acceptance.Cases {
		if cs.After == nil {
			add("acceptance.cases[%q]: after is required for commands", cs.Name)
		}
		if len(cs.Steps) > 0 {
			add("acceptance.cases[%q]: steps are not supported for commands", cs.Name)
		}
	}
	return out
}

// checkVerify: 验证(G7)的形状。
func checkVerify(s *spec.Spec, c *spec.Command) []string {
	v := c.Verify
	if v == nil {
		return nil
	}
	var out []string
	add := func(f string, a ...any) { out = append(out, fmt.Sprintf("pattern command: verify: "+f, a...)) }
	if v.Code == "" {
		add("code (the sensitive input) is required")
	}
	if len(v.Fields) == 0 || len(v.Methods) == 0 {
		add("fields and methods are required")
	}
	seen := map[string]bool{}
	for _, f := range v.Fields {
		if !isFieldName(f.Name) || seen[f.Name] {
			add("field %q: a lower_snake name, not repeated", f.Name)
		}
		seen[f.Name] = true
		switch f.Type {
		case "文本", "整数32", "整数64":
		default:
			add("field %s: type %q (文本 / 整数32 / 整数64)", f.Name, f.Type)
		}
		if f.Min < 1 || f.Min > f.Max {
			add("field %s: range %d..%d", f.Name, f.Min, f.Max)
		}
	}
	names, paths := map[string]bool{}, map[string]bool{}
	counter, window := false, 0
	for _, m := range v.Methods {
		if m.Kind != "sun" && m.Window != 0 {
			add("method %s: window is for sun", m.Name)
		}
		if m.Name == "" || names[m.Name] || len(m.Name) > 64 {
			add("method %q: a name (≤ 64 bytes), not repeated", m.Name)
		}
		names[m.Name] = true
		if !EnvNameOK(m.Key) {
			add("method %s: key %q must be an environment variable name", m.Name, m.Key)
		}
		if !pathOK(m.Path) || paths[m.Path] {
			add("method %s: path %q: /…/ or /…/x. (A-Z a-z 0-9 _ -), different for each method", m.Name, m.Path)
		}
		paths[m.Path] = true
		switch m.Kind {
		case "signed":
			if m.Domain == "" || strings.ContainsAny(m.Domain, "|\n") || m.SigBytes < SigBytesMin || m.SigBytes > SigBytesMax {
				add("method %s: signed needs domain (no |) and sig_bytes %d..%d", m.Name, SigBytesMin, SigBytesMax)
			}
		case "sun":
			if m.Window != 0 && (m.Window < WindowMin || m.Window > WindowMax) {
				add("method %s: window %d: 0 (only forward) or %d..%d", m.Name, m.Window, WindowMin, WindowMax)
			}
			if counter && m.Window != window {
				add("method %s: every counter tag of one command has the same window (乱序)", m.Name)
			}
			counter, window = true, m.Window
			if m.Domain != "" || m.SigBytes != 0 {
				add("method %s: domain / sig_bytes are for signed", m.Name)
			}
			continue
		default:
			add("method %s: kind %q (signed / sun)", m.Name, m.Kind)
		}
	}
	if counter != (v.Replay != nil) {
		add("replay (reason + status) is required when (and only when) a method is sun (a counter tag)")
	}
	for _, r := range append([]*spec.Reject{&v.Invalid}, v.Replay) {
		if r != nil && (!reasonCode(r.Reason) || !StatusOK(r.Status)) {
			add("reject %q / %q: an UPPER_SNAKE reason and an error code", r.Reason, r.Status)
		}
	}
	return out
}

func isFieldName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// EnvNameOK: 环境变量的名字(大写英文字母、数字、_,字母开头)。
func EnvNameOK(s string) bool {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// pathOK: 路径的前缀 /a/ 或者 /a/b/(A-Z a-z 0-9 _ -);最后一段可以是 名字.(/a/b.: 和 /a/ 下别的码分开)。
func pathOK(p string) bool {
	if i := strings.LastIndexByte(p, '/'); i >= 0 && len(p) > i+2 && p[len(p)-1] == '.' {
		p = p[:len(p)-1] + "/"
	}
	if len(p) < 3 || p[0] != '/' || p[len(p)-1] != '/' || strings.Contains(p, "//") {
		return false
	}
	for _, r := range p {
		if !(r == '/' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
