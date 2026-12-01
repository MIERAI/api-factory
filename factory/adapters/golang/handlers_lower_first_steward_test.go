package golang

import (
	"testing"
)

func TestStewardLowerFirst(t *testing.T) {
	tests := []struct {
		in  string
		out string
	}{
		{"", ""},
		{"a", "a"},
		{"A", "a"},
		{"Abc", "abc"},
		{"ABC", "aBC"},
		{"helloWorld", "helloWorld"},
		{"HelloWorld", "helloWorld"},
		{"123", "123"},
		{"!@#", "!@#"},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := lowerFirst(tt.in)
			if got != tt.out {
				t.Errorf("lowerFirst(%q) = %q; want %q", tt.in, got, tt.out)
			}
		})
	}
}
