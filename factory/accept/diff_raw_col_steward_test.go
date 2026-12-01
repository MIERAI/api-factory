package accept

import "testing"

func TestStewardRawCol(t *testing.T) {
	cases := []struct {
		rawOf map[string]string
		c     string
		want  string
	}{
		{nil, "a", "a"},
		{map[string]string{"b": "y"}, "a", "a"},
		{map[string]string{"a": "x"}, "a", "x"},
		{map[string]string{"a": "", "b": "y"}, "a", ""},
	}
	for _, c := range cases {
		if got := rawCol(c.rawOf, c.c); got != c.want {
			t.Errorf("rawCol(%v, %q) = %q, want %q", c.rawOf, c.c, got, c.want)
		}
	}
}
