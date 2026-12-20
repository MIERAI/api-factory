package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
)

// 令牌 → 登录者 / 运营(测试用的认证器)。
var testAuthn = actor.AuthenticatorFunc(func(_ context.Context, r *http.Request) (actor.Principal, error) {
	switch tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); tok {
	case "":
		return actor.Principal{Level: actor.Public}, nil
	case "user-a":
		return actor.Principal{ID: "A", Level: actor.SignedIn}, nil
	case "ops":
		return actor.Principal{ID: "ops-1", Level: actor.Operator}, nil
	case "down":
		return actor.Principal{}, errors.New("auth backend down")
	}
	return actor.Principal{}, actor.ErrUnauthenticated
})

func testGate(t *testing.T, test bool) http.Handler {
	t.Helper()
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := actor.PrincipalFrom(r.Context())
		_, _ = io.WriteString(w, p.Level.String()+":"+actor.From(r.Context()))
	})
	mux := http.NewServeMux()
	svcs := []Service{
		{Path: "/x.v1.S/", Handler: echo, Access: map[string]actor.Level{
			"/x.v1.S/Pub": actor.Public, "/x.v1.S/Mine": actor.SignedIn, "/x.v1.S/Admin": actor.Operator}},
		{Path: "/hand.v1.H/", Handler: echo, Level: actor.SignedIn},
		{Path: aggexec.TestPath, Handler: echo},
	}
	for _, s := range svcs {
		mux.Handle(s.Path, s.Handler)
	}
	mux.Handle("/livez", echo)
	g, err := newAccessGate(svcs, testAuthn, test, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return g.wrap(mux)
}

func TestAccessGate(t *testing.T) {
	h := testGate(t, false)
	for _, c := range []struct {
		method, path, token, ctype string
		headers                    map[string]string
		want                       int
		body                       string
	}{
		{"POST", "/x.v1.S/Pub", "", "application/json", nil, 200, "public:"},
		{"POST", "/x.v1.S/Mine", "", "application/json", nil, 401, ""},                              // 没有登录
		{"POST", "/x.v1.S/Mine", "user-a", "application/json", nil, 200, "signed_in:A"},             // 登录者
		{"GET", "/x.v1.S/Mine?encoding=json&message=%7B%7D", "user-a", "", nil, 200, "signed_in:A"}, // Connect GET
		{"POST", "/x.v1.S/Mine", "user-a", "application/grpc", nil, 200, "signed_in:A"},             // gRPC
		{"POST", "/x.v1.S/Mine", "ops", "application/json", nil, 403, ""},                           // 运营不是登录者
		{"POST", "/x.v1.S/Mine", "bad", "application/json", nil, 401, ""},                           // 凭证不对
		{"POST", "/x.v1.S/Pub", "bad", "application/json", nil, 401, ""},                            // 公开的接口: 凭证不对也是 401
		{"POST", "/x.v1.S/Mine", "down", "application/json", nil, 503, ""},                          // 认证服务出错
		{"POST", "/x.v1.S/Admin", "user-a", "application/json", nil, 403, ""},                       // 级别不够
		{"POST", "/x.v1.S/Admin", "ops", "application/json", nil, 200, "operator:"},
		{"POST", "/x.v1.S/Other", "ops", "application/json", nil, 403, ""},                // 没有登记级别的接口 = 拒绝
		{"POST", "/hand.v1.H/Any", "user-a", "application/json", nil, 200, "signed_in:A"}, // 手写的服务: 整个一个级别
		{"POST", aggexec.TestPath, "user-a", "application/json", nil, 403, ""},            // 测试入口 = 运营
		{"POST", aggexec.TestPath, "ops", "application/json", nil, 200, "operator:"},
		// 不是测试环境: 测试的请求头不算(冒充无效)
		{"POST", "/x.v1.S/Mine", "", "application/json", map[string]string{actor.TestHeader: "B"}, 401, ""},
		{"POST", "/x.v1.S/Mine", "user-a", "application/json", map[string]string{actor.TestHeader: "B"}, 200, "signed_in:A"},
		{"GET", "/livez", "", "", nil, 200, "public:"}, // 不属于服务的路径: 不检查
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		if c.ctype != "" {
			r.Header.Set("Content-Type", c.ctype)
		}
		if c.token != "" {
			r.Header.Set("Authorization", "Bearer "+c.token)
		}
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		got := w.Code
		if c.ctype == "application/grpc" && w.Header().Get("Grpc-Status") != "" { // gRPC 的错误: HTTP 200 + grpc-status
			got = 0
		}
		if got != c.want || (c.body != "" && w.Body.String() != c.body) {
			t.Errorf("%s %s token=%q %v: %d %q, want %d %q", c.method, c.path, c.token, c.headers, w.Code, w.Body.String(), c.want, c.body)
		}
	}
	// gRPC 的拒绝: grpc-status 16(UNAUTHENTICATED),不是 HTTP 的 401
	r := httptest.NewRequest("POST", "/x.v1.S/Mine", strings.NewReader(""))
	r.Header.Set("Content-Type", "application/grpc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Header().Get("Grpc-Status") != "16" {
		t.Errorf("gRPC: grpc-status %q, want 16 (headers %v)", w.Header().Get("Grpc-Status"), w.Header())
	}
}

// 测试环境: 请求头指定登录者 / 运营(认证器不调用)。
func TestAccessGateTestHeaders(t *testing.T) {
	h := testGate(t, true)
	for _, c := range []struct {
		path    string
		headers map[string]string
		want    int
		body    string
	}{
		{"/x.v1.S/Mine", map[string]string{actor.TestHeader: "B"}, 200, "signed_in:B"},
		{"/x.v1.S/Mine", map[string]string{actor.TestOperatorHeader: "t"}, 403, ""},
		{aggexec.TestPath, map[string]string{actor.TestOperatorHeader: "t"}, 200, "operator:"},
		{aggexec.TestPath, nil, 401, ""},
	} {
		r := httptest.NewRequest("POST", c.path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want || (c.body != "" && w.Body.String() != c.body) {
			t.Errorf("%s %v: %d %q, want %d %q", c.path, c.headers, w.Code, w.Body.String(), c.want, c.body)
		}
	}
}

// 默认拒绝: 没有级别的服务 → 启动失败。
func TestAccessGateDefaultDeny(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := newAccessGate([]Service{{Path: "/x.v1.S/"}}, nil, false, log); err == nil {
		t.Fatal("a service without an access level was mounted")
	}
	if _, err := newAccessGate([]Service{{Path: "/x.v1.S/", Access: map[string]actor.Level{"/x.v1.S/M": actor.Unset}}}, nil, false, log); err == nil {
		t.Fatal("an unset level was accepted")
	}
	if _, err := newAccessGate([]Service{{Path: "/x.v1.S/", Access: map[string]actor.Level{"/y.v1.T/M": actor.Public}}}, nil, false, log); err == nil {
		t.Fatal("a level for another service was accepted")
	}
}

func TestPickAuthenticator(t *testing.T) {
	t.Setenv(actor.HeaderEnv, "")
	if a, err := pickAuthenticator(options{}); a != nil || err != nil {
		t.Fatal("no authenticator expected")
	}
	t.Setenv(actor.HeaderEnv, "X-User")
	if a, err := pickAuthenticator(options{}); a == nil || err != nil {
		t.Fatal("gateway header expected")
	}
	if _, err := pickAuthenticator(options{authn: testAuthn}); err == nil {
		t.Fatal("both an authenticator and FACTORY_ACTOR_HEADER: must fail")
	}
}
