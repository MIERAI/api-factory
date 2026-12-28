package localdate

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/api-factory/runtime/clock"
)

func TestToday(t *testing.T) {
	for _, c := range []struct{ now, zone, want string }{
		{"2026-12-28T14:59:59Z", "Asia/Tokyo", "2026-12-28"}, // 零点前一秒
		{"2026-12-28T14:59:59.999999Z", "Asia/Tokyo", "2026-12-28"},
		{"2026-12-28T15:00:00Z", "Asia/Tokyo", "2026-12-29"}, // 正好零点
		{"2026-12-28T15:00:00Z", "UTC", "2026-12-28"},
		{"2026-12-29T00:00:00Z", "UTC", "2026-12-29"},
		{"2026-12-29T04:59:59Z", "America/New_York", "2026-12-28"}, // 比 UTC 晚的时区
		{"2026-12-29T05:00:00Z", "America/New_York", "2026-12-29"},
		{"2026-07-01T04:00:00Z", "America/New_York", "2026-07-01"}, // 夏令时: 早一个小时
		{"2026-12-31T18:29:59Z", "Asia/Kolkata", "2026-12-31"},     // 半小时的时差,跨年
		{"2026-12-31T18:30:00Z", "Asia/Kolkata", "2027-01-01"},
	} {
		now, err := time.Parse(time.RFC3339Nano, c.now)
		if err != nil {
			t.Fatal(err)
		}
		got := Today(clock.With(context.Background(), now), c.zone)
		if got.Format("2006-01-02") != c.want || got.Location() != time.UTC || got.Hour() != 0 {
			t.Errorf("%s %s = %v, want %s", c.now, c.zone, got, c.want)
		}
	}
}

func TestUnknownZone(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("unknown zone must not fall back to UTC")
		}
	}()
	Today(context.Background(), "Asia/Nowhere")
}
