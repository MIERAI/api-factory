package accept

import (
	"testing"

	"apifactory/factory/core"
)

func TestStewardKeyText(t *testing.T) {
	cases := []struct {
		keys []string
		row  core.Row
		want string
	}{
		{[]string{"a"}, core.Row{"a": "x"}, "\"x\"\x00"},
		{[]string{"a", "b"}, core.Row{"a": "1", "b": "2"}, "\"1\"\x00\"2\"\x00"},
		{[]string{"a", "b"}, core.Row{"a": nil, "b": nil}, "∅\x00∅\x00"},
		{[]string{"a"}, core.Row{}, "∅\x00"},
	}
	for _, c := range cases {
		t.Run("", func(t *testing.T) {
			got := keyText(c.row, c.keys)
			if got != c.want {
				t.Errorf("keyText(%v, %v) = %q, want %q", c.row, c.keys, got, c.want)
			}
		})
	}
}
