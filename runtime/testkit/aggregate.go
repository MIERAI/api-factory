package testkit

import (
	"encoding/json"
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
}

// RunAggExample: 直接调用纯函数(aggexec 的 Apply: 和验收的参考模型同一段代码)比较结果。
// 结果 / 视图 = 子集比较(写出来的键);之后 = 完整比较(JSON 的值相等)。NOT_FOUND 和 STATE_TOO_LARGE 是外壳的事,
// 这里只确认纯函数没有拒绝(经过服务器的验收检查外壳)。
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
	req := aggexec.ApplyRequest{Input: in, Now: now, Seed: ex.Seed, Actor: ex.Actor}
	if ex.Before != "" {
		req.State, req.Schema = json.RawMessage(ex.Before), 0
	}
	got := a.Apply(req)
	if got.Internal != "" {
		t.Fatalf("the rule failed: %s", got.Internal)
	}
	switch ex.Error {
	case "NOT_FOUND", "STATE_TOO_LARGE":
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
