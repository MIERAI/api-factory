package design

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 访问(docs/design/runtime-auth.md): 没写 = 编译错误(默认拒绝);只认 公开 / 登录者 / 运营;
// 消息处理 / 状态机 没有调用方,不能写。
func TestAccessParse(t *testing.T) {
	load := func(head, rest string) (*API, error) {
		p := filepath.Join(t.TempDir(), "ListX.yaml")
		if err := os.WriteFile(p, []byte("API: ListX\n说明: x\n负责人: x\n风险: 低\n"+head+rest), 0o644); err != nil {
			t.Fatal(err)
		}
		return loadAPI(p)
	}
	const query = "种类: 多条\n数据来源: t\n排序: [id 小到大]\n上限: 10\n输出:\n  id: 编号\n"
	for word, want := range map[string]string{"公开": "public", "登录者": "signed_in", "运营": "operator"} {
		a, err := load("访问: "+word+"\n", query)
		if err != nil {
			t.Fatalf("%s: %v", word, err)
		}
		if a.Access != want {
			t.Errorf("访问: %s → %q, want %q", word, a.Access, want)
		}
	}
	for _, c := range []struct{ head, rest, want string }{
		{"", query, "缺少 访问"},
		{"访问: 管理员\n", query, "访问"},
		{"访问: 公开\n", "种类: 消息处理\n", "访问"},
	} {
		if _, err := load(c.head, c.rest); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: want error containing %q, got %v", c.head+c.rest, c.want, err)
		}
	}
}
