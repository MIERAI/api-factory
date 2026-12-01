package accept

import "testing"

func TestStewardAbs(t *testing.T) {
	cases := []struct {
		x    int
		want int
	}{
		{0, 0},
		{1, 1},
		{-1, 1},
		{100, 100},
		{-100, 100},
	}
	for _, c := range cases {
		t.Run("", func(t *testing.T) {
			if got := abs(c.x); got != c.want {
				t.Errorf("abs(%d) = %d, want %d", c.x, got, c.want)
			}
		})
	}
}
