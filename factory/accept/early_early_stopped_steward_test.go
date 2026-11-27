package accept

import (
	"os"
	"testing"
)

func TestStewardEarlyStopped(t *testing.T) {
	env := "FACTORY_ACCEPT_STOP_AFTER"
	old, has := os.LookupEnv(env)
	defer func() {
		if has {
			os.Setenv(env, old)
		} else {
			os.Unsetenv(env)
		}
	}()

	cases := []struct {
		name      string
		val       string
		wantLimit int
	}{
		{"unset", "", 0},
		{"zero", "0", 0},
		{"positive", "10", 10},
		{"negative", "-5", -5},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.val == "" {
				os.Unsetenv(env)
			} else {
				os.Setenv(env, c.val)
			}
			earlyBegin()
			stopped, limit := EarlyStopped()
			if stopped != false {
				t.Errorf("EarlyStopped() stopped = %v, want false", stopped)
			}
			if limit != c.wantLimit {
				t.Errorf("EarlyStopped() limit = %d, want %d", limit, c.wantLimit)
			}
		})
	}
}
