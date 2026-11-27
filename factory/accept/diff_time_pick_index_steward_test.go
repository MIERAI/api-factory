package accept

import (
	"math/rand"
	"testing"
)

func TestStewardPickIndex(t *testing.T) {
	rnd := rand.New(rand.NewSource(42))
	cases := []struct {
		i, n int
		want int
	}{
		{i: 0, n: 1, want: 0},
		{i: 5, n: 10, want: 5},
		{i: 9, n: 10, want: 9},
	}
	for _, c := range cases {
		got := pickIndex(rnd, c.i, c.n)
		if got != c.want {
			t.Errorf("pickIndex(%d, %d) = %d, want %d", c.i, c.n, got, c.want)
		}
	}

	rnd2 := rand.New(rand.NewSource(1))
	got := pickIndex(rnd2, 10, 5)
	if got < 0 || got >= 5 {
		t.Errorf("pickIndex(10, 5) = %d, want in [0, 5)", got)
	}
}
