package golang

import (
	"strings"
	"testing"
)

// TestAggregateGate: 聚合的纯函数闸门(类型检查)抓得到禁止的导入、浮点、时钟、go 语句、没声明的原因码;
// 计数器的规则包(样例)通过。
func TestAggregateGate(t *testing.T) {
	modulePath = "apifactory"
	const base = "apifactory/factory/adapters/golang/testdata/"
	cases := []struct {
		pkg  string
		want []string
	}{
		{base + "aggbad", []string{"不能导入 crypto/sha256"}},
		{base + "aggfloat", []string{"float.go:10:", "浮点(Ratio float64)", "time.Since", "go 语句", "原因码 NOPE"}},
		{"apifactory/internal/rules/counter", nil},
	}
	for _, c := range cases {
		probs, err := aggCheck([]string{c.pkg}, map[string]map[string]bool{c.pkg: {"DECLARED": true, "LIMIT_REACHED": true, "BELOW_ZERO": true, "SOURCE_NOT_FOUND": true, "SAME_COUNTER": true}})
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Join(probs, "\n")
		if c.want == nil && all != "" {
			t.Errorf("%s: want no problems, got\n%s", c.pkg, all)
		}
		for _, w := range c.want {
			if !strings.Contains(all, w) {
				t.Errorf("%s: want %q in\n%s", c.pkg, w, all)
			}
		}
		if strings.Contains(all, "DECLARED") {
			t.Errorf("%s: a declared reason was reported:\n%s", c.pkg, all)
		}
	}
}
