package command

import (
	"encoding/hex"
	"math/rand"
	"strings"
	"testing"

	"apifactory/factory/ir"
)

// 参考模型的 SUN: AN12196 rev 2.0 表 5(输入不是空的,计数器 8)和 URL 里高字节在前。
func TestSUNModelByteOrder(t *testing.T) {
	uid, _ := hex.DecodeString("04958CAA5C5E80")
	got := strings.ToUpper(hex.EncodeToString(sunMAC(make([]byte, 16), uid, []byte{8, 0, 0}, []byte("CEE9A53E3E463EF1F459635736738962&cmac="))))
	if got != "ECC1E7F6C6C73BF6" {
		t.Errorf("SDMMAC = %s", got)
	}
	m := ir.VerifyMethod{Name: "标签", Kind: "sun", Key: "K", Path: "/t/"}
	v := &ir.Verify{Fields: []ir.VerifyField{{Name: "id", Type: "text", Min: 1, Max: 8}}, Methods: []ir.VerifyMethod{m}}
	code := IssueTag(m, false, "04C767F2066180", 0x0102, "A1")
	if !strings.Contains(code, "&ctr=000102&") {
		t.Errorf("code = %s", code)
	}
	if r, ok := VerifyCode(v, code); !ok || r.Counter != 0x0102 || r.Head != "A1" {
		t.Errorf("VerifyCode = %+v %v", r, ok)
	}
}

// windowNext: 和直接记住全部用过的计数一样。
func TestWindowNext(t *testing.T) {
	rnd := rand.New(rand.NewSource(3))
	for _, size := range []int{2, 7, 32} {
		used, top, seen := map[int64]bool{50: true}, int64(50), int64(1)
		for i := 0; i < 2000; i++ {
			n := max(0, top-int64(size)-3+int64(rnd.Intn(2*size+6)))
			want := !used[n] && n > top-int64(size)
			a, b, ok := windowNext(top, seen, n, size)
			if ok != want {
				t.Fatalf("size %d top %d n %d: %v, want %v", size, top, n, ok, want)
			}
			if ok {
				used[n], top, seen = true, a, b
			}
		}
	}
}
