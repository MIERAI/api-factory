package aggexec_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/clock"
	"github.com/MIERAI/api-factory/runtime/internal/itest"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// 测试用的计数器聚合(中立;和工厂仓库 design/counters 的规则同一个形状)。
type counter struct {
	N     int64    `json:"n"`
	Notes []string `json:"notes,omitempty"`
}

type addIn struct {
	By   int64  `json:"by"`
	Note string `json:"note,omitempty"`
}

type addOut struct {
	N int64 `json:"n"`
}

func add(s counter, in addIn, env aggregate.Env) (counter, addOut, []aggregate.Event, error) {
	switch {
	case in.By == 13:
		panic("unlucky")
	case in.By == 99:
		return s, addOut{}, nil, errors.New("plain error")
	case in.By == 98:
		return s, addOut{}, nil, aggregate.Reject("UNDECLARED", "")
	case s.N+in.By > 100:
		return s, addOut{}, nil, aggregate.Reject("LIMIT_REACHED", fmt.Sprintf("%d + %d > 100", s.N, in.By))
	}
	s.N += in.By
	if in.Note != "" {
		s.Notes = append(s.Notes, in.Note)
	}
	return s, addOut{N: s.N}, nil, nil
}

var counters = &aggexec.Aggregate[counter]{
	Name: "counters", KeyColumn: "counter_id", Schema: 1, MaxBytes: 200,
	New:     func(aggregate.Env) counter { return counter{} },
	Reasons: []string{"LIMIT_REACHED"},
}

var addCmd = &aggexec.Command[counter, addIn, addOut]{
	API: "AddCounter", Aggregate: counters, Fn: add, Create: true,
	View: func(s counter, _ aggregate.Env) any { return map[string]int64{"n": s.N} },
}

var addExisting = &aggexec.Command[counter, addIn, addOut]{API: "AddExisting", Aggregate: counters, Fn: add}

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	tx   *txn.Executor
}

func setup(t *testing.T) *env {
	t.Helper()
	u := itest.NewDB(t)
	p := itest.Pool(t, u)
	if _, err := p.Exec(context.Background(), aggexec.PlatformSQL([]aggexec.Table{{Name: "counters", KeyColumn: "counter_id", KeyType: "text"}})); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, pool: p, tx: txn.New(p)}
}

func ctxAt(seed uint64) context.Context {
	ctx := clock.With(context.Background(), time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	return aggexec.WithSeed(ctx, seed)
}

func (e *env) run(ctx context.Context, c *aggexec.Command[counter, addIn, addOut], rid, key string, by int64) (*aggexec.Outcome, error) {
	return c.Run(ctx, e.tx, rid, key, map[string]any{"by": by})
}

func (e *env) state(key string) (n int64, version int64, found bool) {
	var raw []byte
	err := e.pool.QueryRow(context.Background(), "SELECT state, version FROM counters WHERE counter_id = $1", key).Scan(&raw, &version)
	if err != nil {
		return 0, 0, false
	}
	var c counter
	if err := json.Unmarshal(raw, &c); err != nil {
		e.t.Fatal(err)
	}
	return c.N, version, true
}

func (e *env) count(table string) int {
	var n int
	if err := e.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func reason(err error) string {
	var ae *aggexec.Error
	if errors.As(err, &ae) {
		if ae.Reason != "" {
			return ae.Reason
		}
		return ae.Code.String()
	}
	return "other:" + fmt.Sprint(err)
}

const (
	rid1 = "00000000-0000-4000-8000-000000000001"
	rid2 = "00000000-0000-4000-8000-000000000002"
	rid3 = "00000000-0000-4000-8000-000000000003"
)

func TestCommandLifecycle(t *testing.T) {
	e := setup(t)
	ctx := ctxAt(42)
	out, err := e.run(ctx, addCmd, rid1, "a", 5)
	if err != nil || out.Version != 1 || string(out.Result) != `{"n":5}` || string(out.View) != `{"n":5}` {
		t.Fatalf("create: %+v %v", out, err)
	}
	// 同一个请求编号、同一个输入 → 存下来的响应,不再执行
	out2, err := e.run(ctx, addCmd, rid1, "a", 5)
	if err != nil || !out2.Replayed || out2.Version != 1 || string(out2.Result) != `{"n":5}` {
		t.Fatalf("replay: %+v %v", out2, err)
	}
	if n, v, _ := e.state("a"); n != 5 || v != 1 {
		t.Fatalf("replay executed again: n=%d v=%d", n, v)
	}
	// 同一个请求编号、不同的输入 → REQUEST_ID_REUSED(不记)
	if _, err := e.run(ctx, addCmd, rid1, "a", 6); reason(err) != aggexec.ReasonRequestIDReused {
		t.Fatalf("reuse: %v", err)
	}
	// 同一个请求编号、另一个 API(同一个输入)→ 也是 REQUEST_ID_REUSED(作用范围 = 聚合 + 键)
	if _, err := e.run(ctx, addExisting, rid1, "a", 5); reason(err) != aggexec.ReasonRequestIDReused {
		t.Fatalf("reuse across APIs: %v", err)
	}
	// 业务拒绝: 状态不变,请求编号记下(之后状态变了,同一个请求再来仍然是同一个错误)
	if _, err := e.run(ctx, addCmd, rid2, "a", 96); reason(err) != "LIMIT_REACHED" {
		t.Fatalf("reject: %v", err)
	}
	if n, v, _ := e.state("a"); n != 5 || v != 1 {
		t.Fatalf("reject wrote: n=%d v=%d", n, v)
	}
	if _, err := e.run(ctx, addCmd, rid3, "a", -50); err != nil { // 减到 -45: 之后 +96 不会超
		t.Fatal(err)
	}
	if _, err := e.run(ctx, addCmd, rid2, "a", 96); reason(err) != "LIMIT_REACHED" {
		t.Fatalf("rejected request replayed as: %v", err)
	}
	if got := e.count("factory_agg_ops"); got != 2 {
		t.Fatalf("ops = %d, want 2 (only writes)", got)
	}
	if got := e.count("factory_agg_requests"); got != 3 {
		t.Fatalf("requests = %d, want 3", got)
	}
	// 不存在 + 不存在时: 报错 → NOT_FOUND(不记)
	if _, err := e.run(ctx, addExisting, rid1, "zz", 1); reason(err) != "not_found" {
		t.Fatalf("not found: %v", err)
	}
	// 操作记录: 种子、输入、规则的版本
	var seed int64
	var input string
	if err := e.pool.QueryRow(context.Background(), "SELECT seed, input::text FROM factory_agg_ops WHERE agg_key = 'a' AND version = 1").Scan(&seed, &input); err != nil {
		t.Fatal(err)
	}
	if seed != 42 || input != `{"by": 5}` {
		t.Fatalf("op record: seed %d input %s", seed, input)
	}
}

func TestRuleFailuresAreInternalAndWriteNothing(t *testing.T) {
	e := setup(t)
	ctx := ctxAt(1)
	if _, err := e.run(ctx, addCmd, rid1, "a", 1); err != nil {
		t.Fatal(err)
	}
	for i, by := range []int64{13, 99, 98} {
		rid := fmt.Sprintf("00000000-0000-4000-8000-0000000001%02d", i)
		_, err := e.run(ctx, addCmd, rid, "a", by)
		if reason(err) != "internal" {
			t.Fatalf("by=%d: %v", by, err)
		}
		ce := aggexec.ConnectError(err, "x")
		if connect.CodeOf(ce) != connect.CodeInternal || strings.Contains(ce.Error(), "unlucky") {
			t.Fatalf("by=%d: connect error %v leaks or wrong code", by, ce)
		}
	}
	if n, v, _ := e.state("a"); n != 1 || v != 1 {
		t.Fatalf("state changed: %d %d", n, v)
	}
	if got := e.count("factory_agg_requests"); got != 1 {
		t.Fatalf("internal errors recorded their request ids: %d", got)
	}
	// 状态太大: 拒绝 + 记下请求编号,状态不变
	long := strings.Repeat("x", 300)
	_, err := addCmd.Run(ctx, e.tx, rid2, "a", map[string]any{"by": 1, "note": long})
	if reason(err) != aggexec.ReasonStateTooLarge {
		t.Fatalf("too large: %v", err)
	}
	if got := e.count("factory_agg_requests"); got != 2 {
		t.Fatalf("too large not recorded: %d", got)
	}
	// 存下来的状态解不开(规则的类型不认识的字段)/ 结构版本比程序新 → INTERNAL,状态不变
	if _, err := e.pool.Exec(context.Background(), `UPDATE counters SET state = '{"n": 1, "extra": true}'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.run(ctx, addCmd, rid3, "a", 1); reason(err) != "internal" {
		t.Fatalf("undecodable: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE counters SET state = '{"n": 1}', schema = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.run(ctx, addCmd, rid3, "a", 1); reason(err) != "internal" {
		t.Fatalf("newer schema: %v", err)
	}
}

func TestMigration(t *testing.T) {
	e := setup(t)
	agg := *counters
	agg.Schema = 2
	agg.Migrate = func(from int, old []byte) (counter, error) {
		var v1 struct{ Count int64 }
		if err := json.Unmarshal(old, &v1); err != nil {
			return counter{}, err
		}
		return counter{N: v1.Count}, nil
	}
	cmd := *addCmd
	cmd.Aggregate = &agg
	ctx := ctxAt(1)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO counters VALUES ('m', '{"Count": 7}', 3, 1, now(), now())`); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Run(ctx, e.tx, rid1, "m", map[string]any{"by": 1})
	if err != nil || out.Version != 4 || string(out.Result) != `{"n":8}` {
		t.Fatalf("%+v %v", out, err)
	}
	var schema int
	_ = e.pool.QueryRow(context.Background(), "SELECT schema FROM counters").Scan(&schema)
	if schema != 2 {
		t.Fatalf("schema after write = %d", schema)
	}
}

// 故障注入(§7.3): 每个步骤之后失败 → 什么都没留下;之后同一个请求编号执行且只执行一次。
func TestFaultInjectionEveryStep(t *testing.T) {
	e := setup(t)
	base := ctxAt(1)
	if _, err := e.run(base, addCmd, rid1, "f", 1); err != nil {
		t.Fatal(err)
	}
	for _, steps := range []struct {
		by    int64
		steps int
	}{{1, 5}, {200, 3}} { // 成功: 读 / 纯函数 / 写回 / 记录 / 请求编号;拒绝: 读 / 纯函数 / 请求编号
		for k := 1; k <= steps.steps; k++ {
			ops, reqs := e.count("factory_agg_ops"), e.count("factory_agg_requests")
			_, v0, _ := e.state("f")
			_, err := e.run(txn.WithFault(base, k), addCmd, rid2, "f", steps.by)
			if txn.ReasonOf(err) != txn.Injected {
				t.Fatalf("by=%d k=%d: want injected, got %v", steps.by, k, err)
			}
			if _, v, _ := e.state("f"); v != v0 || e.count("factory_agg_ops") != ops || e.count("factory_agg_requests") != reqs {
				t.Fatalf("by=%d k=%d: something was left behind", steps.by, k)
			}
		}
		_, err := e.run(txn.WithFault(base, steps.steps+1), addCmd, rid2, "f", steps.by)
		if steps.by == 1 && err != nil || steps.by == 200 && reason(err) != "LIMIT_REACHED" {
			t.Fatalf("by=%d: after the last step: %v", steps.by, err)
		}
		if steps.by == 1 {
			if n, v, _ := e.state("f"); n != 2 || v != 2 {
				t.Fatalf("executed %d times?", v-1)
			}
		}
		_, _ = e.pool.Exec(context.Background(), "DELETE FROM factory_agg_requests WHERE request_id = $1", rid2)
	}
}

// 并发(§7.5)。
func TestConcurrency(t *testing.T) {
	e := setup(t)
	ctx := ctxAt(1)
	// 同一个键(还不存在)、同一个请求编号同时 8 个 → 只执行一次,8 个响应相同
	var wg sync.WaitGroup
	outs := make([]string, 8)
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := e.run(ctx, addCmd, rid1, "c", 1)
			if err != nil {
				outs[i] = "err " + err.Error()
				return
			}
			outs[i] = fmt.Sprintf("%d %s", o.Version, o.Result)
		}()
	}
	wg.Wait()
	for _, o := range outs {
		if o != outs[0] || strings.HasPrefix(o, "err") {
			t.Fatalf("same request id, different responses: %q", outs)
		}
	}
	if n, v, _ := e.state("c"); n != 1 || v != 1 {
		t.Fatalf("executed more than once: n=%d v=%d", n, v)
	}
	// 同一个键、不同的请求编号同时 N 个 → 没有丢失的更新
	const n = 40
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.run(ctx, addCmd, fmt.Sprintf("00000000-0000-4000-8000-1000000000%02d", i), "c", 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		if err == nil {
			ok++
		} else {
			t.Logf("concurrent: %v", err)
		}
	}
	if got, v, _ := e.state("c"); got != int64(1+ok) || v != int64(1+ok) || ok < n/2 {
		t.Fatalf("lost updates: n=%d v=%d successes=%d", got, v, ok)
	}
	// 不同的键之间不互相等: 键 c 锁住时,键 d 照常执行
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), "SELECT 1 FROM counters WHERE counter_id = 'c' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.run(ctx, addCmd, rid2, "d", 1)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("key d waited for the lock on key c")
	}
	blocked := make(chan error, 1)
	go func() {
		_, err := e.run(ctx, addCmd, rid3, "c", 1)
		blocked <- err
	}()
	select {
	case <-blocked:
		t.Fatal("key c did not wait for its lock")
	case <-time.After(300 * time.Millisecond):
	}
	_ = tx.Rollback(context.Background())
	if err := <-blocked; err != nil {
		t.Fatal(err)
	}
}

func TestView(t *testing.T) {
	e := setup(t)
	view := &aggexec.View[counter]{API: "GetCounter", Aggregate: counters, Fn: func(s counter, env aggregate.Env) any { return map[string]any{"n": s.N, "actor": env.Actor} }}
	ctx := ctxAt(1)
	if _, _, err := view.Run(ctx, e.pool, "v"); reason(err) != "not_found" {
		t.Fatalf("missing: %v", err)
	}
	init := *view
	init.Initial = true
	if v, out, err := init.Run(ctx, e.pool, "v"); err != nil || v != 0 || string(out) != `{"actor":"","n":0}` {
		t.Fatalf("initial: %d %s %v", v, out, err)
	}
	if _, err := e.run(ctx, addCmd, rid1, "v", 3); err != nil {
		t.Fatal(err)
	}
	if v, out, err := view.Run(ctx, e.pool, "v"); err != nil || v != 1 || string(out) != `{"actor":"","n":3}` {
		t.Fatalf("view: %d %s %v", v, out, err)
	}
}

func TestCleanup(t *testing.T) {
	e := setup(t)
	ctx := ctxAt(1)
	if _, err := e.run(ctx, addCmd, rid1, "a", 1); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	if n, err := aggexec.Cleanup(context.Background(), e.pool, now.Add(8*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("after 8 days: deleted %d %v (want the request id only)", n, err)
	}
	if n, err := aggexec.Cleanup(context.Background(), e.pool, now.Add(91*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("after 91 days: deleted %d %v (want the op)", n, err)
	}
}
