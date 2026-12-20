package testkit

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// fatalRec: 记下 Fatalf 的 testing.TB(检查本身会不会报)。
type fatalRec struct {
	testing.TB
	msg string
}

func (f *fatalRec) Helper() {}
func (f *fatalRec) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func runRec[T any](t *testing.T, f func() T) string {
	rec := &fatalRec{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Deterministic[T](rec, f)
	}()
	<-done
	return rec.msg
}

// 负对照: 结果取决于 map 的遍历顺序 → 20 次里会不一样 → 报。
func TestDeterministicCatchesMapOrder(t *testing.T) {
	m := map[string]int{}
	for i := 0; i < 16; i++ {
		m[fmt.Sprintf("k%02d", i)] = i
	}
	msg := runRec(t, func() []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		return out
	})
	if !strings.Contains(msg, "not deterministic") {
		t.Fatalf("map iteration order was not caught: %q", msg)
	}
}

func TestDeterministicPasses(t *testing.T) {
	n := 0
	if msg := runRec(t, func() []int { n++; return []int{1, 2, 3} }); msg != "" {
		t.Fatal(msg)
	}
	if n != DeterminismRuns {
		t.Fatalf("ran %d times, want %d", n, DeterminismRuns)
	}
}
