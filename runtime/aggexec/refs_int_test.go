package aggexec_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/consume"
	"github.com/MIERAI/api-factory/runtime/message"
	"github.com/MIERAI/api-factory/runtime/outbox"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// R7-2: 参考(表 + 另一种聚合)、事件(契约检查 + outbox)、消息处理器里执行。

type priceRefs struct {
	Product *struct {
		SKU   string `json:"sku"`
		Price int64  `json:"price"`
	} `json:"product"`
	Other *struct {
		N int64 `json:"n"`
	} `json:"other"`
}

type buyIn struct {
	SKU   string `json:"sku"`
	Other string `json:"other"`
	Emit  string `json:"emit,omitempty"`
}

func buy(s counter, in buyIn, refs priceRefs, env aggregate.Env) (counter, addOut, []aggregate.Event, error) {
	s.N += refs.Product.Price
	if refs.Other != nil {
		s.N += refs.Other.N
	}
	var ev []aggregate.Event
	switch in.Emit {
	case "ok":
		ev = append(ev, aggregate.Event{Type: "counter.bought", Payload: map[string]any{"sku": in.SKU, "n": s.N}})
	case "undeclared":
		ev = append(ev, aggregate.Event{Type: "counter.other", Payload: map[string]any{}})
	case "bad":
		ev = append(ev, aggregate.Event{Type: "counter.bought", Payload: map[string]any{"sku": 1}})
	}
	return s, addOut{N: s.N}, ev, nil
}

func setupRefs(t *testing.T) (*env, *aggexec.Command[counter, buyIn, addOut]) {
	e := setup(t)
	ctx := context.Background()
	for _, q := range []string{
		"CREATE TABLE products (sku text PRIMARY KEY, price bigint NOT NULL)",
		"INSERT INTO products VALUES ('A', 5), ('B', 7)",
		outbox.PlatformSQL,
	} {
		if _, err := e.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	others := &aggexec.Aggregate[counter]{Name: "counters", KeyColumn: "counter_id", Schema: 1, MaxBytes: 200, New: func(aggregate.Env) counter { return counter{} }}
	view := func(s counter, _ aggregate.Env) map[string]int64 { return map[string]int64{"n": s.N} }
	c := aggexec.NewCommandRefs("Buy", counters, buy, true, nil, []aggexec.Ref{
		aggexec.TableRef("product", "products", []string{"sku"}, []string{"sku"}, "PRODUCT_NOT_FOUND"),
		aggexec.AggregateRef("other", others, view, "other", ""),
	}).WithEmits(outbox.NewWriter("test"), map[string]aggexec.Emit{
		"counter.bought": {Kind: message.Event, Version: 1, Subject: "sku", Fields: []aggexec.Field{{Name: "sku", Type: "string", Required: true}, {Name: "n", Type: "integer"}}},
	})
	counters.Reasons = append(counters.Reasons, "PRODUCT_NOT_FOUND")
	t.Cleanup(func() { counters.Reasons = []string{"LIMIT_REACHED"} })
	return e, c
}

func TestRefsAndEvents(t *testing.T) {
	e, c := setupRefs(t)
	ctx := ctxAt(1)
	// 参考: 表的一行 + 另一份聚合(不存在 → null)
	out, err := c.Run(ctx, e.tx, rid1, "x", map[string]any{"sku": "A", "other": "nobody", "emit": "ok"})
	if err != nil || string(out.Result) != `{"n":5}` {
		t.Fatalf("%v %s", err, out.Result)
	}
	if _, err := addCmd.Run(ctx, e.tx, rid1, "y", map[string]any{"by": 10}); err != nil {
		t.Fatal(err)
	}
	out, err = c.Run(ctx, e.tx, rid2, "x", map[string]any{"sku": "B", "other": "y"})
	if err != nil || string(out.Result) != `{"n":22}` {
		t.Fatalf("%v %s", err, out.Result)
	}
	// 操作记录里有参考的值和事件
	var refs, events []byte
	if err := e.pool.QueryRow(context.Background(), "SELECT refs::text, coalesce(events::text, '') FROM factory_agg_ops WHERE agg_key = 'x' AND version = 1").Scan(&refs, &events); err != nil {
		t.Fatal(err)
	}
	if !jsonEq(refs, `{"other": null, "product": {"sku": "A", "price": 5}}`) || !jsonEq(events, `[{"type": "counter.bought", "data": {"n": 5, "sku": "A"}}]`) {
		t.Fatalf("refs %s events %s", refs, events)
	}
	// outbox: 一条(第二个请求没有事件)
	var typ, subject string
	var data []byte
	if err := e.pool.QueryRow(context.Background(), "SELECT type, subject, (envelope->'data')::text FROM factory_outbox").Scan(&typ, &subject, &data); err != nil {
		t.Fatal(err)
	}
	if typ != "counter.bought" || subject != "A" || !jsonEq(data, `{"sku": "A", "n": 5}`) {
		t.Fatalf("%s %s %s", typ, subject, data)
	}
	// 参考找不到 + 原因码 → 业务拒绝(记下请求编号),纯函数不执行
	if _, err := c.Run(ctx, e.tx, rid3, "x", map[string]any{"sku": "Z", "other": "y"}); reason(err) != "PRODUCT_NOT_FOUND" {
		t.Fatalf("missing ref: %v", err)
	}
	// 没声明的事件 / 违反契约 → INTERNAL,什么都不写
	before := e.count("factory_agg_ops")
	for i, emit := range []string{"undeclared", "bad"} {
		rid := fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+i)
		if _, err := c.Run(ctx, e.tx, rid, "x", map[string]any{"sku": "A", "other": "y", "emit": emit}); reason(err) != "internal" {
			t.Fatalf("%s: %v", emit, err)
		}
	}
	if e.count("factory_agg_ops") != before || e.count("factory_outbox") != 1 {
		t.Fatal("a failed event wrote something")
	}
}

func TestRefsFaultSteps(t *testing.T) {
	e, c := setupRefs(t)
	// 读、参考、纯函数、写回、记录、outbox、请求编号: 7 个故障点
	steps := 0
	for k := 1; k < 20; k++ {
		ctx := txn.WithFault(ctxAt(1), k)
		rid := fmt.Sprintf("00000000-0000-4000-8000-%012d", 200+k)
		_, err := c.Run(ctx, e.tx, rid, "f", map[string]any{"sku": "A", "other": "y", "emit": "ok"})
		if err == nil {
			break
		}
		if txn.ReasonOf(err) != txn.Injected {
			t.Fatalf("k=%d: %v", k, err)
		}
		if e.count("factory_agg_ops") != 0 || e.count("factory_outbox") != 0 || e.count("factory_agg_requests") != 0 {
			t.Fatalf("k=%d wrote something", k)
		}
		steps = k
	}
	if steps != 7 {
		t.Fatalf("fault steps = %d, want 7", steps)
	}
}

func TestHandle(t *testing.T) {
	e, c := setupRefs(t)
	ctx := ctxAt(1)
	run := func(rid string, input map[string]any, key string) error {
		var herr error
		err := e.tx.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			herr = c.Handle(ctx, tx, rid, key, input)
			return herr
		})
		if herr != nil {
			return herr
		}
		return err
	}
	if err := run(rid1, map[string]any{"sku": "A", "other": "y"}, "h"); err != nil {
		t.Fatal(err)
	}
	// 同一个去重键再来 → 不再执行
	if err := run(rid1, map[string]any{"sku": "A", "other": "y"}, "h"); err != nil {
		t.Fatal(err)
	}
	if n, v, _ := e.state("h"); n != 5 || v != 1 {
		t.Fatalf("n=%d v=%d", n, v)
	}
	// 业务拒绝 → 确认(nil),记下
	if err := run(rid2, map[string]any{"sku": "Z", "other": "y"}, "h"); err != nil {
		t.Fatalf("rejection: %v", err)
	}
	// 同一个去重键、不同的内容 → 毒消息
	if err := run(rid1, map[string]any{"sku": "B", "other": "y"}, "h"); !consume.IsPoison(err) {
		t.Fatalf("reused: %v", err)
	}
	// 不存在 + 报错 → 毒消息
	var herr error
	_ = e.tx.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		herr = addExisting.Handle(ctx, tx, rid3, "nobody", map[string]any{"by": 1})
		return nil
	})
	if !consume.IsPoison(herr) {
		t.Fatalf("not found: %v", herr)
	}
}

func jsonEq(got []byte, want string) bool {
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return false
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
