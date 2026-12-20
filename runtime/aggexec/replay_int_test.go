package aggexec_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/clock"
)

// 重放(§6.4)用的聚合: 规则用到种子和现在(重放必须用记录里的值,现在精确到微秒)。
type tally struct {
	N  int64     `json:"n"`
	At time.Time `json:"at"`
}

type rollIn struct {
	Sides int `json:"sides"`
}

func rollTally(s tally, in rollIn, env aggregate.Env) (tally, int64, []aggregate.Event, error) {
	n := int64(env.Rand().Range(1, in.Sides))
	s.N += n
	s.At = env.Now
	return s, n, nil, nil
}

var tallies = &aggexec.Aggregate[tally]{
	Name: "tallies", KeyColumn: "tally_id", Schema: 1, MaxBytes: 1 << 10,
	New: func(aggregate.Env) tally { return tally{} },
}

var rollCmd = aggexec.NewCommand("ReplayRollTally", tallies, rollTally, true, nil)

func setupTallies(t *testing.T) *env {
	t.Helper()
	e := setup(t)
	if _, err := e.pool.Exec(context.Background(), aggexec.PlatformSQL([]aggexec.Table{{Name: "tallies", KeyColumn: "tally_id", KeyType: "text"}})); err != nil {
		t.Fatal(err)
	}
	return e
}

// rolls: n 次请求(现在带纳秒: 执行器截到微秒,和操作记录一样)。
func (e *env) rolls(key string, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		now := time.Date(2026, 12, 20, 10, 0, 0, 123456789, time.UTC).Add(time.Duration(i) * time.Minute)
		ctx := aggexec.WithSeed(clock.With(context.Background(), now), uint64(1000+i))
		if _, err := rollCmd.Run(ctx, e.tx, fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), key, map[string]any{"sides": 6}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) replay(key string, opt aggexec.ReplayOptions) *aggexec.ReplayReport {
	e.t.Helper()
	rep, err := aggexec.Replay(context.Background(), e.pool, "tallies", key, opt)
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func TestReplay(t *testing.T) {
	e := setupTallies(t)
	e.rolls("t1", 70) // 版本 1 和 64 有快照

	if rep := e.replay("t1", aggexec.ReplayOptions{From: 1}); !rep.OK() || rep.Start != 0 || rep.Replayed != 70 || rep.Last != 70 {
		t.Fatalf("from the start: %+v %+v", rep, rep.Mismatch)
	}
	if rep := e.replay("t1", aggexec.ReplayOptions{}); !rep.OK() || rep.Start != 64 || rep.Replayed != 6 {
		t.Fatalf("from the latest snapshot: %+v %+v", rep, rep.Mismatch)
	}
	if rep := e.replay("t1", aggexec.ReplayOptions{From: 63}); !rep.OK() || rep.Start != 0 || rep.Replayed != 70 {
		t.Fatalf("--from 63 starts at the snapshot of version 1: %+v", rep)
	}

	// 记录的种子被改了 → 那一步的状态不一致(第一处)
	e.exec("UPDATE factory_agg_ops SET seed = seed + 7 WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 10")
	rep := e.replay("t1", aggexec.ReplayOptions{From: 1})
	if rep.Mismatch == nil || rep.Mismatch.Version != 10 || rep.Mismatch.What != "state" {
		t.Fatalf("tampered seed: %+v %+v", rep, rep.Mismatch)
	}
	e.exec("UPDATE factory_agg_ops SET seed = seed - 7 WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 10")

	// 记录的现在差 1 微秒 → 不一致(现在是规则的输入)
	e.exec("UPDATE factory_agg_ops SET now = now + interval '1 microsecond' WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 20")
	if rep := e.replay("t1", aggexec.ReplayOptions{From: 1}); rep.Mismatch == nil || rep.Mismatch.Version != 20 {
		t.Fatalf("tampered now: %+v %+v", rep, rep.Mismatch)
	}
	e.exec("UPDATE factory_agg_ops SET now = now - interval '1 microsecond' WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 20")

	// 响应摘要
	var digest string
	if err := e.pool.QueryRow(context.Background(), "SELECT response_digest FROM factory_agg_ops WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 30").Scan(&digest); err != nil {
		t.Fatal(err)
	}
	e.exec("UPDATE factory_agg_ops SET response_digest = 'x' WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 30")
	if rep := e.replay("t1", aggexec.ReplayOptions{From: 1}); rep.Mismatch == nil || rep.Mismatch.Version != 30 || rep.Mismatch.What != "response" {
		t.Fatalf("tampered response digest: %+v %+v", rep, rep.Mismatch)
	}
	if rep := e.replay("t1", aggexec.ReplayOptions{}); !rep.OK() { // 最近的快照之后的段落不受影响
		t.Fatalf("from the latest snapshot: %+v %+v", rep, rep.Mismatch)
	}
	e.exec("UPDATE factory_agg_ops SET response_digest = $1 WHERE aggregate = 'tallies' AND agg_key = 't1' AND version = 30", digest)

	// 规则的版本不同 → 停下;--any-rules → 继续
	e.exec("UPDATE factory_agg_ops SET rules_version = 'v0.0.1-old' WHERE aggregate = 'tallies' AND agg_key = 't1' AND version >= 40")
	if rep := e.replay("t1", aggexec.ReplayOptions{From: 1}); rep.Stopped != 40 || rep.Replayed != 39 || rep.Mismatch != nil {
		t.Fatalf("rules version: %+v %+v", rep, rep.Mismatch)
	}
	if rep := e.replay("t1", aggexec.ReplayOptions{From: 1, AnyRules: true}); !rep.OK() || rep.Replayed != 70 {
		t.Fatalf("--any-rules: %+v %+v", rep, rep.Mismatch)
	}

	// 表被别人改了(不经过执行器)→ 表不一致
	e.exec(`UPDATE tallies SET state = jsonb_set(state, '{n}', '0') WHERE tally_id = 't1'`)
	if rep := e.replay("t1", aggexec.ReplayOptions{AnyRules: true}); rep.Mismatch != nil || rep.Table == "" {
		t.Fatalf("table changed: %+v", rep)
	}

	// 起点(测试用): 直接写进表的聚合
	if rep := e.replay("t1", aggexec.ReplayOptions{AnyRules: true, NoTable: true}); !rep.OK() {
		t.Fatalf("no table: %+v", rep)
	}
	if _, err := aggexec.Replay(context.Background(), e.pool, "tallies", "none", aggexec.ReplayOptions{}); err == nil {
		t.Fatal("no records: want an error")
	}
}
