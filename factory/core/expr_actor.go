package core

// actor: 登录者(text,不为 NULL;docs/design/runtime-auth.md)。值不来自请求体: 运行库的认证结果(测试时由请求头指定,
// 见 ActorParam)。设计稿的 `固定条件: owner_id = 登录者`。

import "fmt"

// ActorParam: actor() 的值在参考求值器的 Params 里的键,也是 SQL 里的参数名(sqlc.arg(factory_actor))。
// 适配器把它接到运行库的登录者(actor.From(ctx));请求(proto)里没有这个字段 —— 客户端没有办法冒充别人。
const ActorParam = "factory_actor"

func Actor() *Expr { return &Expr{Op: "actor"} }

func init() {
	registerExpr(exprPrim{
		op:      "actor",
		request: true,
		typeOf: func(_ *Pipeline, e *Expr, _ Schema) (Type, error) {
			if len(e.Args) != 0 {
				return Type{}, fmt.Errorf("actor 没有参数")
			}
			return Type{Kind: Text}, nil
		},
		eval: func(_ *Pipeline, _ *Expr, _ Row, _ Schema, params Params) (any, error) {
			s, ok := params[ActorParam].(string)
			if !ok || s == "" {
				return nil, fmt.Errorf("actor(): 参数 %s 没有给(测试要指定登录者)", ActorParam)
			}
			return s, nil
		},
		sql: func(g *sqlGen, _ *Expr, _ *sqlLevel, _ bool) (string, error) {
			s, _ := g.param(ActorParam)
			return s, nil
		},
	})
}

// UsesActor: 表达式里有没有 actor()。
func UsesActor(e *Expr) bool { return usesOp(e, "actor") }

// UsesActor: 流水线里有没有 actor()(适配器要接登录者、测试要指定登录者)。
func (p *Pipeline) UsesActor() bool {
	for _, st := range p.Steps {
		if UsesActor(st.Pred) || (st.AsOf != nil && UsesActor(st.AsOf.Ref)) {
			return true
		}
		for _, x := range st.Project {
			if UsesActor(x.Expr) {
				return true
			}
		}
	}
	return false
}

func usesOp(e *Expr, op string) bool {
	if e == nil {
		return false
	}
	if e.Op == op {
		return true
	}
	for _, a := range e.Args {
		if usesOp(a, op) {
			return true
		}
	}
	return false
}
