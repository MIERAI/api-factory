package counter

import "github.com/MIERAI/api-factory/runtime/aggregate"

type CopyInput struct {
	CounterID string `json:"counter_id"`
	FromID    string `json:"from_id"`
}

// CopyRefs: 参考(设计稿的 参考: source = 来源的计数器的视图;找不到时 = 拒绝,所以这里总是有)。
type CopyRefs struct {
	Source *CounterView `json:"source"`
}

type CopyResult struct {
	Value int64  `json:"value"`
	From  string `json:"from"`
}

// Copied: counter.copied 的 data(64 位整数在 protojson 里是字符串)。
type Copied struct {
	CounterID string `json:"counter_id"`
	FromID    string `json:"from_id"`
	Value     int64  `json:"value,string"`
}

// Copy: 把来源的值复制过来(备注不复制),发出 counter.copied。
func Copy(s Counter, in CopyInput, refs CopyRefs, _ aggregate.Env) (Counter, CopyResult, []aggregate.Event, error) {
	if in.FromID == in.CounterID {
		return s, CopyResult{}, nil, aggregate.Reject("SAME_COUNTER", "a counter cannot copy itself")
	}
	if err := check(refs.Source.Value); err != nil { // 上限和加减一样
		return s, CopyResult{}, nil, err
	}
	s.Value = refs.Source.Value
	s.Adds++
	ev := aggregate.Event{Type: "counter.copied", Payload: Copied{CounterID: in.CounterID, FromID: in.FromID, Value: s.Value}}
	return s, CopyResult{Value: s.Value, From: in.FromID}, []aggregate.Event{ev}, nil
}
