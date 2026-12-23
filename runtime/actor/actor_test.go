package actor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAllow(t *testing.T) {
	anon := Principal{Level: Public}
	user := Principal{ID: "u1", Level: SignedIn}
	ops := Principal{ID: "ops", Level: Operator}
	for _, c := range []struct {
		need Level
		p    Principal
		want error
	}{
		{Public, anon, nil}, {Public, user, nil}, {Public, ops, nil},
		{SignedIn, anon, ErrUnauthenticated}, {SignedIn, user, nil}, {SignedIn, ops, ErrPermissionDenied},
		{SignedIn, Principal{Level: SignedIn}, ErrUnauthenticated}, // 认证器的 bug: 登录者没有 ID
		{Operator, anon, ErrUnauthenticated}, {Operator, user, ErrPermissionDenied}, {Operator, ops, nil},
		{Unset, ops, ErrPermissionDenied}, {Unset, anon, ErrPermissionDenied}, // 没有登记级别 = 拒绝
	} {
		if got := Allow(c.need, c.p); !errors.Is(got, c.want) && got != c.want {
			t.Errorf("Allow(%v, %+v) = %v, want %v", c.need, c.p, got, c.want)
		}
	}
}

func TestFrom(t *testing.T) {
	ctx := context.Background()
	if From(ctx) != "" || PrincipalFrom(ctx).Level != Public {
		t.Fatal("no principal must be anonymous")
	}
	if got := From(With(ctx, "u1")); got != "u1" {
		t.Fatalf("got %q", got)
	}
	if got := From(WithPrincipal(ctx, Principal{ID: "ops", Level: Operator})); got != "" {
		t.Fatalf("an operator is not a signed-in user, got %q", got)
	}
}

func TestGatewayHeader(t *testing.T) {
	a := GatewayHeader("X-User-Id")
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	if p, err := a.Authenticate(context.Background(), r); err != nil || p.Level != Public {
		t.Fatalf("no header: %+v %v", p, err)
	}
	r.Header.Set("X-User-Id", "u1")
	if p, err := a.Authenticate(context.Background(), r); err != nil || p != (Principal{ID: "u1", Level: SignedIn}) {
		t.Fatalf("got %+v %v", p, err)
	}
	r.Header.Set("X-User-Id", strings.Repeat("x", MaxLen+1))
	if _, err := a.Authenticate(context.Background(), r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("an over-long actor was accepted: %v", err)
	}
}

func TestTestPrincipal(t *testing.T) {
	r, _ := http.NewRequest(http.MethodPost, "/", nil)
	if _, ok := TestPrincipal(r); ok {
		t.Fatal("no test header")
	}
	r.Header.Set(TestHeader, "u1")
	if p, ok := TestPrincipal(r); !ok || p != (Principal{ID: "u1", Level: SignedIn}) {
		t.Fatalf("got %+v", p)
	}
	r.Header.Set(TestOperatorHeader, "ops")
	if p, ok := TestPrincipal(r); !ok || p.Level != Operator {
		t.Fatalf("operator header wins, got %+v", p)
	}
}

func TestParseLevel(t *testing.T) {
	for _, l := range []Level{Public, SignedIn, Operator} {
		if got, ok := ParseLevel(l.String()); !ok || got != l {
			t.Errorf("%v", l)
		}
	}
	if _, ok := ParseLevel("unset"); ok {
		t.Error("unset is not a level")
	}
}

// 带原因码的拒绝: 仍然是 ErrUnauthenticated(401),原因码取得出来;写法不对的原因码 = 没有原因码。
func TestRejectCarriesTheReason(t *testing.T) {
	for _, reason := range []string{ReasonCredentialsMissing, ReasonCredentialsMalformed, ReasonCredentialsInvalid,
		ReasonCredentialsRevoked, ReasonCredentialsExpired, ReasonAccountDeleted, "DEVICE_UNLINKED"} {
		err := Reject(reason)
		if !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: not ErrUnauthenticated", reason)
		}
		if got := RejectReason(fmt.Errorf("lookup: %w", err)); got != reason {
			t.Errorf("%s: RejectReason = %q", reason, got)
		}
	}
	for _, bad := range []string{"", "revoked", "HAS SPACE", "1ST", "A\nB", strings.Repeat("A", 64)} {
		err := Reject(bad)
		if !errors.Is(err, ErrUnauthenticated) || RejectReason(err) != "" {
			t.Errorf("%q: want a plain ErrUnauthenticated, got %v (reason %q)", bad, err, RejectReason(err))
		}
	}
	if RejectReason(ErrUnauthenticated) != "" || RejectReason(errors.New("db down")) != "" {
		t.Error("errors without a reason must give \"\"")
	}
}
