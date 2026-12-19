package aggregate

import (
	"errors"
	"fmt"
	"testing"
)

// PCG 参考实现 pcg32-demo 的输出: pcg32_srandom(42, 54) 之后的前 6 个数。
func TestPCG32ReferenceVector(t *testing.T) {
	r := NewRandStream(42, 54)
	want := []uint32{0xa15c02b7, 0x7b47f409, 0xba1d3330, 0x83d2f293, 0xbfa4784b, 0xcbed606e}
	for i, w := range want {
		if got := r.Uint32(); got != w {
			t.Fatalf("第 %d 个: got %#x want %#x", i, got, w)
		}
	}
}

// 固定 NewRand 的数列:改了 defaultStream 或算法,存下来的种子的结果都会变(重放会失败)。
func TestNewRandIsFrozen(t *testing.T) {
	r := NewRand(1)
	got := fmt.Sprintf("%#x %#x %#x", r.Uint32(), r.Uint32(), r.Uint32())
	const want = "0xf063dc4b 0xb1241f91 0xf842f2c2"
	if got != want {
		t.Fatalf("NewRand(1) 的数列变了: %s", got)
	}
	t.Log(got)
}

func TestIntNUniformAndInRange(t *testing.T) {
	r := NewRand(7)
	const n, draws = 6, 60000
	var count [n]int
	for i := 0; i < draws; i++ {
		v := r.IntN(n)
		if v < 0 || v >= n {
			t.Fatalf("越界 %d", v)
		}
		count[v]++
	}
	for i, c := range count {
		if c < 9500 || c > 10500 {
			t.Fatalf("第 %d 个出现 %d 次,不均匀: %v", i, c, count)
		}
	}
}

func TestWeighted(t *testing.T) {
	r := NewRand(9)
	w := []int{75, 20, 5, 0}
	var count [4]int
	for i := 0; i < 100000; i++ {
		count[r.Weighted(w)]++
	}
	if count[3] != 0 || count[0] < 74000 || count[0] > 76000 || count[2] < 4500 || count[2] > 5500 {
		t.Fatalf("分布不对: %v", count)
	}
}

func TestChanceConsumesOneNumber(t *testing.T) {
	a, b := NewRand(3), NewRand(3)
	a.Chance(0, 100)
	b.Chance(100, 100)
	if a.Uint32() != b.Uint32() {
		t.Fatal("概率 0 和 100% 消耗的随机数个数不同")
	}
}

func TestDeterministic(t *testing.T) {
	a, b := NewRand(123456789), NewRand(123456789)
	for i := 0; i < 1000; i++ {
		if a.IntN(1000003) != b.IntN(1000003) {
			t.Fatal("同一个种子结果不同")
		}
	}
}

func TestRejection(t *testing.T) {
	err := fmt.Errorf("包装: %w", Reject("INSUFFICIENT_COINS", "还差 30"))
	r, ok := AsRejection(err)
	if !ok || r.Code != "INSUFFICIENT_COINS" {
		t.Fatalf("没认出业务拒绝: %v", err)
	}
	if _, ok := AsRejection(errors.New("x")); ok {
		t.Fatal("普通错误被当成业务拒绝")
	}
}
