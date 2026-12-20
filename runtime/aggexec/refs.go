package aggexec

// R7-2: 参考(§3.4)、事件(outbox,R4 的契约)、在消息处理器的事务里执行(聚合消息处理)。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/consume"
	"github.com/MIERAI/api-factory/runtime/message"
	"github.com/MIERAI/api-factory/runtime/outbox"
)

// MaxRefs: 一个命令最多几个参考(§3.4)。
const MaxRefs = 4

// Ref: 一个参考。按键读(表的主键 / 唯一键,或者另一种聚合的键 + 它的视图函数),不加锁(读到的是提交过的快照)。
type Ref struct {
	Name string
	// Missing: 找不到时。"" = 空(纯函数收到 null);否则 = 原因码(业务拒绝,纯函数不执行)
	Missing string
	load    func(ctx context.Context, q Querier, in map[string]any, env aggregate.Env) (json.RawMessage, error)
	view    func(state []byte, schema int, env aggregate.Env) (json.RawMessage, error) // 聚合的参考: 状态 → 视图(测试入口用)
}

// TableRef: 表的一行(to_jsonb: 列名 → 值;numeric 是 JSON 的数,规则包用整数 / json.Number 接)。
// cols[i] = inputs[i](输入名)的值。
func TableRef(name, table string, cols, inputs []string, missing string) Ref {
	var where []string
	for i, c := range cols {
		where = append(where, fmt.Sprintf("%s = $%d", ident(c), i+1))
	}
	q := "SELECT to_jsonb(t)::text FROM " + ident(table) + " t WHERE " + strings.Join(where, " AND ")
	return Ref{Name: name, Missing: missing, load: func(ctx context.Context, db Querier, in map[string]any, _ aggregate.Env) (json.RawMessage, error) {
		args := make([]any, len(inputs))
		for i, n := range inputs {
			args[i] = in[n]
		}
		var row string
		err := db.QueryRow(ctx, q, args...).Scan(&row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("ref %s: %w", name, err)
		}
		return json.RawMessage(row), nil
	}}
}

// AggregateRef: 另一种聚合的一份(按键,不加锁)→ 它的视图函数。input = 键的输入名。
func AggregateRef[S, V any](name string, agg *Aggregate[S], view func(S, aggregate.Env) V, input, missing string) Ref {
	toView := func(state []byte, schema int, env aggregate.Env) (json.RawMessage, error) {
		if schema == 0 {
			schema = agg.Schema
		}
		s, err := agg.decode(state, schema)
		if err != nil {
			return nil, internal(name, "referenced aggregate cannot be read", err)
		}
		v, p := callView(func(s S, env aggregate.Env) any { return view(s, env) }, s, env)
		if p != nil {
			return nil, internal(name, "the referenced view panicked", fmt.Errorf("panic: %v", p))
		}
		return json.Marshal(v)
	}
	return Ref{Name: name, Missing: missing, view: toView, load: func(ctx context.Context, db Querier, in map[string]any, env aggregate.Env) (json.RawMessage, error) {
		var state []byte
		var version int64
		var schema int
		err := db.QueryRow(ctx, ReadSQL(agg.Name, agg.KeyColumn), in[input]).Scan(&state, &version, &schema)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("ref %s: %w", name, err)
		}
		return toView(state, schema, env)
	}}
}

// loadRefs: 全部参考 → {名字: 值 | null}(键排好序)。找不到 + 原因码 → missing(业务拒绝)。
func loadRefs(ctx context.Context, q Querier, refs []Ref, in []byte, env aggregate.Env) (json.RawMessage, error, error) {
	if len(refs) == 0 {
		return nil, nil, nil
	}
	var input map[string]any
	dec := json.NewDecoder(strings.NewReader(string(in)))
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil {
		return nil, nil, err
	}
	for k, v := range input { // 参数: JSON 的数 → 整数(键的列是整数 / 文本)
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				input[k] = i
			}
		}
	}
	out := map[string]json.RawMessage{}
	var missing error
	for _, r := range refs {
		v, err := r.load(ctx, q, input, env)
		if err != nil {
			return nil, nil, err
		}
		if v == nil {
			if r.Missing != "" && missing == nil {
				missing = aggregate.Reject(r.Missing, "reference "+r.Name+" not found")
			}
			v = json.RawMessage("null")
		}
		out[r.Name] = v
	}
	b, err := json.Marshal(out)
	return b, missing, err
}

// fn: 这个命令的纯函数(有参考时把 refs 带进去)。
func (c *Command[S, I, R]) fn(refs json.RawMessage) func(S, I, aggregate.Env) (S, R, []aggregate.Event, error) {
	if c.RefsFn == nil {
		return c.Fn
	}
	return func(s S, in I, env aggregate.Env) (S, R, []aggregate.Event, error) { return c.RefsFn(s, in, refs, env) }
}

// NewCommandRefs: 有参考的命令(F = 规则包里的参考类型;refs 的 JSON 严格地解到 F,解不开 = INTERNAL)。
func NewCommandRefs[S, I, F, R any](api string, agg *Aggregate[S], fn func(S, I, F, aggregate.Env) (S, R, []aggregate.Event, error), create bool, view func(S, aggregate.Env) any, refs []Ref) *Command[S, I, R] {
	c := &Command[S, I, R]{API: api, Aggregate: agg, Create: create, View: view, Refs: refs}
	c.RefsFn = func(s S, in I, raw json.RawMessage, env aggregate.Env) (S, R, []aggregate.Event, error) {
		var f F // 不严格: 表的参考 = 整行(规则包的类型只写用到的列)
		if err := json.Unmarshal(raw, &f); err != nil {
			panic(fmt.Sprintf("refs do not match the rule's refs type: %v", err)) // 规则包的类型和设计稿不一致 = bug → INTERNAL
		}
		return fn(s, in, f, env)
	}
	Register(api, c)
	return c
}

// WithEmits: 设置 发出(生成的代码: 契约 + outbox 的 Writer)。
func (c *Command[S, I, R]) WithEmits(w *outbox.Writer, emits map[string]Emit) *Command[S, I, R] {
	c.Outbox, c.Emits = w, emits
	return c
}

// Emit: 一种可以发出的事件(R4 的契约)。
type Emit struct {
	Kind    message.Kind
	Version int
	Subject string // 契约的主体字段
	Fields  []Field
}

// Field: 契约的一个字段(Type: string / integer / int64 / boolean / array / object)。
// int64 = protojson 的 64 位整数: 十进制数字的字符串(规则包的字段写 `json:",string"`)。
type Field struct {
	Name     string
	Type     string
	Required bool
}

// eventJSON: 操作记录 / 测试入口里的事件。
type eventJSON struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// messages: 纯函数的事件 → outbox 的消息(类型没声明、数据违反契约 = 规则的 bug)。返回操作记录用的 JSON。
func (c *Command[S, I, R]) messages(events []aggregate.Event) ([]outbox.Message, json.RawMessage, error) {
	if len(events) == 0 {
		return nil, nil, nil
	}
	var msgs []outbox.Message
	var recs []eventJSON
	for _, e := range events {
		spec, ok := c.Emits[e.Type]
		if !ok || c.Outbox == nil {
			return nil, nil, fmt.Errorf("event %s is not declared in 发出", e.Type)
		}
		data, err := json.Marshal(e.Payload)
		if err != nil {
			return nil, nil, fmt.Errorf("event %s: %w", e.Type, err)
		}
		subject, err := spec.check(data)
		if err != nil {
			return nil, nil, fmt.Errorf("event %s: %w", e.Type, err)
		}
		msgs = append(msgs, outbox.Message{Kind: spec.Kind, Type: e.Type, Version: spec.Version, Subject: subject, Data: json.RawMessage(data)})
		recs = append(recs, eventJSON{Type: e.Type, Data: data})
	}
	b, err := json.Marshal(recs)
	return msgs, b, err
}

// check: 数据满足契约(对象;必填的字段有;没有契约以外的字段;JSON 的类型对)。返回主体字段的值。
func (e Emit) check(data []byte) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return "", fmt.Errorf("data is not a JSON object")
	}
	known := map[string]Field{}
	for _, f := range e.Fields {
		known[f.Name] = f
		v, ok := obj[f.Name]
		if !ok || string(v) == "null" {
			if f.Required {
				return "", fmt.Errorf("missing required field %s", f.Name)
			}
			continue
		}
		if f.Type == "int64" {
			var x string
			if json.Unmarshal(v, &x) != nil || !isDecimal(x) {
				return "", fmt.Errorf("field %s: %s, the contract says a 64-bit integer as a decimal string (json:\",string\")", f.Name, v)
			}
			continue
		}
		if t := jsonType(v); t != f.Type {
			return "", fmt.Errorf("field %s: %s, the contract says %s", f.Name, t, f.Type)
		}
	}
	var extra []string
	for k := range obj {
		if _, ok := known[k]; !ok {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return "", fmt.Errorf("fields not in the contract: %s", strings.Join(extra, ", "))
	}
	var subject string
	if v, ok := obj[e.Subject]; ok {
		var x any
		_ = json.Unmarshal(v, &x)
		if s, ok := x.(string); ok {
			subject = s
		} else {
			subject = strings.TrimSpace(string(v))
		}
	}
	return subject, nil
}

func isDecimal(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" || len(s) > 19 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func jsonType(v json.RawMessage) string {
	s := strings.TrimSpace(string(v))
	switch {
	case s == "true" || s == "false":
		return "boolean"
	case strings.HasPrefix(s, `"`):
		return "string"
	case strings.HasPrefix(s, "["):
		return "array"
	case strings.HasPrefix(s, "{"):
		return "object"
	case strings.ContainsAny(s, ".eE"):
		return "number"
	}
	return "integer"
}

// ---------------------------------------------------------------------------
// 聚合消息处理(§6.3): 在消息处理器的事务里执行(R4 的去重、重试不变)
// ---------------------------------------------------------------------------

// MessageRequestID: 聚合消息处理的请求编号 = (API, 去重字段的值) 的 UUID 化(同一个值 → 同一个编号;SHA-256 的前 16 字节,版本位 8)。
func MessageRequestID(api string, dedup any) string {
	h := sha256.Sum256([]byte(api + "\x00" + fmt.Sprint(dedup)))
	b := h[:16]
	b[6] = b[6]&0x0f | 0x80
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// txExecutor: 已经开始的事务(消息处理器的)当成 Executor: 不重试(序列化失败 / 新建冲突 → 处理器的重试)。
type txExecutor struct{ tx pgx.Tx }

func (t txExecutor) InTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return fn(ctx, t.tx)
}

// Handle: 消息处理器里执行一次聚合命令(requestID = 去重键,例: 消息的 gift_id 或者 envelope 的 id)。
// 业务拒绝 / STATE_TOO_LARGE → 记下(请求编号)、确认消息,业务结果 = "rejected:<原因码>";聚合不存在(不存在时: 报错)→ 毒消息;
// 规则的 bug(INTERNAL)→ 暂时性错误(重试,用完进 DLQ)。
func (c *Command[S, I, R]) Handle(ctx context.Context, tx pgx.Tx, requestID string, key any, input map[string]any) error {
	_, err := c.Run(ctx, txExecutor{tx}, requestID, key, input)
	var e *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e) && e.Code == connect.CodeFailedPrecondition && e.Reason != ReasonRequestIDReused:
		consume.Business(ctx, "rejected:"+e.Reason)
		return nil
	case errors.As(err, &e) && (e.Code == connect.CodeNotFound || e.Code == connect.CodeInvalidArgument || e.Reason == ReasonRequestIDReused):
		return consume.Poison(err)
	}
	return err
}

// WithPrepare: 预处理(G6,敏感的输入)。fn = 规则包的纯函数: 原样的输入 P + 参考 F + 环境 → 交给命令的纯函数的输入 I。
// sensitive = 敏感的输入名(不参与请求编号的比较)。原样的输入只在内存里: 操作记录、请求编号表、重放用 I。
func WithPrepare[S, I, R, P, F any](c *Command[S, I, R], fn func(P, F, aggregate.Env) I, sensitive ...string) *Command[S, I, R] {
	c.Sensitive = sensitive
	c.Prepare = func(raw, refs json.RawMessage, env aggregate.Env) (json.RawMessage, error) {
		var p P
		if err := strictUnmarshal(raw, &p); err != nil {
			return nil, errors.New("input does not match the prepare function's input type (details omitted: sensitive inputs)")
		}
		var f F
		if len(refs) > 0 {
			if err := json.Unmarshal(refs, &f); err != nil { // 不严格: 表的参考 = 整行
				return nil, fmt.Errorf("refs do not match the prepare function's refs type: %w", err)
			}
		}
		i, x := callPrepare(fn, p, f, env)
		if x != nil {
			return nil, fmt.Errorf("the prepare function panicked") // 不带 panic 的值(可能是敏感的输入)
		}
		return json.Marshal(i)
	}
	return c
}

// WithPrepareNoRefs: 没有参考的命令的预处理(fn = 原样的输入 + 环境 → 命令的输入)。
func WithPrepareNoRefs[S, I, R, P any](c *Command[S, I, R], fn func(P, aggregate.Env) I, sensitive ...string) *Command[S, I, R] {
	return WithPrepare(c, func(p P, _ struct{}, env aggregate.Env) I { return fn(p, env) }, sensitive...)
}

func callPrepare[P, F, I any](fn func(P, F, aggregate.Env) I, p P, f F, env aggregate.Env) (i I, x any) {
	defer func() {
		if r := recover(); r != nil {
			x = r
			countPanic()
		}
	}()
	return fn(p, f, env), nil
}
