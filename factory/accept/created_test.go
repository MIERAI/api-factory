package accept

import (
	"testing"

	"apifactory/factory/command"
	"apifactory/factory/ir"
)

// 并发的幂等新建: 期望几个 新建 = true 的回答,按参考模型一个一个执行的结果算,不写死成 1。
// 组合命令: 使用(幂等新建使用记录)→ 关系(幂等新建关系),输出 新建 来自 关系。
func TestWantCreated(t *testing.T) {
	outs := []ir.CommandOut{{Field: "since", Op: "关系", Column: "since"}, {Field: "added", Op: "关系", Created: true}}
	ops := []ir.CommandOp{{Name: "使用"}, {Name: "关系"}}
	res := func(use, rel bool) command.ProgResult {
		return command.ProgResult{Outcome: command.OK, Failed: -1, Ops: []command.OpResult{{Ran: true, Created: use}, {Ran: true, Created: rel}}}
	}
	cases := []struct {
		name string
		rs   []command.ProgResult
		want int
	}{
		// 正常: 第一个请求新建使用记录和关系,后面的都命中已有的行
		{"正常", []command.ProgResult{res(true, true), res(false, false), res(false, false)}, 1},
		// 本来就是关系: 使用记录是新的(瞄准的幂等新建),关系本来就有 → 没有一个回答是 新建 = true
		{"本来就有关系", []command.ProgResult{res(true, false), res(false, false), res(false, false)}, 0},
		// 失败的请求不算
		{"失败不算", []command.ProgResult{{Outcome: command.Unmet, Failed: 0}, res(true, true)}, 1},
	}
	for _, c := range cases {
		got, ok := wantCreated(outs, ops, c.rs)
		if !ok || got != c.want {
			t.Errorf("%s: wantCreated = %d, %v; 应该 %d, true", c.name, got, ok, c.want)
		}
	}
	if _, ok := wantCreated(outs[:1], ops, []command.ProgResult{res(true, true)}); ok {
		t.Error("没有 新建 的输出: ok 应该是 false")
	}
}
