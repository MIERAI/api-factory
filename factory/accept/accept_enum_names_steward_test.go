package accept

import (
	"testing"

	"apifactory/factory/ir"
)

func TestStewardEnumNames(t *testing.T) {
	cases := []struct {
		values []string
		want   []string
	}{
		{nil, nil},
		{[]string{}, nil},
		{[]string{"A"}, []string{"A"}},
		{[]string{"A", "B", "C"}, []string{"A", "B", "C"}},
	}
	for _, c := range cases {
		e := &ir.Enum{Values: make([]ir.EnumValue, len(c.values))}
		for i, v := range c.values {
			e.Values[i].Name = v
		}
		got := enumNames(e)
		if len(got) != len(c.want) {
			t.Fatalf("enumNames(%v) got %d elements, want %d", c.values, len(got), len(c.want))
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("enumNames(%v)[%d] = %q, want %q", c.values, i, got[i], c.want[i])
			}
		}
	}
}
