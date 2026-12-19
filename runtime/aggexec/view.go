package aggexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggregate"
)

// Querier: 能读一行的连接(*pgxpool.Pool / pgx.Tx)。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// View: 一个聚合读取(§3.7;生成的代码每个 API 一个)。按键读(不加锁)→ 视图函数 → 返回。不写。
type View[S any] struct {
	API       string
	Aggregate *Aggregate[S]
	Fn        func(s S, env aggregate.Env) any
	// Initial: 不存在时用初始状态的视图回答(version = 0);否则 NOT_FOUND
	Initial bool
}

// Run: 读出 → (结构版本旧时迁移,不写回)→ 视图函数。返回 (version, 视图的 JSON)。读在一个只读的事务里
// (x = txn.Executor: 和命令同一个连接池)。
func (v *View[S]) Run(ctx context.Context, x Executor, key any) (version int64, out json.RawMessage, err error) {
	start := time.Now()
	err = x.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var e error
		version, out, e = v.run(ctx, tx, key)
		return e
	})
	observeCommand(v.API, nil, err, time.Since(start))
	return version, out, err
}

func (v *View[S]) run(ctx context.Context, q Querier, key any) (int64, json.RawMessage, error) {
	a := v.Aggregate
	if s, ok := key.(string); ok && s == "" {
		return 0, nil, &Error{Code: connect.CodeInvalidArgument, Msg: "aggregate key is empty"}
	}
	env, err := envOf(ctx, a.Location)
	if err != nil {
		return 0, nil, err
	}
	var state []byte
	var version int64
	var schema int
	err = q.QueryRow(ctx, ReadSQL(a.Name, a.KeyColumn), key).Scan(&state, &version, &schema)
	var s S
	switch {
	case errors.Is(err, pgx.ErrNoRows) && v.Initial:
		s = a.New(env)
	case errors.Is(err, pgx.ErrNoRows):
		return 0, nil, &Error{Code: connect.CodeNotFound, Msg: fmt.Sprintf("%s not found: %v", a.Name, key)}
	case err != nil:
		return 0, nil, err
	default:
		if s, err = a.decode(state, schema); err != nil {
			return 0, nil, internal(v.API, "stored state cannot be read", err)
		}
	}
	out, p := callView(v.Fn, s, env)
	if p != nil {
		return 0, nil, internal(v.API, "the view panicked", fmt.Errorf("panic: %v", p))
	}
	b, err := json.Marshal(out)
	if err != nil {
		return 0, nil, internal(v.API, "view cannot be encoded", err)
	}
	return version, b, nil
}
