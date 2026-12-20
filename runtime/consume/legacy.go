package consume

// 旧队列的迁移(队列名从 <项目>.<类型> 改成每个处理器一个 <项目>.<领域>.<处理器>):
//
//   新队列声明好 → topology 把旧队列从绑定上解绑(不删)→ 旧队列里剩下的消息(旧版本没处理完的、解绑之前进来的、
//   旧的重试队列到期回来的)由 LegacyDrain 逐条复制到每个新队列(publisher confirm 之后才 ack)。
//   同一条消息新旧两边都有一份时由去重挡住(新队列的处理器名不同: Consumer.Legacy)。
//
// 旧队列不存在 = 没有要迁移的,LegacyDrain 什么都不做。旧队列空了以后由人删(factory-runtime 不自动删;docs/design 的迁移说明)。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/MIERAI/api-factory/runtime/broker"
)

// LegacyDrain: 一个旧队列 → 取代它的新队列(同一个项目里收这种消息的全部处理器)。
type LegacyDrain struct {
	From    string   // 旧队列(topology.QueueName(项目, 类型))
	To      []string // 新队列(每个处理器一个)
	Broker  *broker.Conn
	WaitFor <-chan struct{} // 拓扑声明好了(新队列存在、旧队列解绑了)再开始
	Log     *slog.Logger
}

// Run: 旧队列存在就一直转(空了也留着订阅: 旧版本的副本在滚动更新时可能又绑上它);不存在 → 什么都不做,等停机。
// 连接断了 → 退避重试。ctx 结束 → 返回 nil。
func (l *LegacyDrain) Run(ctx context.Context) error {
	if l.Log == nil {
		l.Log = slog.Default()
	}
	if l.From == "" || len(l.To) == 0 || l.Broker == nil {
		return errors.New("consume: LegacyDrain needs From, To and Broker")
	}
	if l.WaitFor != nil {
		select {
		case <-l.WaitFor:
		case <-ctx.Done():
			return nil
		}
	}
	var backoff time.Duration
	for {
		started := time.Now()
		gone, err := l.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if gone { // 没有要迁移的: 闲着等停机(后台任务提前返回 = 服务器记警告)
			<-ctx.Done()
			return nil
		}
		if time.Since(started) > time.Minute {
			backoff = 0
		}
		backoff = min(max(backoff*2, time.Second), 30*time.Second)
		l.Log.Warn("legacy queue drain: session ended", "queue", l.From, "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
	}
}

// session: gone = 旧队列不存在(没有要迁移的 / 被人删了)。
func (l *LegacyDrain) session(ctx context.Context) (gone bool, err error) {
	probe, err := l.Broker.Channel(ctx)
	if err != nil {
		return false, err
	}
	q, err := probe.QueueDeclarePassive(l.From, true, false, false, false, nil)
	_ = probe.Close()
	if err != nil {
		var ae *amqp.Error
		if errors.As(err, &ae) && ae.Code == amqp.NotFound {
			return true, nil
		}
		return false, err
	}
	if q.Messages > 0 {
		l.Log.Warn("legacy queue: moving its messages to the new per-handler queues (delete it by hand once it stays empty)",
			"queue", l.From, "messages", q.Messages, "to", l.To)
	}
	ch, err := l.Broker.Channel(ctx)
	if err != nil {
		return false, err
	}
	defer ch.Close()
	if err := ch.Qos(16, 0, false); err != nil {
		return false, err
	}
	pch, err := l.Broker.ConfirmChannel(ctx)
	if err != nil {
		return false, err
	}
	defer pch.Close()
	pub := &publisher{ch: pch, returns: pch.NotifyReturn(make(chan amqp.Return, 4))}
	deliveries, err := ch.Consume(l.From, "", false, false, false, false, nil)
	if err != nil {
		return false, err
	}
	for {
		select {
		case <-ctx.Done():
			return false, nil
		case d, ok := <-deliveries:
			if !ok {
				return false, errors.New("delivery channel closed (connection lost, or the legacy queue was deleted)")
			}
			if err := l.forward(ctx, pub, d); err != nil {
				_ = d.Nack(false, true)
				return false, err
			}
			if err := d.Ack(false); err != nil {
				return false, err
			}
		}
	}
}

// forward: 一条消息复制到每个新队列(同一个 id、同样的 header 和 body;默认交换机 + 队列名,mandatory: 新队列必须在)。
func (l *LegacyDrain) forward(ctx context.Context, pub *publisher, d amqp.Delivery) error {
	for _, to := range l.To {
		if err := pub.copy(ctx, to, d, copyHeaders(d.Headers)); err != nil {
			return fmt.Errorf("forward %s → %s: %w", d.MessageId, to, err)
		}
	}
	return nil
}
