package perf

// 聚合命令 / 聚合读取(R7): 一个请求的 SQL 全部按主键(读 / 锁一份聚合、查请求编号、写回、两张平台表的插入)。
// 这里 EXPLAIN 读的两条(运行时 aggexec 的同一份文字)确认走主键,不是顺序扫描。并发(同一个键串行、不同的键不互相等)
// 由 runtime/aggexec 的集成测试和验收的并发测试覆盖。

import (
	"context"
	"fmt"
	"strings"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/jackc/pgx/v5"

	"apifactory/factory/ir"
)

func explainAggregate(ctx context.Context, conn *pgx.Conn, api *ir.API) Report {
	x := api.Aggregate
	r := Report{API: api.ID, Variant: "聚合"}
	var key any = "k"
	if x.KeyType == "bigint" {
		key = int64(1)
	}
	var plans []string
	for _, q := range []struct {
		name, sql string
		args      []any
	}{
		{"读聚合", aggexec.ReadSQL(x.Name, x.KeyColumn), []any{key}},
		{"请求编号", aggexec.RequestSQL, []any{x.Name, fmt.Sprint(key), "00000000-0000-0000-0000-000000000000"}},
	} {
		rows, err := conn.Query(ctx, "EXPLAIN "+q.sql, q.args...)
		if err != nil {
			r.Fail = append(r.Fail, fmt.Sprintf("%s: %v", q.name, err))
			continue
		}
		var lines []string
		for rows.Next() {
			var l string
			if err := rows.Scan(&l); err != nil {
				r.Fail = append(r.Fail, err.Error())
			}
			lines = append(lines, l)
		}
		rows.Close()
		plan := strings.Join(lines, "\n")
		if strings.Contains(plan, "Seq Scan") {
			r.Fail = append(r.Fail, fmt.Sprintf("%s: 顺序扫描(应该走主键):\n%s", q.name, plan))
		}
		plans = append(plans, q.name+": "+strings.TrimSpace(strings.SplitN(lines[0], "  (", 2)[0]))
	}
	r.Plan = strings.Join(plans, "; ")
	return r
}
