package metrics

import (
	"strings"
	"testing"
	"time"
)

func TestObserveAndWrite(t *testing.T) {
	reset()
	Observe("/x.v1.S/A", "ok", 3*time.Millisecond)
	Observe("/x.v1.S/A", "ok", 40*time.Millisecond)
	Observe("/x.v1.S/A", "internal", 2*time.Second)
	Observe("/x.v1.S/A", "ok", 9*time.Second) // > 最大的 bucket: 只在 +Inf
	var b strings.Builder
	Write(&b)
	out := b.String()
	for _, want := range []string{
		`rpc_requests_total{procedure="/x.v1.S/A",code="ok"} 3`,
		`rpc_requests_total{procedure="/x.v1.S/A",code="internal"} 1`,
		`rpc_request_duration_seconds_bucket{procedure="/x.v1.S/A",le="0.005"} 1`,
		`rpc_request_duration_seconds_bucket{procedure="/x.v1.S/A",le="0.05"} 2`,
		`rpc_request_duration_seconds_bucket{procedure="/x.v1.S/A",le="2.5"} 3`,
		`rpc_request_duration_seconds_bucket{procedure="/x.v1.S/A",le="5"} 3`,
		`rpc_request_duration_seconds_bucket{procedure="/x.v1.S/A",le="+Inf"} 4`,
		`rpc_request_duration_seconds_count{procedure="/x.v1.S/A"} 4`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, out)
		}
	}
}

// 被拒绝的请求: 按 接口 × 错误码 × 原因码 计数;原因码的种类有上限(来自认证器,不能让标签无限增加)。
func TestRejected(t *testing.T) {
	ResetRejected()
	t.Cleanup(ResetRejected)
	var empty strings.Builder
	WriteRejected(&empty)
	if !strings.Contains(empty.String(), "# TYPE rpc_rejected_total counter") {
		t.Errorf("no TYPE line before the first rejection:\n%s", empty.String())
	}
	Rejected("/x.v1.S/A", "unauthenticated", "CREDENTIALS_REVOKED")
	Rejected("/x.v1.S/A", "unauthenticated", "CREDENTIALS_REVOKED")
	Rejected("/x.v1.S/A", "resource_exhausted", "REQUEST_TOO_LARGE")
	for i := 0; i < MaxRejectReasons+10; i++ {
		Rejected("/x.v1.S/B", "unauthenticated", "CUSTOM_"+strings.Repeat("X", i+1))
	}
	var b strings.Builder
	WriteRejected(&b)
	out := b.String()
	for _, want := range []string{
		`rpc_rejected_total{procedure="/x.v1.S/A",code="unauthenticated",reason="CREDENTIALS_REVOKED"} 2`,
		`rpc_rejected_total{procedure="/x.v1.S/A",code="resource_exhausted",reason="REQUEST_TOO_LARGE"} 1`,
		`rpc_rejected_total{procedure="/x.v1.S/B",code="unauthenticated",reason="OTHER"} 12`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s\n%s", want, out)
		}
	}
	if n := strings.Count(out, `reason="CUSTOM_`); n != MaxRejectReasons-2 {
		t.Errorf("%d distinct custom reasons, want %d", n, MaxRejectReasons-2)
	}
}
