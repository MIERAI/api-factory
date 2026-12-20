package ir

import (
	"sort"
	"strings"

	"github.com/MIERAI/api-factory/runtime/topology"
)

// Subscriber: 一个消息处理器(一个队列)。Queue = topology.HandlerQueueName(项目, 领域, 方法) = 去重的处理器名;
// Legacy = 旧规则的队列名 <项目>.<类型>(迁移: 新队列声明好以后解绑它,剩下的消息转到新队列)。
type Subscriber struct {
	API     *API
	Method  string // 处理器的方法(消息处理器 = API 的方法;状态机 = <机器>On<类型>)
	Type    string
	Kind    string // event / command
	Version int
	Queue   string
	Legacy  string
}

// Project: 项目名 = proto 包的第一段(envelope.source、队列名的前缀)。
func (a *API) Project() string { return strings.Split(a.ProtoPackage, ".")[0] }

// Subscriptions: 这个 API 的消息处理器(消息处理器 / 聚合的消息处理 = 一个;状态机 = 每个收到的类型一个)。
func (a *API) Subscriptions() []Subscriber {
	c := a.Command
	if c == nil {
		return nil
	}
	mk := func(method, typ, kind string, version int) Subscriber {
		return Subscriber{API: a, Method: method, Type: typ, Kind: kind, Version: version,
			Queue:  topology.HandlerQueueName(a.Project(), a.Domain, method),
			Legacy: topology.QueueName(a.Project(), typ)}
	}
	if c.IsMachine() && c.Machine != nil {
		var out []Subscriber
		for _, r := range c.Machine.Receives {
			out = append(out, mk(r.Method, r.Type, r.Kind, r.Version))
		}
		return out
	}
	if (c.IsHandler() || c.IsAggregate()) && c.Receive != nil {
		return []Subscriber{mk(a.Method, c.Receive.Type, c.Receive.Kind, c.Receive.Version)}
	}
	return nil
}

// HandlerQueue: 这个 API 收 typ 的处理器的队列名(= 去重的处理器名);不收 typ → ""。
func (a *API) HandlerQueue(typ string) string {
	for _, s := range a.Subscriptions() {
		if s.Type == typ {
			return s.Queue
		}
	}
	return ""
}

// Subscribers: 项目里收 typ 的全部处理器(按队列名排序;每个一个队列 = 发布订阅的扇出)。
func (p *Plan) Subscribers(typ string) []Subscriber {
	var out []Subscriber
	for i := range p.APIs {
		for _, s := range p.APIs[i].Subscriptions() {
			if s.Type == typ {
				out = append(out, s)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Queue < out[j].Queue })
	return out
}
