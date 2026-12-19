package aggexec

import (
	"net/http"
	"strings"
	"testing"
)

// 生产环境(FACTORY_TEST_SEED 没有设置)请求头 X-Factory-Seed 无效: 调用方不能指定随机的结果。
func TestSeedHeaderIgnoredInProduction(t *testing.T) {
	h := http.Header{}
	h.Set(SeedHeader, "42")
	if _, ok, err := SeedFromHeader(h, false); ok || err != nil {
		t.Fatalf("production honoured the seed header: %v %v", ok, err)
	}
	if s, ok, err := SeedFromHeader(h, true); !ok || err != nil || s != 42 {
		t.Fatalf("test: %d %v %v", s, ok, err)
	}
	h.Set(SeedHeader, "-1")
	if _, _, err := SeedFromHeader(h, true); err == nil {
		t.Fatal("a malformed seed was ignored")
	}
}

func TestPlatformSQLQuotesNames(t *testing.T) {
	sql := PlatformSQL([]Table{{Name: "carts", KeyColumn: "customer_id", KeyType: "text"}})
	for _, want := range []string{`CREATE TABLE IF NOT EXISTS "carts"`, `"customer_id" text PRIMARY KEY`, "factory_agg_requests", "factory_agg_ops"} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q", want)
		}
	}
}
