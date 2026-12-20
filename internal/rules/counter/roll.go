package counter

import "github.com/MIERAI/api-factory/runtime/aggregate"

type RollInput struct {
	CounterID string `json:"counter_id"`
	Sides     int    `json:"sides"`
}

type RollResult struct {
	Rolled int64 `json:"rolled"`
	Value  int64 `json:"value"`
}

// Roll: 掷一次骰子(点数由这次请求的种子决定),加到计数器上,记下点数和时刻。
func Roll(s Counter, in RollInput, env aggregate.Env) (Counter, RollResult, []aggregate.Event, error) {
	n := int64(env.Rand().Range(1, in.Sides))
	v := s.Value + n
	if err := check(v); err != nil {
		return s, RollResult{}, nil, err
	}
	s.Value, s.LastRoll = v, &LastRoll{Points: n, At: env.Now}
	s.Adds++
	return s, RollResult{Rolled: n, Value: v}, nil, nil
}
