package accept

import (
	"reflect"
	"testing"

	"apifactory/factory/ir"
)

// 键不是登录者的 登录者 API: 差分的登录者 = 默认的测试用户 + 例子的登录者(参考模型和服务器拿到同一个);
// 键 = 登录者 / 公开 / 运营: 不挑(照旧)。
func TestDiffActors(t *testing.T) {
	exs := []ir.AggExample{{Actor: "PB"}, {Actor: "PA"}, {Actor: "PB"}, {}}
	for _, c := range []struct {
		key, access string
		want        []string
	}{
		{"match_id", "signed_in", []string{"PA", "PB", DefaultActor}},
		{"$actor", "signed_in", nil},
		{"match_id", "public", nil},
		{"match_id", "operator", nil},
	} {
		e := &aggEnv{api: &ir.API{Access: c.access}, x: &ir.Aggregate{Key: c.key, Examples: exs}}
		if got := e.diffActors(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("key %s access %s: got %v, want %v", c.key, c.access, got, c.want)
		}
	}
}
