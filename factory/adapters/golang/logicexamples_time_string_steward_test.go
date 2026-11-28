package golang

import (
	"testing"
	"time"
)

func TestStewardTimeString(t *testing.T) {
	fixed := time.Date(2024, 1, 15, 10, 30, 45, 123456789, time.UTC)
	tests := []struct {
		name string
		v    any
		want string
	}{
		{
			name: "time.Time UTC",
			v:    fixed,
			want: "2024-01-15T10:30:45.123456789Z",
		},
		{
			name: "time.Time non-UTC converted to UTC",
			v:    fixed.In(time.FixedZone("TEST", 3600)),
			want: "2024-01-15T10:30:45.123456789Z",
		},
		{
			name: "string",
			v:    "hello",
			want: "hello",
		},
		{
			name: "int",
			v:    42,
			want: "42",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := timeString(tt.v)
			if got != tt.want {
				t.Errorf("timeString(%v) = %q; want %q", tt.v, got, tt.want)
			}
		})
	}
}
