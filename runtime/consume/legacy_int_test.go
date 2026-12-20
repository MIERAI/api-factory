package consume_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/MIERAI/api-factory/runtime/consume"
	"github.com/MIERAI/api-factory/runtime/internal/itest"
	"github.com/MIERAI/api-factory/runtime/message"
	"github.com/MIERAI/api-factory/runtime/topology"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// legacyEnv: 旧部署留下的队列 <项目>.<类型>(绑在 factory.events 上,里面有没处理完的消息)+ 取代它的新队列。
type legacyEnv struct {
	*env
	legacy  string
	oldSpec topology.Spec
	newSpec topology.Spec
}

func setupLegacy(t *testing.T, handlers ...string) *legacyEnv {
	t.Helper()
	e := &legacyEnv{env: setup(t)}
	project := "rt-legacy-" + itest.Suffix()
	e.legacy = topology.QueueName(project, e.typ)
	sub := []topology.Subscription{{Kind: message.Event, Type: e.typ}}
	e.oldSpec = topology.Spec{Retry: fastRetry, Queues: []topology.Queue{{Name: e.legacy, Subscriptions: sub}}}
	e.newSpec = topology.Spec{Retry: fastRetry}
	for _, h := range handlers {
		e.newSpec.Queues = append(e.newSpec.Queues, topology.Queue{Name: topology.HandlerQueueName(project, h, "On"), Replaces: e.legacy, Subscriptions: sub})
	}
	if err := topology.Declare(e.ch, e.oldSpec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if ch, err := e.b.Channel(context.Background()); err == nil {
			_ = topology.Delete(ch, topology.Spec{Retry: fastRetry, Queues: append(e.oldSpec.Queues, e.newSpec.Queues...)})
			_ = ch.Close()
		}
	})
	return e
}

// publishEvent: 发到 factory.events(路由键 = 类型),和中继一样。
func (e *legacyEnv) publishEvent(m message.Envelope) {
	e.t.Helper()
	b, err := m.Encode()
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.ch.PublishWithContext(context.Background(), topology.DefaultExchanges.Events, e.typ, true, false, amqp.Publishing{
		ContentType: message.ContentType, DeliveryMode: amqp.Persistent, MessageId: m.ID, Type: e.typ, Body: b,
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *legacyEnv) depth(q string) int {
	e.t.Helper()
	n, err := consume.QueueDepth(context.Background(), e.b, q)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *legacyEnv) waitDepth(q string, want int) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if e.depth(q) == want {
			return
		}
	}
	e.t.Fatalf("%s: %d messages, want %d", q, e.depth(q), want)
}

func (e *legacyEnv) handlerConsumer(q, legacy string) *consume.Consumer {
	c := e.consumer(func(ctx context.Context, tx pgx.Tx, m message.Envelope) error {
		return effect(ctx, tx, q+"/"+m.Subject)
	})
	c.Queue, c.Legacy = q, legacy
	return c
}

func (e *legacyEnv) drain(ctx context.Context) {
	var to []string
	for _, q := range e.newSpec.Queues {
		to = append(to, q.Name)
	}
	l := &consume.LegacyDrain{From: e.legacy, To: to, Broker: e.b, Log: quiet}
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	e.t.Cleanup(func() {
		select {
		case err := <-done:
			if err != nil {
				e.t.Errorf("legacy drain: %v", err)
			}
		case <-time.After(10 * time.Second):
			e.t.Error("legacy drain did not stop")
		}
	})
}

// 迁移(两个处理器共用过一个旧队列): 新队列声明好 → 旧队列解绑(不删)→ 新的事件只进新队列;旧队列里剩下的
// 转到每个新队列 → 每个处理器每条各处理一次。
func TestLegacyQueueFanoutMigration(t *testing.T) {
	e := setupLegacy(t, "a", "b")
	ctx := context.Background()
	var left []message.Envelope
	for i := range 3 {
		m := e.envelope("left-" + string(rune('0'+i)))
		left = append(left, m)
		e.publishEvent(m)
	}
	e.waitDepth(e.legacy, 3)

	if err := topology.Ensure(ctx, e.b, e.newSpec); err != nil {
		t.Fatal(err)
	}
	if err := topology.Ensure(ctx, e.b, e.newSpec); err != nil { // 幂等: 第二次(旧队列已经解绑)也成功
		t.Fatal(err)
	}
	after := e.envelope("after")
	e.publishEvent(after)
	for _, q := range e.newSpec.Queues {
		e.waitDepth(q.Name, 1) // 解绑之后的事件只进新队列
	}
	if n := e.depth(e.legacy); n != 3 {
		t.Fatalf("legacy queue: %d messages after the unbind, want the 3 left (it must not be bound any more, nor deleted)", n)
	}

	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.drain(dctx)
	for _, q := range e.newSpec.Queues {
		run(t, e.handlerConsumer(q.Name, "")) // 两个处理器: 旧名字的去重记录分不清是谁的,不设 Legacy
	}
	e.waitDepth(e.legacy, 0)
	for end := time.Now().Add(10 * time.Second); e.processed() < 8 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	for _, q := range e.newSpec.Queues {
		for _, m := range append(left, after) {
			if n := e.effects(q.Name + "/" + m.Subject); n != 1 {
				t.Errorf("%s / %s: applied %d times, want 1", q.Name, m.Subject, n)
			}
		}
	}
	cancel()
}

// 迁移(只有一个处理器): 旧版本用旧名字记过的消息(提交了、没来得及 ack 就停了 → 还在旧队列里)转过来以后不再处理。
func TestLegacyDedupName(t *testing.T) {
	e := setupLegacy(t, "a")
	ctx := context.Background()
	done, todo := e.envelope("done"), e.envelope("todo")
	e.publishEvent(done)
	e.publishEvent(todo)
	e.waitDepth(e.legacy, 2)
	if err := txn.New(e.pool).InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO factory_processed_messages (handler, message_id, processed_at) VALUES ($1, $2::uuid, now())`, e.legacy, done.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := topology.Ensure(ctx, e.b, e.newSpec); err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.drain(dctx)
	q := e.newSpec.Queues[0].Name
	run(t, e.handlerConsumer(q, e.legacy))
	e.waitDepth(e.legacy, 0)
	for end := time.Now().Add(10 * time.Second); e.effects(q+"/todo") == 0 && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	e.waitDepth(q, 0)
	if n := e.effects(q + "/todo"); n != 1 {
		t.Errorf("todo: applied %d times, want 1", n)
	}
	if n := e.effects(q + "/done"); n != 0 {
		t.Errorf("done (recorded under the legacy name): applied %d times, want 0", n)
	}
	cancel()
}

// 没有旧队列(新部署): LegacyDrain 什么都不做,等停机。
func TestLegacyDrainNoLegacyQueue(t *testing.T) {
	b := itest.Broker(t)
	ctx, cancel := context.WithCancel(context.Background())
	l := &consume.LegacyDrain{From: "rt-legacy-none-" + itest.Suffix(), To: []string{"x"}, Broker: b, Log: quiet}
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("returned before shutdown: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
