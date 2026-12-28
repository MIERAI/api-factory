// Package localdate 是请求开始的时刻在某个时区里的日期(命令里的 今天)。和 now() 用同一个时刻(clock.Now(ctx)):
// 同一个请求里的 现在 和 今天 不会分在零点的两边。
//
// 时区的数据编进二进制(time/tzdata): 没有 /usr/share/zoneinfo 的镜像里也能用。单独一个包 = 不用 今天 的服务不会变大。
package localdate

import (
	"context"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/MIERAI/api-factory/runtime/clock"
)

var zones sync.Map // 名字 → *time.Location

// Today: 请求开始的时刻在时区 zone(IANA 名)里的日期(UTC 的零点表示,写进 date 的列)。
// zone 由工厂在生成时检查过;不认识的时区 = 程序写错了,panic(不悄悄换成 UTC)。
func Today(ctx context.Context, zone string) time.Time {
	return On(clock.Now(ctx), zone)
}

// On: 时刻 t 在时区 zone 里的日期。
func On(t time.Time, zone string) time.Time {
	y, m, d := t.In(location(zone)).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func location(zone string) *time.Location {
	if l, ok := zones.Load(zone); ok {
		return l.(*time.Location)
	}
	l, err := time.LoadLocation(zone)
	if err != nil {
		panic("localdate: " + err.Error())
	}
	zones.Store(zone, l)
	return l
}
