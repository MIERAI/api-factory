package accept

import (
	"testing"
	"time"

	"apifactory/factory/ir"
)

// 用到 今天 的命令的时钟: 第 todayLead 个请求正好在领域的时区的零点;零点的某一边 UTC 的日期和领域的日期不同。
func TestBeforeMidnight(t *testing.T) {
	for _, zone := range []string{"UTC", "Asia/Tokyo", "America/New_York", "Asia/Kolkata"} {
		t0, err := beforeMidnight(zone)
		if err != nil {
			t.Fatal(err)
		}
		loc, _ := time.LoadLocation(zone)
		at := t0.Add(todayLead * time.Minute)
		if s := at.In(loc).Format("2006-01-02 15:04:05"); s != "2026-11-02 00:00:00" {
			t.Errorf("%s: %s", zone, s)
		}
		before := at.Add(-time.Minute)
		diff := func(x time.Time) bool { return x.In(loc).Day() != x.UTC().Day() }
		if zone != "UTC" && !diff(before) && !diff(at) {
			t.Errorf("%s: a wrong zone (UTC) would give the same dates", zone)
		}
	}
	if _, err := beforeMidnight("Asia/Nowhere"); err == nil {
		t.Error("unknown zone")
	}
}

func TestTodayColsAndZone(t *testing.T) {
	today := &ir.CmdExpr{Op: "today", Name: "Asia/Tokyo", Type: "date"}
	op := ir.CommandOp{Kind: "update", Table: "counts",
		Key:  []ir.CommandVal{{Column: "who", Expr: &ir.CmdExpr{Op: "actor"}}, {Column: "day", Expr: today}},
		Cond: &ir.CmdExpr{Op: "<", Args: []*ir.CmdExpr{{Op: "col", Name: "last_on"}, today}}}
	if z := todayZone([]ir.CommandOp{op}); z != "Asia/Tokyo" {
		t.Errorf("zone %q", z)
	}
	if c := todayCols(op); len(c) != 2 || c[0] != "day" || c[1] != "last_on" {
		t.Errorf("cols %v", c)
	}
	if z := todayZone([]ir.CommandOp{{Kind: "update", Key: op.Key[:1]}}); z != "" {
		t.Errorf("a command without 今天: %q", z)
	}
}
