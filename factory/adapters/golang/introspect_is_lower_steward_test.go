package golang

import "testing"

func TestStewardIsLower(t *testing.T) {
	tests := []struct {
		c    byte
		want bool
	}{
		{'a', true},
		{'z', true},
		{'m', true},
		{'A', false},
		{'Z', false},
		{'0', false},
		{'9', false},
		{'_', false},
		{' ', false},
		{'~', false},
		{'`', false},
		{0, false},
		{255, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.c), func(t *testing.T) {
			got := isLower(tt.c)
			if got != tt.want {
				t.Errorf("isLower(%q) = %v, want %v", tt.c, got, tt.want)
			}
		})
	}
}
