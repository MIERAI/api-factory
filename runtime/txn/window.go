package txn

// 防重放的滑动窗口(api-factory docs/design/g7-code-verify.md §3.3 的 乱序)。

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// buildWindow: INSERT … ON CONFLICT (键) DO UPDATE SET counter / seen / 其他列 WHERE 这个计数还能用。
func buildWindow(b *strings.Builder, args *[]any, op Op, table string) error {
	if len(op.Key) > 0 || op.Version != nil || op.Cond != nil || len(op.Conflict) == 0 || op.Unmet == "" || op.Limit < 1 || op.Limit > MaxWindow {
		return fmt.Errorf("txn: window %s: needs Conflict, Unmet and Limit 1..%d (no Key / Version / Cond)", op.Table, MaxWindow)
	}
	if _, err := conflictKey(op); err != nil {
		return err
	}
	names, holders := []string{}, []string{}
	var sets []string
	hasCounter := false
	for _, c := range op.Values {
		if c.Incr != 0 || c.Expr != nil || c.Name == "seen" {
			return fmt.Errorf("txn: window %s: column %s: only plain values, seen is computed", op.Table, c.Name)
		}
		n := pgx.Identifier{c.Name}.Sanitize()
		*args = append(*args, arg(c.Value))
		names, holders = append(names, n), append(holders, "$"+strconv.Itoa(len(*args)))
		switch {
		case c.Name == "counter":
			hasCounter = true
		case !contains(op.Conflict, c.Name):
			sets = append(sets, n+" = EXCLUDED."+n)
		}
	}
	if !hasCounter || contains(op.Conflict, "counter") {
		return errors.New("txn: window " + op.Table + ": Values needs counter (not part of the key)")
	}
	cols := make([]string, len(op.Conflict))
	for i, c := range op.Conflict {
		cols[i] = pgx.Identifier{c}.Sanitize()
	}
	old, size, mask := table+`."counter"`, strconv.Itoa(op.Limit), strconv.FormatInt(1<<op.Limit-1, 10)
	seen := table + `."seen"`
	ahead, behind := `(EXCLUDED."counter" - `+old+`)`, `(`+old+` - EXCLUDED."counter")`
	sets = append([]string{
		`"counter" = GREATEST(` + old + `, EXCLUDED."counter")`,
		`"seen" = CASE WHEN ` + ahead + ` >= ` + size + ` THEN 1` +
			` WHEN ` + ahead + ` > 0 THEN ((` + seen + ` << ` + ahead + `::int) | 1) & ` + mask +
			` ELSE ` + seen + ` | (1::bigint << ` + behind + `::int) END`,
	}, sets...)
	b.WriteString("INSERT INTO " + table + " (" + strings.Join(names, ", ") + `, "seen") VALUES (` + strings.Join(holders, ", ") + ", 1)")
	b.WriteString(" ON CONFLICT (" + strings.Join(cols, ", ") + ") DO UPDATE SET " + strings.Join(sets, ", "))
	b.WriteString(" WHERE " + ahead + " > 0 OR (" + behind + " < " + size + " AND (" + seen + " >> " + behind + "::int) & 1 = 0)")
	return nil
}
