package actor

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect"
)

type req struct {
	connect.AnyRequest
	h http.Header
}

func (r req) Header() http.Header { return r.h }

func run(t *testing.T, header string, h http.Header) string {
	t.Setenv(HeaderEnv, header)
	var got string
	_, _ = NewInterceptor()(func(ctx context.Context, _ connect.AnyRequest) (connect.AnyResponse, error) {
		got = From(ctx)
		return nil, nil
	})(context.Background(), req{h: h})
	return got
}

// FACTORY_ACTOR_HEADER 没有设置时,任何请求头都不是登录者(调用方不能冒充)。
func TestActor(t *testing.T) {
	h := http.Header{}
	h.Set("X-User-Id", "u1")
	if got := run(t, "", h); got != "" {
		t.Fatalf("no header configured, got actor %q", got)
	}
	if got := run(t, "X-User-Id", h); got != "u1" {
		t.Fatalf("got %q", got)
	}
	h.Set("X-User-Id", string(make([]byte, MaxLen+1)))
	if got := run(t, "X-User-Id", h); got != "" {
		t.Fatal("an over-long actor was accepted")
	}
}
