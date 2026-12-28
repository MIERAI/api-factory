package command

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/api-factory/runtime/localdate"

	"apifactory/factory/core"
	"apifactory/factory/ir"
)

func todayScope(zone string) Scope {
	return Scope{Zone: zone, Gen: func(string) bool { return false },
		Column: func(c string) (string, bool) {
			t, ok := map[string]string{"day": "date", "at": "timestamptz", "n": "int4"}[c]
			return t, ok
		}}
}

// 今天: 设计稿写 今天(领域的时区),spec 写 今天('时区');两种写法解析成同一棵树,再写出来不变。
func TestTodaySpecForm(t *testing.T) {
	parse := func(src string, sc Scope) (*ir.CmdExpr, error) {
		x, err := ParseExpr(src, false)
		if err == nil {
			err = Resolve(x, sc, "date", "", "")
		}
		return x, err
	}
	x, err := parse("今天", todayScope("Asia/Tokyo"))
	if err != nil {
		t.Fatal(err)
	}
	text := Format(x)
	if text != "今天('Asia/Tokyo')" || !x.UsesNow() || x.Type != "date" {
		t.Fatalf("%s %+v", text, x)
	}
	y, err := parse(text, todayScope("")) // 编译器读 spec: 时区已经写明
	if err != nil || Format(y) != text {
		t.Fatalf("round trip: %v %v", y, err)
	}
	c, err := ParseExpr("day < 今天 并且 n < 5", true)
	if err == nil {
		err = Resolve(c, todayScope("Asia/Tokyo"), "", "", "")
	}
	if err != nil || Format(c) != "day < 今天('Asia/Tokyo') 并且 n < 5" {
		t.Fatalf("cond: %v", err)
	}
}

func TestTodayErrors(t *testing.T) {
	noGen := todayScope("Asia/Tokyo")
	noGen.Gen = nil
	for _, c := range []struct {
		src, col string
		sc       Scope
		want     string
	}{
		{"今天", "date", noGen, "只能用在请求的组合命令"},
		{"今天", "date", todayScope(""), "没有时区"},
		{"今天", "timestamptz", todayScope("Asia/Tokyo"), "不能写进"}, // 时间的列写 现在
		{"今天('UTC')", "date", todayScope("Asia/Tokyo"), "时区写在领域里"},
		{"今天('Asia/Nowhere')", "date", todayScope(""), "无法识别"},
		{"今天(day)", "date", todayScope("UTC"), "只能是时区的名字"},
		{"今天 + 1 天", "date", todayScope("UTC"), "时长只能写在 现在"},
	} {
		x, err := ParseExpr(c.src, false)
		if err == nil {
			err = Resolve(x, c.sc, c.col, "", "")
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.src, err, c.want)
		}
	}
}

func evalToday(t *testing.T, zone string, now time.Time) string {
	t.Helper()
	v, err := EvalValue(&ir.CmdExpr{Op: "today", Name: zone, Type: "date"}, nil, now.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	return v.(string)
}

func TestTodayModel(t *testing.T) {
	for _, c := range [][3]string{
		{"2026-12-28T14:59:59Z", "Asia/Tokyo", "2026-12-28"},
		{"2026-12-28T15:00:00Z", "Asia/Tokyo", "2026-12-29"},
		{"2026-12-28T15:00:00Z", "UTC", "2026-12-28"},
		{"2026-12-29T04:59:59.999999Z", "America/New_York", "2026-12-28"},
	} {
		now, _ := time.Parse(time.RFC3339Nano, c[0])
		if got := evalToday(t, c[1], now); got != c[2] {
			t.Errorf("%s %s = %s, want %s", c[0], c[1], got, c[2])
		}
	}
}

// 参考模型(核心元件 local_date 的求值器,元件认证里和 Postgres 比过)= 生成的代码用的 runtime/localdate:
// 几个时区(东、西、半小时的时差、夏令时)的零点前后和随机的时刻。
func TestTodayModelEqualsRuntime(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for _, zone := range []string{"UTC", "Asia/Tokyo", "America/New_York", "Asia/Kolkata", "Pacific/Auckland", "America/Sao_Paulo", "Pacific/Apia"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 400; i++ {
			day := time.Date(2010+rnd.Intn(25), 1, 1+rnd.Intn(365), 0, 0, 0, 0, loc)
			for _, d := range []time.Duration{-time.Second, -time.Microsecond, 0, time.Microsecond, time.Second, time.Duration(rnd.Int63n(int64(24 * time.Hour)))} {
				now := day.Add(d)
				model, err := core.DateIn(now, zone)
				if err != nil {
					t.Fatal(err)
				}
				if got := localdate.On(now, zone); !got.Equal(model) || evalToday(t, zone, now) != got.Format("2006-01-02") {
					t.Fatalf("%s %s: runtime %v, model %v", now.UTC(), zone, got, model)
				}
			}
		}
	}
}
