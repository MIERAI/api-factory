package design

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 迁移例子(R7-3): 每个旧的结构版本至少一个;结构版本只能是旧的;旧 / 新 必填。
func TestMigrateExamples(t *testing.T) {
	cases := []struct {
		name, src string
		schema    int
		want      string // 错误里要有的文字;"" = 没有错误
		n         int
	}{
		{"ok", `迁移例子: [ { 说明: a, 结构版本: 1, 旧: { x: 1 }, 新: { y: 1 } } ]`, 2, "", 1},
		{"missing version", `迁移例子: [ { 说明: a, 结构版本: 1, 旧: {}, 新: {} } ]`, 3, "结构版本 2 → 3 要写 迁移例子", 1},
		{"none", `结构版本: 2`, 2, "结构版本 1 → 2 要写 迁移例子", 0},
		{"current version", `迁移例子: [ { 说明: a, 结构版本: 2, 旧: {}, 新: {} } ]`, 2, "结构版本 = 旧的版本(1 ~ 1)", 1},
		{"no new", `迁移例子: [ { 说明: a, 结构版本: 1, 旧: {} } ]`, 2, "缺少 新", 1},
		{"no name", `迁移例子: [ { 结构版本: 1, 旧: {}, 新: {} } ]`, 2, "缺少 说明", 1},
		{"unknown key", `迁移例子: [ { 说明: a, 结构版本: 1, 旧: {}, 新: {}, 之后: {} } ]`, 2, "之后", 1},
		{"not a list", `迁移例子: { 说明: a }`, 2, "写成列表", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(c.src), &doc); err != nil {
				t.Fatal(err)
			}
			e := &errs{file: "聚合.yaml"}
			got := migrateExamples(e, doc.Content[0], "counters", c.schema)
			msg := strings.Join(e.list, "\n")
			switch {
			case c.want == "" && msg != "":
				t.Fatalf("unexpected errors: %s", msg)
			case c.want != "" && !strings.Contains(msg, c.want):
				t.Fatalf("want %q in errors, got %q", c.want, msg)
			case len(got) != c.n:
				t.Fatalf("want %d examples, got %d", c.n, len(got))
			}
		})
	}
}
