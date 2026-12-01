package accept

import (
	"testing"
)

func TestStewardString(t *testing.T) {
	cases := []struct {
		name string
		a    progAim
		want string
	}{
		{"negative op", progAim{op: -1, out: "x"}, "x"},
		{"zero op", progAim{op: 0, out: "abc"}, "1:abc"},
		{"positive op", progAim{op: 5, out: "xyz"}, "6:xyz"},
		{"empty out", progAim{op: 0, out: ""}, "1:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.a.String(); got != c.want {
				t.Errorf("String() = %q, want %q", got, c.want)
			}
		})
	}
}
