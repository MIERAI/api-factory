package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/api-factory/runtime/aggexec"
)

type fixed struct{ n int }

func (f fixed) Apply(aggexec.ApplyRequest) aggexec.ApplyResult {
	b, _ := json.Marshal(map[string]int{"n": f.n})
	return aggexec.ApplyResult{State: b, Schema: 1, Result: b}
}

// FACTORY_AGG_DIGEST: 每个例子一行,结果不同 → 摘要不同(跨平台比较靠它)。
func TestRunAggExampleDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "digest.txt")
	t.Setenv(DigestEnv, path)
	ex := AggExample{Name: "x", Now: "2026-12-20T10:00:00Z"}
	for _, f := range []fixed{{1}, {1}, {2}} {
		t.Run("ex", func(t *testing.T) { RunAggExample(t, f, map[string]any{}, ex) })
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %q", b)
	}
	hash := func(l string) string { return l[strings.IndexByte(l, '\t')+1:] }
	if !strings.HasPrefix(lines[0], "TestRunAggExampleDigest/ex\t") || len(hash(lines[0])) != 64 {
		t.Fatalf("line: %q", lines[0])
	}
	if hash(lines[0]) != hash(lines[1]) || hash(lines[0]) == hash(lines[2]) {
		t.Fatalf("same result = same digest, different = different: %q", lines)
	}
}
