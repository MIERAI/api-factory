package counter

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// counterV1: 结构版本 1 的状态(最后一次掷骰子是两个字段)。
type counterV1 struct {
	Value    int64     `json:"value"`
	Adds     int64     `json:"adds"`
	Notes    []string  `json:"notes,omitempty"`
	LastRoll int64     `json:"last_roll,omitempty"`
	RolledAt time.Time `json:"rolled_at,omitzero"`
}

// Migrate: 旧的结构版本的状态 → 当前(2)。1 → 2: last_roll(点数)+ rolled_at(时刻)→ last_roll: { points, at };
// 没掷过(两个都没有)→ 没有 last_roll。
func Migrate(from int, old []byte) (Counter, error) {
	if from != 1 {
		return Counter{}, fmt.Errorf("counter: no migration from schema %d", from)
	}
	var v1 counterV1
	dec := json.NewDecoder(strings.NewReader(string(old)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v1); err != nil {
		return Counter{}, fmt.Errorf("counter: schema 1: %w", err)
	}
	s := Counter{Value: v1.Value, Adds: v1.Adds, Notes: v1.Notes}
	if v1.LastRoll != 0 || !v1.RolledAt.IsZero() {
		s.LastRoll = &LastRoll{Points: v1.LastRoll, At: v1.RolledAt}
	}
	return s, nil
}
