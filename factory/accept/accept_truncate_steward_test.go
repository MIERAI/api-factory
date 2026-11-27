package accept

import (
	"testing"
)

func TestStewardTruncate(t *testing.T) {
	cases := []struct {
		b    []byte
		n    int
		want string
	}{
		{[]byte{}, 0, ""},
		{[]byte("a"), 1, "a"},
		{[]byte("ab"), 2, "ab"},
		{[]byte("abc"), 3, "abc"},
		{[]byte("abcd"), 4, "abcd"},
		{[]byte("abcde"), 3, "abc…"},
		{[]byte("abcdef"), 5, "abcde…"},
	}
	for _, c := range cases {
		got := truncate(c.b, c.n)
		if got != c.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", c.b, c.n, got, c.want)
		}
	}
}
