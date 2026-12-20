package txn

// 按条件改 / 删多行(G13,api-factory docs/design/g13-multi-row-writes.md)的 SQL。

import (
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/anomaly"
)

// buildMany: 按条件改 / 删多行(G13)。
//
//	UPDATE t SET … WHERE (pk) IN (SELECT pk FROM t WHERE 条件 ORDER BY pk LIMIT 上限+1 FOR UPDATE)
//	DELETE FROM t WHERE (pk) IN (SELECT pk FROM t WHERE 条件 ORDER BY pk LIMIT 上限+1 FOR UPDATE)
//
// 子查询按主键的顺序锁行(READ COMMITTED: 等到的行按最新的版本重新判断条件);多取一行 = 知道超没超过上限。
func buildMany(b *strings.Builder, args *[]any, op Op, table string) error {
	switch {
	case op.Cond == nil || !isCond(op.Cond):
		return fmt.Errorf("txn: %s %s: Cond (which rows) is required and must be a comparison or and", op.Kind, op.Table)
	case len(op.Order) == 0:
		return fmt.Errorf("txn: %s %s: Order (the primary key) is required", op.Kind, op.Table)
	case op.Limit < 1 || op.Limit > MaxLimit:
		return fmt.Errorf("txn: %s %s: Limit %d (1..%d)", op.Kind, op.Table, op.Limit, MaxLimit)
	case len(op.Key) > 0 || op.Version != nil || len(op.Conflict) > 0:
		return fmt.Errorf("txn: %s %s: Key / Version / Conflict are not for multi-row writes", op.Kind, op.Table)
	case op.Kind == DeleteMany && len(op.Values) > 0:
		return fmt.Errorf("txn: delete_many %s: Values are for update_many", op.Table)
	case op.Kind == UpdateMany && len(op.Values) == 0:
		return fmt.Errorf("txn: update_many %s without columns to set", op.Table)
	}
	pk := make([]string, len(op.Order))
	for i, c := range op.Order {
		pk[i] = pgx.Identifier{c}.Sanitize()
	}
	keys := strings.Join(pk, ", ")
	if op.Kind == DeleteMany {
		b.WriteString("DELETE FROM " + table)
	} else {
		b.WriteString("UPDATE " + table + " SET ")
		if err := setList(b, args, op); err != nil {
			return err
		}
	}
	b.WriteString(" WHERE (" + keys + ") IN (SELECT " + keys + " FROM " + table + " WHERE ")
	if err := sqlExpr(b, op.Cond, args); err != nil {
		return err
	}
	*args = append(*args, op.Limit+1)
	fmt.Fprintf(b, " ORDER BY %s LIMIT $%d FOR UPDATE)", keys, len(*args))
	return nil
}

// manyDone: 多行的操作执行之后: 碰到的行数超过上限 → 前提不满足(TOO_MANY_ROWS;调用方回滚整个事务,什么都不改);否则记下行数。
func manyDone(i int, op Op, n int) error {
	if n > op.Limit {
		anomaly.ReportWrite(op.Table, "row_limit")
		return &Error{Reason: Unmet, Op: i, Table: op.Table, Code: TooManyRows,
			Msg: fmt.Sprintf("%s: %s: more than %d rows match (nothing was changed)", TooManyRows, op.Table, op.Limit)}
	}
	if op.Count != nil {
		*op.Count = int64(n)
	}
	return nil
}
