package exits

// R7(docs/design/r7-aggregates.md): 聚合命令 / 聚合读取。读、锁、写回、版本、防重复提交、操作记录由运行时的
// aggexec 做;人(或 AI)只写规则包里的纯函数。聚合的声明在领域的 聚合.yaml(factory/design/aggregate.go)。
//
//	种类: 聚合命令
//	聚合: counters              # 聚合.yaml 里声明的聚合
//	键: 输入.counter_id          # 或 登录者(只能改自己的)
//	不存在时: 新建               # 或 报错(NOT_FOUND)
//	函数: counter.Add            # 规则包里的纯函数: func(状态, 输入, aggregate.Env) (状态, 结果, []aggregate.Event, error)
//	视图: counter.View           # 可选: 响应里的「命令之后的视图」(不写 = 聚合声明的 视图)
//
//	参考:                        # R7-2(§3.4): 纯函数要的别的数据,按键读(最多 4 个,不加锁),值写进操作记录
//	  product: { 表: products, 键: { sku: 输入.sku }, 找不到时: 报错 PRODUCT_NOT_FOUND }
//	  other:   { 聚合: counters, 键: 输入.other_id, 视图: counter.View, 找不到时: 空 }
//	发出: [ counter.reached ]    # R7-2: 纯函数只能发这里声明过的类型(契约 = 消息.yaml / 共享目录);和写回同一个事务进 outbox
//
//	种类: 聚合读取
//	聚合: counters
//	键: 输入.counter_id
//	不存在时: 报错               # 或 初始(用初始状态的视图回答,version = 0);不写 = 报错
//	函数: counter.View           # 视图函数: func(状态, aggregate.Env) 视图
//
//	种类: 聚合消息处理           # R7-2(§6.3): 收到消息 → 对一份聚合执行纯函数(R4 的去重、重试、死信不变)
//	收到: order.cancelled
//	聚合: carts
//	键: 消息.customer_id
//	不存在时: 报错               # 报错 = 毒消息(进死信)
//	函数: cart.Restore           # func(状态, 消息的 data, aggregate.Env) (…);业务拒绝 = 确认 + 业务结果 rejected:<原因码>
//	去重: 消息.order_id          # 同一个值只执行一次(聚合的请求编号 = 它的 UUID 化)

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"apifactory/factory/ir"
	"apifactory/factory/proj"
	"apifactory/factory/spec"
)

// AggRequestID: 聚合命令的请求里工厂加的字段(客户端生成的 UUID;⚖️ A5 必填)。
const AggRequestID = "request_id"

// AggActorKey: spec 的 aggregate.key 写 登录者 时的值。
const AggActorKey = "$actor"

// AggMaxRefs: 一个命令最多几个参考(§3.4)。
const AggMaxRefs = 4

func init() {
	for _, k := range []struct{ kind, name, missing string }{{"aggregate_command", "聚合命令", "新建"}, {"aggregate_view", "聚合读取", "初始"}, {"aggregate_message", "聚合消息处理", "新建"}} {
		k := k
		keys := []string{"聚合", "键", "不存在时", "函数", "视图"}
		switch k.kind {
		case "aggregate_command":
			keys = append(keys, "参考", "发出", "预处理")
		case "aggregate_message":
			keys = []string{"收到", "聚合", "键", "不存在时", "函数", "去重", "参考", "发出"}
		}
		Register(&Exit{
			Kind: k.kind, Name: k.name, Cardinality: "one", Command: true,
			DesignKeys: keys,
			Parse: func(d Design, p *spec.Pattern) {
				a := &spec.Aggregate{Name: d.Str("聚合"), Func: d.Str("函数"), View: d.Str("视图"), Kind: strings.TrimPrefix(k.kind, "aggregate_")}
				if k.kind == "aggregate_command" {
					a.Prepare = d.Str("预处理")
				}
				prefix := "输入."
				if a.Kind == "message" {
					prefix = "消息."
				}
				switch key := d.Str("键"); {
				case key == "登录者" && a.Kind != "message":
					a.Key = AggActorKey
				case strings.HasPrefix(key, prefix):
					a.Key = strings.TrimPrefix(key, prefix)
				case a.Kind == "message":
					d.Err("键: 写成 消息.<字段>(现在是 %q)", key)
				default:
					d.Err("键: 写成 输入.<字段> 或 登录者(现在是 %q)", key)
				}
				if a.Kind == "message" {
					if t := d.Str("收到"); t != "" {
						p.Command = &spec.Command{Receive: &spec.MessageRef{Type: t}}
					} else {
						d.Err("聚合消息处理: 缺少 收到(消息类型)")
					}
					dd, ok := strings.CutPrefix(d.Str("去重"), "消息.")
					if !ok || dd == "" {
						d.Err("去重: 写成 消息.<字段>(同一个值只执行一次;例: 消息.order_id)")
					}
					a.Dedup = dd
				}
				if n := d.Node("参考"); n != nil {
					a.Refs = parseAggRefs(d, n, prefix)
				}
				if n := d.Node("发出"); n != nil {
					if n.Kind != yaml.SequenceNode {
						d.Err("发出: 写成消息类型的列表(例: [ cart.checked_out ];data 由纯函数给)")
					}
					for _, c := range n.Content {
						if c.Kind != yaml.ScalarNode || c.Value == "" {
							d.Err("发出: 每项写一个消息类型(聚合的 data 由纯函数给,不写值)")
							continue
						}
						a.Emits = append(a.Emits, c.Value)
					}
					if len(a.Emits) > 0 {
						if p.Command == nil {
							p.Command = &spec.Command{}
						}
						for _, t := range a.Emits {
							p.Command.Emit = append(p.Command.Emit, spec.Emit{Type: t})
						}
					}
				}
				switch m := d.Str("不存在时"); m {
				case k.missing:
					a.Create = true
				case "报错":
				case "":
					if k.kind == "aggregate_command" { // 命令: 必须写(新建还是报错是业务的决定);读取: 不写 = 报错(NOT_FOUND)
						d.Err("不存在时: 写 新建 或 报错")
					}
				default:
					d.Err("不存在时: 只能是 %s / 报错(现在是 %q)", k.missing, m)
				}
				if a.Name == "" || a.Func == "" {
					d.Err("%s: 要写 聚合 和 函数", k.name)
				}
				if a.Kind == "view" && a.View != "" {
					d.Err("聚合读取: 视图函数写在 函数 里(不写 视图)")
				}
				p.Aggregate = a
			},
			Check: func(s *spec.Spec) []string {
				a := s.Pattern.Aggregate
				if a == nil {
					return []string{"pattern " + k.kind + ": aggregate is required"}
				}
				var out []string
				if a.Name == "" || a.KeyColumn == "" || a.Package == "" || a.State == "" || a.New == "" || a.Schema < 1 || a.MaxBytes <= 0 {
					out = append(out, "pattern "+k.kind+": aggregate declaration incomplete (name / key_column / package / state / new / schema / max_bytes)")
				}
				if a.Key == "" || a.Func == "" {
					out = append(out, "pattern "+k.kind+": aggregate.key and aggregate.func are required")
				}
				if a.Schema > 1 && a.Migrate == "" {
					out = append(out, "pattern "+k.kind+": schema > 1 needs a migration function")
				}
				if len(a.Refs) > AggMaxRefs {
					out = append(out, fmt.Sprintf("pattern %s: at most %d refs", k.kind, AggMaxRefs))
				}
				for _, r := range a.Refs {
					if r.Missing != "" && !contains(a.Reasons, r.Missing) {
						out = append(out, fmt.Sprintf("pattern %s: ref %s: reason %s is not declared", k.kind, r.Name, r.Missing))
					}
				}
				if (a.Prepare == "") != (len(a.Sensitive) == 0) {
					out = append(out, "pattern "+k.kind+": prepare and sensitive go together (G6)")
				}
				for _, n := range a.Sensitive {
					if n == a.Key {
						out = append(out, "pattern "+k.kind+": sensitive input "+n+" cannot be the aggregate key")
					}
					for _, r := range a.Refs {
						if contains(r.Inputs, n) {
							out = append(out, "pattern "+k.kind+": sensitive input "+n+" cannot be a ref key ("+r.Name+")")
						}
					}
				}
				if a.Kind == "message" && (a.Dedup == "" || s.Pattern.Command == nil || s.Pattern.Command.Receive == nil) {
					out = append(out, "pattern "+k.kind+": receive and dedup are required")
				}
				return out
			},
			IR: func(s *spec.Spec, api *ir.API) error { return aggregateIR(s, api) },
		})
	}
}

// aggregateIR: spec → IR(规则包的完整导入路径;交给纯函数的请求字段)。
func aggregateIR(s *spec.Spec, api *ir.API) error {
	a := s.Pattern.Aggregate
	pkg := a.Package
	if !a.External {
		mod, err := proj.Module()
		if err != nil {
			return err
		}
		pkg = mod + "/" + a.Package
	}
	x := &ir.Aggregate{
		Name: a.Name, KeyColumn: a.KeyColumn, KeyType: a.KeyType, Package: pkg, State: a.State, New: a.New, Migrate: a.Migrate,
		Schema: a.Schema, MaxBytes: a.MaxBytes, Reasons: a.Reasons, TimeZone: a.TimeZone,
		Kind: a.Kind, Key: a.Key, Create: a.Create, Func: a.Func, View: a.View,
	}
	for _, f := range api.Request.Fields {
		if f.Name == AggRequestID && a.Kind == "command" {
			continue
		}
		x.Inputs = append(x.Inputs, f.Name)
	}
	if a.Key != AggActorKey && api.Request.Field(a.Key) == nil {
		return fmt.Errorf("aggregate.key: %s is not a request field", a.Key)
	}
	for _, e := range a.Examples {
		ex := ir.AggExample{Name: e.Name, Before: e.Before, Request: e.Request, Now: e.Now, Seed: e.Seed, Actor: e.Actor,
			Result: e.Result, View: e.View, Error: e.Error, After: e.After, Unchanged: e.Unchanged, Refs: e.Refs, EmitsSet: e.EmitsSet, BeforeSchema: e.BeforeSchema}
		for _, m := range e.Emits {
			ex.Emits = append(ex.Emits, ir.AggEmitted{Type: m.Type, Data: m.Data})
		}
		x.Examples = append(x.Examples, ex)
	}
	x.Emits, x.Dedup = a.Emits, a.Dedup
	x.Prepare, x.Sensitive = a.Prepare, a.Sensitive
	for _, m := range a.MigrateExamples {
		x.MigrateExamples = append(x.MigrateExamples, ir.AggMigrateExample{Name: m.Name, From: m.From, Old: m.Old, New: m.New})
	}
	for _, r := range a.Refs {
		xr := ir.AggRef{Name: r.Name, Table: r.Table, Columns: r.Columns, Inputs: r.Inputs, View: r.View, Missing: r.Missing}
		for _, in := range r.Inputs {
			if api.Request.Field(in) == nil {
				return fmt.Errorf("ref %s: %s is not a request field", r.Name, in)
			}
		}
		if r.Aggregate != "" {
			rp := r.AggPackage
			if !r.AggExternal {
				mod, err := proj.Module()
				if err != nil {
					return err
				}
				rp = mod + "/" + rp
			}
			xr.Ref = &ir.Aggregate{Name: r.Aggregate, KeyColumn: r.AggKeyColumn, Package: rp, State: r.AggState, New: r.AggNew, Migrate: r.AggMigrate,
				Schema: r.AggSchema, MaxBytes: r.AggMaxBytes, TimeZone: a.TimeZone}
		}
		x.Refs = append(x.Refs, xr)
	}
	api.Command = &ir.Command{Op: "aggregate"}
	api.Aggregate = x
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// parseAggRefs: 参考: { 名字: { 表: t, 键: { 列: 输入.x }, 找不到时: 报错 原因码 | 空 } | { 聚合: n, 键: 输入.x, 视图: 包.函数, 找不到时: … } }
func parseAggRefs(d Design, n *yaml.Node, prefix string) []spec.AggRef {
	if n.Kind != yaml.MappingNode {
		d.Err("参考: 写成 { 名字: { 表: …, 键: { 列: %sx }, 找不到时: 报错 原因码 } }", prefix)
		return nil
	}
	var out []spec.AggRef
	for i := 0; i+1 < len(n.Content); i += 2 {
		name, body := n.Content[i].Value, n.Content[i+1]
		r := spec.AggRef{Name: name}
		if body.Kind != yaml.MappingNode {
			d.Err("参考 %s: 写成 { 表: …, 键: …, 找不到时: … }", name)
			continue
		}
		var key *yaml.Node
		for j := 0; j+1 < len(body.Content); j += 2 {
			k, v := body.Content[j].Value, body.Content[j+1]
			switch k {
			case "表":
				r.Table = v.Value
			case "聚合":
				r.Aggregate = v.Value
			case "键":
				key = v
			case "视图":
				r.View = v.Value
			case "找不到时":
				switch w := strings.Fields(v.Value); {
				case len(w) == 1 && w[0] == "空":
				case len(w) == 2 && w[0] == "报错":
					r.Missing = w[1]
				default:
					d.Err("参考 %s 的 找不到时: 写 空 或 报错 <原因码>(现在是 %q)", name, v.Value)
				}
			default:
				d.Err("参考 %s: 不认识的键 %s(表 / 聚合 / 键 / 视图 / 找不到时)", name, k)
			}
		}
		input := func(s string) string {
			x, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
			if !ok || x == "" {
				d.Err("参考 %s 的 键: 值写成 %s<字段>(现在是 %q)", name, prefix, s)
			}
			return x
		}
		switch {
		case (r.Table == "") == (r.Aggregate == ""):
			d.Err("参考 %s: 写 表 或者 聚合(二选一)", name)
		case key == nil:
			d.Err("参考 %s: 缺少 键", name)
		case r.Table != "":
			if key.Kind != yaml.MappingNode {
				d.Err("参考 %s 的 键: 表 的键写成 { 列: %s<字段> }(主键或唯一键的全部列)", name, prefix)
				break
			}
			if r.View != "" {
				d.Err("参考 %s: 表 不写 视图", name)
			}
			for j := 0; j+1 < len(key.Content); j += 2 {
				r.Columns = append(r.Columns, key.Content[j].Value)
				r.Inputs = append(r.Inputs, input(key.Content[j+1].Value))
			}
		default:
			if key.Kind != yaml.ScalarNode {
				d.Err("参考 %s 的 键: 聚合 的键写成 %s<字段>", name, prefix)
				break
			}
			if r.View == "" {
				d.Err("参考 %s: 聚合 要写 视图(纯函数只看到另一份聚合的视图)", name)
			}
			r.Inputs = []string{input(key.Value)}
		}
		out = append(out, r)
	}
	return out
}
