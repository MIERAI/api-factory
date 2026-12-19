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
//	种类: 聚合读取
//	聚合: counters
//	键: 输入.counter_id
//	不存在时: 报错               # 或 初始(用初始状态的视图回答,version = 0);不写 = 报错
//	函数: counter.View           # 视图函数: func(状态, aggregate.Env) 视图

import (
	"fmt"
	"strings"

	"apifactory/factory/ir"
	"apifactory/factory/proj"
	"apifactory/factory/spec"
)

// AggRequestID: 聚合命令的请求里工厂加的字段(客户端生成的 UUID;⚖️ A5 必填)。
const AggRequestID = "request_id"

// AggActorKey: spec 的 aggregate.key 写 登录者 时的值。
const AggActorKey = "$actor"

func init() {
	for _, k := range []struct{ kind, name, missing string }{{"aggregate_command", "聚合命令", "新建"}, {"aggregate_view", "聚合读取", "初始"}} {
		k := k
		Register(&Exit{
			Kind: k.kind, Name: k.name, Cardinality: "one", Command: true,
			DesignKeys: []string{"聚合", "键", "不存在时", "函数", "视图"},
			Parse: func(d Design, p *spec.Pattern) {
				a := &spec.Aggregate{Name: d.Str("聚合"), Func: d.Str("函数"), View: d.Str("视图"), Kind: strings.TrimPrefix(k.kind, "aggregate_")}
				switch key := d.Str("键"); {
				case key == "登录者":
					a.Key = AggActorKey
				case strings.HasPrefix(key, "输入."):
					a.Key = strings.TrimPrefix(key, "输入.")
				default:
					d.Err("键: 写成 输入.<字段> 或 登录者(现在是 %q)", key)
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
		x.Examples = append(x.Examples, ir.AggExample{Name: e.Name, Before: e.Before, Request: e.Request, Now: e.Now, Seed: e.Seed, Actor: e.Actor,
			Result: e.Result, View: e.View, Error: e.Error, After: e.After, Unchanged: e.Unchanged})
	}
	api.Command = &ir.Command{Op: "aggregate"}
	api.Aggregate = x
	return nil
}
