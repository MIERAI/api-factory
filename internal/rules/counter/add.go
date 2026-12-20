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

// Added: counter.added 的 data(64 位整数在 protojson 里是字符串)。
type Added struct {
	CounterID string `json:"counter_id"`
	By        int64  `json:"by"`
	Value     int64  `json:"value,string"`
}

// Add: 加一个数(可以是负数),可以带备注,发出 counter.added。
//
// 事件先算出来,拒绝时也一起返回: 业务拒绝时什么都不发出是外壳的保证(§3.2 第 8 步),规则不用自己挑。
// 验收的状态差分 / 故障注入靠这一点检查外壳确实丢掉了拒绝时的事件。
func Add(s Counter, in AddInput, env aggregate.Env) (Counter, AddResult, []aggregate.Event, error) {
	v := s.Value + in.By
	id := in.CounterID
	if id == "" {
		id = env.Actor
	}
	ev := []aggregate.Event{{Type: "counter.added", Payload: Added{CounterID: id, By: in.By, Value: v}}}
	if err := check(v); err != nil {
		return s, AddResult{}, ev, err
	}
	s.Value = v
	s.Adds++
	if in.Note != "" {
		s.Notes = append(s.Notes, in.Note)
	}
	return s, AddResult{Value: v, Added: in.By}, ev, nil
}
