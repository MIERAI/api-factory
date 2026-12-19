package counter

import "github.com/MIERAI/api-factory/runtime/aggregate"

type AddInput struct {
	CounterID string `json:"counter_id,omitempty"` // AddToMyCounter 没有(键 = 登录者)
	By        int64  `json:"by"`
	Note      string `json:"note,omitempty"`
}

type AddResult struct {
	Value int64 `json:"value"`
	Added int64 `json:"added"`
}

// Add: 加一个数(可以是负数),可以带备注。
func Add(s Counter, in AddInput, _ aggregate.Env) (Counter, AddResult, []aggregate.Event, error) {
	v := s.Value + in.By
	if err := check(v); err != nil {
		return s, AddResult{}, nil, err
	}
	s.Value = v
	s.Adds++
	if in.Note != "" {
		s.Notes = append(s.Notes, in.Note)
	}
	return s, AddResult{Value: v, Added: in.By}, nil, nil
}
