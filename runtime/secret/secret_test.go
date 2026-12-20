package secret

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/api-factory/runtime/aggexec"
)

func TestCodeFromSeed(t *testing.T) {
	a := CodeFromSeed(7, "code", 40, 0)
	if len(a) != 40 || a != CodeFromSeed(7, "code", 40, 0) {
		t.Fatalf("not deterministic: %q", a)
	}
	for _, r := range a {
		if !strings.ContainsRune(Alphabet, r) {
			t.Fatalf("%q outside the alphabet", r)
		}
	}
	for _, other := range []string{CodeFromSeed(8, "code", 40, 0), CodeFromSeed(7, "code2", 40, 0), CodeFromSeed(7, "code", 40, 1)} {
		if other == a {
			t.Fatalf("seed / name / attempt must change the code")
		}
	}
	if CodeFromSeed(7, "code", 12, 0) != a[:12] {
		t.Fatalf("a shorter code is the prefix")
	}
}

func TestCodeSeededAndRandom(t *testing.T) {
	ctx := aggexec.WithSeed(context.Background(), 42)
	c, err := Code(ctx, "x", 16, 2)
	if err != nil || c != CodeFromSeed(42, "x", 16, 2) {
		t.Fatalf("seeded code %q %v", c, err)
	}
	r1, _ := Code(context.Background(), "x", 26, 0)
	r2, _ := Code(context.Background(), "x", 26, 0)
	if len(r1) != 26 || r1 == r2 {
		t.Fatalf("random codes %q %q", r1, r2)
	}
}

func TestDigestAndSign(t *testing.T) {
	if Digest("abc") != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal("sha-256")
	}
	key := []byte(strings.Repeat("k", 32))
	if SignWith(key, "a", "b") != SignWith(key, "a|b") || SignWith(key, "a", "b") == SignWith(key, "ab") {
		t.Fatal("parts are joined with |")
	}
}

func TestLoad(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	k2 := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("b", 40)))
	env := map[string]string{"K": k1 + ", " + k2, "SHORT": base64.StdEncoding.EncodeToString([]byte("short")), "BAD": "!!secret-value!!"}
	get := func(n string) string { return env[n] }
	ring, err := Load("K", get)
	if err != nil || len(ring) != 2 || string(ring[0]) != strings.Repeat("a", 32) {
		t.Fatalf("ring %v %v", len(ring), err)
	}
	if _, err := Load("NONE", get); !errors.Is(err, ErrNotSet) {
		t.Fatalf("missing: %v", err)
	}
	for _, n := range []string{"SHORT", "BAD"} {
		_, err := Load(n, get)
		if err == nil || strings.Contains(err.Error(), env[n]) {
			t.Fatalf("%s: the error must not carry the value: %v", n, err)
		}
	}
}

func TestRingTestKeyAndRequired(t *testing.T) {
	reset()
	t.Setenv(aggexec.TestSeedEnv, "1")
	t.Setenv("G2_KEY", "") // 测试环境不读环境变量
	ring, err := Ring("G2_KEY")
	if err != nil || string(ring[0]) != string(TestKey("G2_KEY")) {
		t.Fatalf("test key %v", err)
	}
	reset()
	t.Setenv(aggexec.TestSeedEnv, "")
	Require("G2_MISSING_KEY")
	if err := CheckRequired(); err == nil || !strings.Contains(err.Error(), "G2_MISSING_KEY") {
		t.Fatalf("required: %v", err)
	}
	reset()
}
