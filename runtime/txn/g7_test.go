package txn

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBuildG7(t *testing.T) {
	sql, args, err := Build(Op{Kind: CheckRow, Table: "venues", Key: []Col{{Name: "venue_id", Value: "V1"}},
		Cond: Cmp("=", C("code_version"), V(int32(2))), Unmet: "REVOKED", Returning: []string{"name"}, Into: []any{new(string)}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `SELECT coalesce(("code_version" = $1), false), "name" FROM "venues" WHERE "venue_id" = $2`; sql != want || len(args) != 2 {
		t.Errorf("check:\n got %s\nwant %s (%v)", sql, want, args)
	}
	sql, _, err = Build(Op{Kind: Upsert, Table: "gate", Conflict: []string{"who"},
		Values: []Col{{Name: "who", Value: "u"}, {Name: "at", Value: 1}},
		Cond:   Cmp("<=", C("at"), V(0)), Unmet: "TOO_SOON"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `INSERT INTO "gate" ("who", "at") VALUES ($1, $2) ON CONFLICT ("who") DO UPDATE SET "at" = EXCLUDED."at" WHERE ("gate"."at" <= $3) RETURNING 1`; sql != want {
		t.Errorf("upsert:\n got %s\nwant %s", sql, want)
	}
	for _, bad := range []Op{
		{Kind: CheckRow, Table: "t"}, // 没有键
		{Kind: CheckRow, Table: "t", Key: []Col{{Name: "k", Value: 1}}, Cond: Cmp("=", C("a"), V(1))},                                // 没有原因码
		{Kind: Upsert, Table: "t", Values: []Col{{Name: "k", Value: 1}}, Conflict: []string{"k"}},                                    // 只有键
		{Kind: Upsert, Table: "t", Values: []Col{{Name: "k", Value: 1}, {Name: "a", Value: 1}}},                                      // 没有冲突的键
		{Kind: Upsert, Table: "t", Values: []Col{{Name: "a", Value: 1}}, Conflict: []string{"k"}},                                    // 键没有值
		{Kind: Upsert, Table: "t", Key: []Col{{Name: "k", Value: 1}}, Values: []Col{{Name: "a", Value: 1}}, Conflict: []string{"k"}}, // 写了 Key
	} {
		if _, _, err := Build(bad); err == nil {
			t.Errorf("Build(%+v) should fail", bad)
		}
	}
}

// 数据库上的 G7: 检查(找不到 + 原因码、条件不成立)、新建或更新(新建、条件成立 → 更新、不成立 → Unmet)、并发只有一个通过。
func TestExecutorG7OnDB(t *testing.T) {
	url := testDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	mustExec := func(sql string) {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`DROP TABLE IF EXISTS txn_venue; DROP TABLE IF EXISTS txn_gate`)
	mustExec(`CREATE TABLE txn_venue (id text PRIMARY KEY, ver int NOT NULL, status int NOT NULL)`)
	mustExec(`CREATE TABLE txn_gate (who text PRIMARY KEY, at timestamptz NOT NULL, n int NOT NULL DEFAULT 0)`)
	defer mustExec(`DROP TABLE txn_venue; DROP TABLE txn_gate`)
	mustExec(`INSERT INTO txn_venue VALUES ('V1', 2, 1), ('V2', 1, 0)`)
	e := New(conn)
	var ver int32
	chk := func(id string, v int32) Op {
		return Op{Kind: CheckRow, Table: "txn_venue", Key: []Col{{Name: "id", Value: id}}, Cond: Cmp("=", C("ver"), V(v)),
			Unmet: "REVOKED", NotFound: "no venue", NotFoundCode: "INVALID", Returning: []string{"ver"}, Into: []any{&ver}}
	}
	if err := e.Run(ctx, chk("V1", 2)); err != nil || ver != 2 {
		t.Fatalf("check ok: %v ver=%d", err, ver)
	}
	var te *Error
	if err := e.Run(ctx, chk("V1", 1)); !errors.As(err, &te) || te.Reason != Unmet || te.Code != "REVOKED" {
		t.Errorf("check unmet: %v", err)
	}
	if err := e.Run(ctx, chk("V9", 1)); !errors.As(err, &te) || te.Reason != NotFound || te.Code != "INVALID" || !strings.HasPrefix(te.Msg, "INVALID: ") {
		t.Errorf("check not found: %v", err)
	}
	// 条件里的空 = 不成立
	if err := e.Run(ctx, Op{Kind: CheckRow, Table: "txn_venue", Key: []Col{{Name: "id", Value: "V1"}}, Cond: Cmp("=", C("ver"), V(nil)), Unmet: "X"}); ReasonOf(err) != Unmet {
		t.Errorf("check null: %v", err)
	}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	gate := func(who string, now time.Time) Op {
		return Op{Kind: Upsert, Table: "txn_gate", Conflict: []string{"who"},
			Values: []Col{{Name: "who", Value: who}, {Name: "at", Value: now}},
			Cond:   Cmp("<=", C("at"), V(now.Add(-time.Minute))), Unmet: "TOO_SOON"}
	}
	if err := e.Run(ctx, gate("u1", t0)); err != nil {
		t.Fatalf("upsert new: %v", err)
	}
	if err := e.Run(ctx, gate("u1", t0.Add(59*time.Second))); !errors.As(err, &te) || te.Reason != Unmet || te.Code != "TOO_SOON" {
		t.Errorf("upsert too soon: %v", err)
	}
	if err := e.Run(ctx, gate("u1", t0.Add(60*time.Second))); err != nil {
		t.Errorf("upsert after a minute: %v", err)
	}
	var at time.Time
	if err := conn.QueryRow(ctx, `SELECT at FROM txn_gate WHERE who = 'u1'`).Scan(&at); err != nil || !at.Equal(t0.Add(60*time.Second)) {
		t.Errorf("gate row: %v %v", at, err)
	}
	// 故障注入: 检查也算一个操作;回滚之后闸门不变
	if got := ReasonOf(e.Run(WithFault(ctx, 2), chk("V1", 2), gate("u2", t0))); got != Injected {
		t.Errorf("fault: %s", got)
	}
	var cnt int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM txn_gate WHERE who = 'u2'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Errorf("fault rolled back: %d %v", cnt, err)
	}
	// 并发: 同一个人同时 8 次(新建和更新两种情况)只有一次通过
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pe := New(pool)
	for _, who := range []string{"u3", "u1"} {
		now := t0.Add(10 * time.Minute)
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok, soon := 0, 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := pe.Run(ctx, gate(who, now))
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case ReasonOf(err) == Unmet || ReasonOf(err) == Unique || ReasonOf(err) == Retry:
					soon++
				default:
					t.Errorf("concurrent %s: %v", who, err)
				}
			}()
		}
		wg.Wait()
		if ok != 1 {
			t.Errorf("concurrent %s: %d passed (%d rejected), want exactly 1", who, ok, soon)
		}
	}
}
