package accept

import (
	"reflect"
	"testing"

	"apifactory/factory/ir"
)

// 键 = 登录者 时,表的参考里等于例子的登录者的列(参考的键的列除外)跟着请求的登录者换。
func TestFollowCols(t *testing.T) {
	refs := []ir.AggRef{
		{Name: "room", Table: "rooms", Columns: []string{"room_id"}, Inputs: []string{"room_id"}},
		{Name: "booking", Table: "bookings", Columns: []string{"booking_id"}, Inputs: []string{"booking_id"}},
		{Name: "owner", Table: "owners", Columns: []string{"user_id"}, Inputs: []string{"user_id"}},
	}
	ex := func(actor string, bookedBy string) ir.AggExample {
		return ir.AggExample{Actor: actor, Refs: map[string]any{
			"room":    map[string]any{"room_id": "R1", "name": "会议室"},
			"booking": map[string]any{"booking_id": "B1", "user_id": bookedBy, "room_id": "R1"},
			"owner":   map[string]any{"user_id": actor},
		}}
	}
	cases := []struct {
		name string
		key  string
		exs  []ir.AggExample
		want []tableCol
	}{
		{"属于登录者的列", "$actor", []ir.AggExample{ex("P1", "P1")}, []tableCol{{"bookings", "user_id"}}},
		{"别人的行不算", "$actor", []ir.AggExample{ex("P1", "P2")}, nil},
		{"键不是登录者", "counter_id", []ir.AggExample{ex("P1", "P1")}, nil},
		{"没有登录者的例子", "$actor", []ir.AggExample{ex("", "")}, nil},
	}
	for _, c := range cases {
		e := &aggEnv{x: &ir.Aggregate{Key: c.key, Refs: refs, Examples: c.exs}}
		if got := e.followCols(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, 想要 %v", c.name, got, c.want)
		}
	}
}
