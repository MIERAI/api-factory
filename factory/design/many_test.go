package design

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"apifactory/factory/adapter"
)

// 按条件改 / 删多行(G13,docs/design/g13-multi-row-writes.md)的安全边界: 编译时拒绝。
// 用样例 design/sessions 改一处,在临时的项目里编译。
func TestManyOpRules(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	base := read("design/sessions/SignOutEverywhere.yaml")
	reset := read("design/sessions/ResetUserSessions.yaml")
	close := read("design/sessions/CloseAccount.yaml")
	schema := read("db/schema/sessions.sql")
	cases := []struct {
		name, file, from, to string
		schemaFrom, schemaTo string
		want                 string // "" = 编译通过
	}{
		{name: "样例", file: "SignOutEverywhere.yaml"},
		{"没有属于谁", "SignOutEverywhere.yaml", `条件: "user_id = 登录者 并且 revoked_at 为空"`, `条件: "revoked_at 为空"`, "", "", "属于谁"},
		{"登录者的 API 用输入", "ResetUserSessions.yaml", "访问: 运营", "访问: 登录者", "", "", "登录者"},
		{"没有上限", "SignOutEverywhere.yaml", "      上限: 100\n", "", "", "", "上限"},
		{"上限太大", "SignOutEverywhere.yaml", "上限: 100", "上限: 5000", "", "", "上限"},
		{"公开的 API", "SignOutEverywhere.yaml", "访问: 登录者", "访问: 公开", "", "", "公开"},
		{"属于谁的列没有索引", "SignOutEverywhere.yaml", "", "", "CREATE INDEX IF NOT EXISTS web_sessions_user_idx ON web_sessions (user_id, created_at);", "", "索引"},
		{"部分索引不算", "SignOutEverywhere.yaml", "", "", "ON web_sessions (user_id, created_at);", "ON web_sessions (user_id, created_at) WHERE revoked_at IS NULL;", "索引"},
		{"索引的第二列不算", "SignOutEverywhere.yaml", "", "", "ON web_sessions (user_id, created_at);", "ON web_sessions (created_at, user_id);", "索引"},
		{"引用多行的列", "CloseAccount.yaml", "closed:  { 说明: 这次是不是真的注销了(已经注销 = 否), 来自: 注销.已更新 }", "closed:  { 说明: x, 来自: 作废.revoked_at }", "", "", "作废"},
		{"行数 用在单行的更新", "CloseAccount.yaml", "来自: 注销.已更新 }", "来自: 注销.行数 }", "", "", "行数"},
		{"发出的仅当 不是操作", "CloseAccount.yaml", "仅当: 注销.已更新", "仅当: 没有.已更新", "", "", "没有"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"factory.yaml":                           read("factory.yaml"),
				"factory/adapters/golang/manifest.yaml":  read("factory/adapters/golang/manifest.yaml"),
				"db/schema/sessions.sql":                 strings.Replace(schema, c.schemaFrom, c.schemaTo, 1),
				"design/sessions/领域.yaml":                read("design/sessions/领域.yaml"),
				"design/sessions/消息.yaml":                read("design/sessions/消息.yaml"),
				"design/sessions/SignOutEverywhere.yaml": base,
				"design/sessions/ResetUserSessions.yaml": reset,
				"design/sessions/CloseAccount.yaml":      close,
			}
			if c.from != "" || c.to != "" {
				src := files["design/sessions/"+c.file]
				if !strings.Contains(src, c.from) {
					t.Fatalf("%s: 没有 %q", c.file, c.from)
				}
				files["design/sessions/"+c.file] = strings.Replace(src, c.from, c.to, 1)
			}
			if c.schemaFrom != "" && !strings.Contains(schema, c.schemaFrom) {
				t.Fatalf("schema: 没有 %q", c.schemaFrom)
			}
			for p, s := range files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)
			m, err := adapter.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, err = CompileDir("design/sessions", m)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}
