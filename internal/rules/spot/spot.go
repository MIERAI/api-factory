// Package spot 是到访聚合(design/spots)的规则: 纯函数,只用 runtime/aggregate。
// 敏感的输入(G6, docs/design/g6-sensitive-inputs.md)的中立样例: 请求里的坐标是敏感的,预处理 Prepare 把它变成
// 「有没有定位、在不在范围里、百米级的格子」,只有这个结果落库(操作记录、请求编号表、状态)。
package spot

import "github.com/MIERAI/api-factory/runtime/aggregate"

// Visits: 一个人的到访记录(状态)。
type Visits struct {
	Count int64 `json:"count"`
	Last  *Cell `json:"last,omitempty"` // 最后一次到访的格子(百米级,不是坐标)
}

// Cell: 百米级的格子 = 坐标(百万分之一度)除以 1000 四舍五入(千分之一度,纬度方向约 111 米)。
type Cell struct {
	LatE3 int64 `json:"lat_e3"`
	LngE3 int64 `json:"lng_e3"`
}

// RawInput: 请求的输入(原样;坐标是敏感的,只在内存里)。没有定位 = lat / lng 是 nil。
type RawInput struct {
	SpotID string `json:"spot_id"`
	Lat    *int64 `json:"lat"` // 百万分之一度
	Lng    *int64 `json:"lng"`
}

// Input: 预处理之后的输入(落库的是它)。
type Input struct {
	SpotID string `json:"spot_id"`
	Fix    bool   `json:"fix"`  // 有定位
	Near   bool   `json:"near"` // 在地点的范围里(纬度、经度方向各不超过半径;样例用方框)
	Cell   *Cell  `json:"cell,omitempty"`
}

// SpotRow: 地点表的一行(参考;整行的 to_jsonb,只用到这几列)。
type SpotRow struct {
	SpotID  string `json:"spot_id"`
	LatE6   int64  `json:"lat_e6"`
	LngE6   int64  `json:"lng_e6"`
	RadiusM int64  `json:"radius_m"`
}

// Refs: 参考(找不到时 = SPOT_NOT_FOUND,所以纯函数里总是有)。
type Refs struct {
	Spot *SpotRow `json:"spot"`
}

// Result: 到访的结果。
type Result struct {
	Spot  string `json:"spot"`
	Count int64  `json:"count"`
}

// View: 视图。
type View struct {
	Count int64 `json:"count"`
	Last  *Cell `json:"last,omitempty"`
}

// New: 不存在时的初始状态。
func New(aggregate.Env) Visits { return Visits{} }

// ViewOf: 视图。
func ViewOf(s Visits, _ aggregate.Env) View { return View{Count: s.Count, Last: s.Last} }

// within: 百万分之一度的差 d 换成米(1 度 = 111 千米;样例不做经度方向的余弦修正)之后不超过 r 米。
// 不先换成整数的米再比(那样会舍掉不足 1 米的部分: 200.9 米也算在 200 米里): d × 111 / 1000 ≤ r ⇔ d × 111 ≤ r × 1000。
func within(d, r int64) bool {
	if d < 0 {
		d = -d
	}
	return d*111 <= r*1000
}

func roundE3(v int64) int64 {
	if v < 0 {
		return -((-v + 500) / 1000)
	}
	return (v + 500) / 1000
}

// Prepare: 原样的输入 + 参考 → 落库的输入(坐标只用来算 Near 和格子)。
func Prepare(in RawInput, ref Refs, _ aggregate.Env) Input {
	out := Input{SpotID: in.SpotID}
	if in.Lat == nil || in.Lng == nil {
		return out
	}
	out.Fix = true
	out.Cell = &Cell{LatE3: roundE3(*in.Lat), LngE3: roundE3(*in.Lng)}
	if sp := ref.Spot; sp != nil {
		out.Near = within(*in.Lat-sp.LatE6, sp.RadiusM) && within(*in.Lng-sp.LngE6, sp.RadiusM)
	}
	return out
}

// Record: 记一次到访。没有定位 → NO_FIX;不在范围里 → TOO_FAR。
func Record(s Visits, in Input, ref Refs, _ aggregate.Env) (Visits, Result, []aggregate.Event, error) {
	switch {
	case !in.Fix:
		return s, Result{}, nil, aggregate.Reject("NO_FIX", "location is required")
	case !in.Near:
		return s, Result{}, nil, aggregate.Reject("TOO_FAR", "not near the spot")
	}
	s.Count++
	c := *in.Cell
	s.Last = &c
	return s, Result{Spot: ref.Spot.SpotID, Count: s.Count}, nil, nil
}
