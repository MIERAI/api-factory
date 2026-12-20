package testkit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/api-factory/runtime/aggexec"
)

// AggExample: 聚合命令 / 聚合读取的一个例子(工厂从设计稿生成;值是 JSON 的文字,Before = "" 表示聚合不存在)。
type AggExample struct {
	Name, Request, Now, Actor string
	Seed                      uint64
	Before, Result, View      string
	Error                     string // 原因码 / STATE_TOO_LARGE / NOT_FOUND
	After                     string // 完整比较(状态)
	Unchanged                 bool
	Refs                      string // 参考的值({名字: 值};没写的参考 = 找不到)
	Emits                     string // 发出([{type, data}];data 子集比较;"" = 不检查,"[]" = 一条都没有)
	// BeforeSchema: 之前的状态的结构版本(0 = 当前;旧的 → 先经过迁移函数,R7-3)
	BeforeSchema int
}

// DeterminismRuns: 每个例子执行几次(§7.4 确定性: 新状态、结果、视图、事件、拒绝逐字节相同;抓 map 的遍历顺序、
// 遗漏的随机来源)。
const DeterminismRuns = 20

// RunAggExample: 直接调用纯函数(aggexec 的 Apply: 和验收的参考模型同一段代码)比较结果。
// 结果 / 视图 = 子集比较(写出来的键);之后 = 完整比较(JSON 的值相等)。NOT_FOUND 和 STATE_TOO_LARGE 是外壳的事:
// NOT_FOUND 不执行纯函数,STATE_TOO_LARGE 只确认纯函数没有拒绝(经过服务器的验收检查外壳)。
func RunAggExample(t *testing.T, a aggexec.Applier, input map[string]any, ex AggExample) {
	t.Helper()
	in, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	now, err := time.Parse(time.RFC3339Nano, ex.Now)
	if err != nil {
		t.Fatalf("now: %v", err)
	}
	if ex.Error == "NOT_FOUND" { // 聚合不存在: 纯函数不执行(外壳的事)
		return
	}
	req := aggexec.ApplyRequest{Input: in, Now: now, Seed: ex.Seed, Actor: ex.Actor}
	if ex.Before != "" {
		req.State, req.Schema = json.RawMessage(ex.Before), ex.BeforeSchema
	}
	if ex.Refs != "" {
		req.Refs = json.RawMessage(ex.Refs)
	}
	got := Deterministic(t, func() aggexec.ApplyResult { return a.Apply(req) })
	recordDigest(t, got)
	if got.Internal != "" {
		t.Fatalf("the rule failed: %s", got.Internal)
	}
	switch ex.Error {
	case "STATE_TOO_LARGE":
		if got.Reject != nil {
			t.Fatalf("want %s from the shell, the rule rejected: %s", ex.Error, got.Reject.Message)
		}
		return
	case "":
		if got.Reject != nil {
			t.Fatalf("rejected: %s", got.Reject.Message)
		}
	default:
		if got.Reject == nil || got.Reject.Reason != ex.Error {
			t.Fatalf("want rejection %s, got %+v (result %s)", ex.Error, got.Reject, got.Result)
		}
		return
	}
	if ex.Result != "" {
		matchJSON(t, "result", ex.Result, got.Result)
	}
	if ex.View != "" {
		matchJSON(t, "view", ex.View, got.View)
	}
	if ex.Emits != "" {
		matchEvents(t, ex.Emits, got.Events)
	}
	switch {
	case ex.After != "":
		var want, have any
		_ = json.Unmarshal([]byte(ex.After), &want)
		if err := json.Unmarshal(got.State, &have); err != nil {
			t.Fatalf("state: %v", err)
		}
		if msg := equalJSON("after", want, have); msg != "" {
			t.Fatalf("after: %s\n got  %s", msg, got.State)
		}
	case ex.Unchanged && ex.Before != "":
		var want, have any
		_ = json.Unmarshal([]byte(ex.Before), &want)
		_ = json.Unmarshal(got.State, &have)
		if msg := equalJSON("after", want, have); msg != "" {
			t.Fatalf("after (unchanged): %s", msg)
		}
	}
}

func matchJSON(t *testing.T, what, want string, got json.RawMessage) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: want: %v", what, err)
	}
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: got %s: %v", what, got, err)
	}
	if msg := match(what, w, g); msg != "" {
		t.Fatalf("%s: %s\n got %s", what, msg, got)
	}
}

// equalJSON: 完整比较(对象的键一样、列表一样长、数值按数值)。
func equalJSON(path string, want, got any) string {
	if msg := match(path, want, got); msg != "" {
		return msg
	}
	if msg := match(path, got, want); msg != "" {
		return "extra: " + msg
	}
	return ""
}

// matchEvents: 发出的消息: 条数和类型一样,data 子集比较(按顺序)。
func matchEvents(t *testing.T, want string, got json.RawMessage) {
	t.Helper()
	type ev struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}
	var w, g []ev
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("emits: want: %v", err)
	}
	if len(got) > 0 {
		if err := json.Unmarshal(got, &g); err != nil {
			t.Fatalf("emits: got %s: %v", got, err)
		}
	}
	if len(w) != len(g) {
		t.Fatalf("emits: %d messages, want %d (got %s)", len(g), len(w), got)
	}
	for i := range w {
		if w[i].Type != g[i].Type {
			t.Fatalf("emits[%d]: type %s, want %s", i, g[i].Type, w[i].Type)
		}
		if msg := match("emits", w[i].Data, g[i].Data); msg != "" {
			t.Fatalf("emits[%d] %s: %s (got %s)", i, w[i].Type, msg, got)
		}
	}
}

// DigestEnv: 设置了 = 每个例子把结果的摘要追加到这个文件(一行 = 测试名 + 制表符 + sha256(结果的 JSON))。
// 持续集成在 amd64 / arm64 上各跑一遍,排序后两份必须相同(r7-aggregates.md §7.4 跨平台;scripts/ci/agg-digest.sh)。
const DigestEnv = "FACTORY_AGG_DIGEST"

var digestMu sync.Mutex

func recordDigest(t testing.TB, got aggexec.ApplyResult) {
	path := os.Getenv(DigestEnv)
	if path == "" {
		return
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	sum := sha256.Sum256(b)
	digestMu.Lock()
	defer digestMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644) // O_APPEND: 别的包的测试进程同时追加,一行一次写
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s\t%s\n", t.Name(), hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("digest: %v", err)
	}
}

// Deterministic: f 执行 DeterminismRuns 次,每次的结果(JSON)逐字节相同;返回第一次的结果。
func Deterministic[T any](t testing.TB, f func() T) T {
	t.Helper()
	first := f()
	want, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("determinism: %v", err)
	}
	for i := 2; i <= DeterminismRuns; i++ {
		got, err := json.Marshal(f())
		if err != nil {
			t.Fatalf("determinism: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("not deterministic: run %d of %d differs from run 1 (map iteration order? a random source other than env.Rand()?)\n run 1: %s\n run %d: %s", i, DeterminismRuns, want, i, got)
		}
	}
	return first
}

// MigrateExample: 迁移函数的一个例子(聚合.yaml 的 迁移例子;旧 / 新 = JSON 的文字)。
type MigrateExample struct {
	Name     string
	From     int    // 旧的结构版本
	Old, New string // 旧的状态 → 迁移之后的状态(完整比较)
}

// RunMigrateExample: 直接调用迁移函数,结果 = 新(JSON 的值相等),重复执行逐字节相同。
func RunMigrateExample[S any](t *testing.T, migrate func(from int, old []byte) (S, error), ex MigrateExample) {
	t.Helper()
	type out struct {
		State json.RawMessage `json:"state,omitempty"`
		Err   string          `json:"err,omitempty"`
	}
	got := Deterministic(t, func() out {
		s, err := migrate(ex.From, []byte(ex.Old))
		if err != nil {
			return out{Err: err.Error()}
		}
		b, err := json.Marshal(s)
		if err != nil {
			return out{Err: err.Error()}
		}
		return out{State: b}
	})
	if got.Err != "" {
		t.Fatalf("migration from schema %d failed: %s", ex.From, got.Err)
	}
	var want, have any
	if err := json.Unmarshal([]byte(ex.New), &want); err != nil {
		t.Fatalf("new: %v", err)
	}
	_ = json.Unmarshal(got.State, &have)
	if msg := equalJSON("new", want, have); msg != "" {
		t.Fatalf("migrated state: %s\n got %s", msg, got.State)
	}
}
