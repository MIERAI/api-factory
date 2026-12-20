// Package aggexec 是聚合命令的执行器(R7, docs/design/r7-aggregates.md §3、§8):
// 按键读出一份聚合 → 调用人写的纯函数 → 写回。读、锁、写回、版本、防重复提交、操作记录、错误映射都在这里;
// 生成的 handler 只把请求变成「请求编号 + 键 + 输入」交给 Command.Run,把结果变成响应。
//
// 一次聚合命令(§3.2,实现的顺序见 Command.once):
//
//  1. SELECT … FOR UPDATE 锁住这份聚合(⚖️ A1;不存在 → 按声明新建或 NOT_FOUND)
//  2. 请求编号处理过了?(锁之后查: 同一个请求编号同时到达时,后来的那个等锁,之后看得见前一个提交的记录)
//     输入相同 → 原样返回存下来的响应;不同 → FAILED_PRECONDITION REQUEST_ID_REUSED
//  3. 结构版本比当前旧 → 迁移函数;比当前新 → INTERNAL(旧的程序读到了新的状态)
//  4. 纯函数(panic 被接住 → INTERNAL;返回业务拒绝 → FAILED_PRECONDITION + 原因码)
//  5. 新状态超过大小上限 → FAILED_PRECONDITION STATE_TOO_LARGE
//  6. 写回(version + 1)、操作记录、记下请求编号和响应;提交
//
// 业务拒绝和 STATE_TOO_LARGE 也记下请求编号(同一个请求再来,得到同一个错误;§3.2 第 8 步),状态不写。
// NOT_FOUND、INVALID_ARGUMENT、REQUEST_ID_REUSED、INTERNAL 不记(没有执行,或者执行失败: 重发会再执行一次)。
//
// 事务在 txn.Executor.InTx 里(READ COMMITTED;序列化失败 / 死锁的有限重试;故障注入的计数)。
// 新建的聚合两个请求同时插入(主键冲突)或者同一个请求编号同时记录 → 整个事务重来(最多 maxCreateRace 次),
// 第二次看得见前一个提交的行。
package aggexec

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/clock"
	"github.com/MIERAI/api-factory/runtime/outbox"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// 平台的原因码(FAILED_PRECONDITION;设计稿里的原因码不能和它们重名)。
const (
	ReasonRequestIDReused = "REQUEST_ID_REUSED"
	ReasonStateTooLarge   = "STATE_TOO_LARGE"
)

// Aggregate: 一种聚合的声明(生成的代码每种一个)。S = 状态的类型(规则包里的普通结构体)。
type Aggregate[S any] struct {
	Name      string // 聚合名(= 表名;操作记录、请求编号表里的 aggregate 列)
	KeyColumn string // 键的列
	Schema    int    // 当前的结构版本(≥ 1)
	// New: 不存在时新建用的初始状态。Migrate: 旧的结构版本 → 当前的状态(nil = 只有过版本 1)
	New      func(env aggregate.Env) S
	Migrate  func(from int, old []byte) (S, error)
	MaxBytes int      // 状态(JSON)的大小上限
	Reasons  []string // 设计稿声明的原因码(纯函数返回别的原因码 = 规则的 bug → INTERNAL)
	Location *time.Location
	Rules    string // 规则包的导入路径(操作记录里的规则版本: RulesVersion)
}

// Command: 一个聚合命令(生成的代码每个 API 一个)。I = 输入、R = 结果(规则包里的类型)。
type Command[S, I, R any] struct {
	API       string // API 名(操作记录、请求编号表、指标)
	Aggregate *Aggregate[S]
	Fn        func(s S, in I, env aggregate.Env) (S, R, []aggregate.Event, error)
	Create    bool                             // 不存在时: 新建(否则 NOT_FOUND)
	View      func(s S, env aggregate.Env) any // 响应里的「命令之后的视图」(nil = 不带)

	// R7-2
	// Refs: 参考(§3.4): 锁之后、纯函数之前按键读(不加锁),{名字: 值 | null} 交给 RefsFn 的第 3 个参数并写进操作记录。
	Refs []Ref
	// RefsFn: 有参考的纯函数(NewCommandRefs 设置;refs = JSON,严格地解到规则包的参考类型)。设置了就不用 Fn。
	RefsFn func(s S, in I, refs json.RawMessage, env aggregate.Env) (S, R, []aggregate.Event, error)
	// Emits: 设计稿的 发出(类型 → 契约)。纯函数返回的事件必须在这里,数据必须满足契约;和写回同一个事务进 outbox。
	Emits  map[string]Emit
	Outbox *outbox.Writer

	// G6(敏感的输入): Prepare = 预处理(WithPrepare 设置)。请求的输入(原样)+ 参考 → 交给纯函数的输入;
	// 操作记录、请求编号表、重放只用预处理之后的输入,原样的输入不落库、不进日志。
	// Sensitive = 敏感的输入名: 不参与请求编号的比较(同一个编号只是敏感的值不同 = 同一个请求)。
	Prepare   func(raw, refs json.RawMessage, env aggregate.Env) (json.RawMessage, error)
	Sensitive []string
}

// Outcome: 执行成功的响应(和重复的请求拿到的一样)。Result / View 是 JSON(规则包的类型序列化之后)。
type Outcome struct {
	Version  int64
	Result   json.RawMessage
	View     json.RawMessage
	Replayed bool // 这个请求编号以前处理过: 返回的是存下来的响应(没有再执行)
}

// Error: 聚合命令的失败(ConnectError 变成 Connect 的错误)。Reason = FAILED_PRECONDITION 的原因码。
type Error struct {
	Code   connect.Code
	Reason string
	Msg    string // 给调用方看的消息
	Err    error  // 内部的原因(只进日志)
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *Error) Unwrap() error { return e.Err }

// ConnectError: 执行器的错误 → Connect 的错误(§3.5)。domain = google.rpc.ErrorInfo 的 domain(proto 包名)。
// 不是 *Error(连接断开、超时 …)原样返回,平台的拦截器转成 UNAVAILABLE / INTERNAL。
func ConnectError(err error, domain string) error {
	var e *Error
	if !errors.As(err, &e) {
		var te *txn.Error
		if errors.As(err, &te) {
			switch te.Reason {
			case txn.Retry: // 序列化失败 / 死锁,重试之后仍然失败
				return connect.NewError(connect.CodeAborted, errors.New(te.Msg))
			case txn.Injected: // 测试的故障注入
				return connect.NewError(connect.CodeInternal, errors.New(te.Msg))
			}
		}
		return err
	}
	ce := connect.NewError(e.Code, errors.New(e.Msg))
	if e.Reason != "" {
		if d, derr := errorInfo(e.Reason, domain); derr == nil {
			ce.AddDetail(d)
		}
	}
	return ce
}

// internal: 规则的 bug / 存储的状态解不开。调用方只看到固定的消息,细节进日志和指标。
func internal(api, what string, err error) *Error {
	return &Error{Code: connect.CodeInternal, Msg: "aggregate " + api + ": " + what, Err: err}
}

func rejected(reason, msg string) *Error {
	m := reason
	if msg != "" {
		m += ": " + msg
	}
	return &Error{Code: connect.CodeFailedPrecondition, Reason: reason, Msg: m}
}

// maxCreateRace: 新建的聚合 / 请求编号的主键冲突时,整个事务最多执行几次。
const maxCreateRace = 4

var errCreateRace = errors.New("aggregate: concurrent create")

// Executor: 执行命令要的东西(txn.Executor 满足)。
type Executor interface {
	InTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error
}

// Run: 执行一次聚合命令。requestID = 客户端生成的请求编号(UUID);key = 聚合的键(文本 / 整数 / UUID 的文本);
// input = 输入(设计稿的输入名 → 值;JSON 化之后交给纯函数,同样的 JSON 写进操作记录)。
func (c *Command[S, I, R]) Run(ctx context.Context, x Executor, requestID string, key any, input map[string]any) (*Outcome, error) {
	start := time.Now()
	out, err := c.run(ctx, x, requestID, key, input)
	observeCommand(c.API, out, err, time.Since(start))
	var e *Error
	if err != nil && errors.As(err, &e) && e.Code == connect.CodeInternal {
		slog.ErrorContext(ctx, "aggregate command failed", "api", c.API, "aggregate", c.Aggregate.Name, "err", err)
	}
	return out, err
}

func (c *Command[S, I, R]) run(ctx context.Context, x Executor, requestID string, key any, input map[string]any) (*Outcome, error) {
	a := c.Aggregate
	if requestID == "" {
		return nil, &Error{Code: connect.CodeInvalidArgument, Msg: "request_id is required"}
	}
	if s, ok := key.(string); ok && s == "" {
		return nil, &Error{Code: connect.CodeInvalidArgument, Msg: "aggregate key is empty"}
	}
	in, err := json.Marshal(input) // map 的键排好序: 同一个输入 → 同一串字节
	if err != nil {
		return nil, &Error{Code: connect.CodeInvalidArgument, Msg: "input: " + err.Error()}
	}
	env, err := envOf(ctx, a.Location)
	if err != nil {
		return nil, err
	}
	keyText := fmt.Sprint(key)
	digest := inputDigest(c.API, c.digestable(input, in))
	var out *Outcome
	var fail error // 执行了、记下了请求编号的失败(业务拒绝、STATE_TOO_LARGE)或者重复的请求存下来的失败
	for attempt := 1; ; attempt++ {
		err = x.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var e error
			out, fail, e = c.once(ctx, tx, requestID, key, keyText, in, digest, env)
			return e
		})
		if _, shared := x.(txExecutor); errors.Is(err, errCreateRace) && attempt < maxCreateRace && !shared { // 消息处理器的事务: 不能重来(处理器重试)
			continue
		}
		break
	}
	if errors.Is(err, errCreateRace) {
		return nil, &Error{Code: connect.CodeAborted, Msg: "concurrent create: retry the request", Err: err}
	}
	if err != nil {
		return nil, err
	}
	if fail != nil {
		return nil, fail
	}
	return out, nil
}

// once: 一次尝试(在事务里)。返回 (成功的响应, 要提交的失败, 要回滚的错误)。
func (c *Command[S, I, R]) once(ctx context.Context, tx pgx.Tx, requestID string, key any, keyText string, in []byte, digest string, env aggregate.Env) (*Outcome, error, error) {
	a := c.Aggregate
	cur, err := lockRow(ctx, tx, a.Name, a.KeyColumn, key)
	if err != nil {
		return nil, nil, err
	}
	if err := txn.AfterWrite(ctx, a.Name+" (read)"); err != nil { // 故障注入: 读之后
		return nil, nil, err
	}
	// 防重复提交: 锁之后查(同一个请求编号同时到达 → 后来的等锁,之后看得见前一个的记录)
	prev, err := findRequest(ctx, tx, a.Name, keyText, requestID)
	if err != nil {
		return nil, nil, err
	}
	if prev != nil {
		if prev.digest != digest {
			return nil, nil, rejected(ReasonRequestIDReused, "this request_id was used with a different input")
		}
		o, f := prev.outcome()
		return o, f, nil
	}
	if cur == nil && !c.Create {
		return nil, nil, &Error{Code: connect.CodeNotFound, Msg: fmt.Sprintf("%s not found: %s", a.Name, keyText)}
	}
	var s S
	if cur == nil {
		s = a.New(env)
	} else if s, err = a.decode(cur.state, cur.schema); err != nil {
		return nil, nil, internal(c.API, "stored state cannot be read", err)
	}
	refs, missing, err := loadRefs(ctx, tx, c.Refs, in, env)
	if err != nil {
		return nil, nil, err
	}
	if len(c.Refs) > 0 {
		if err := txn.AfterWrite(ctx, a.Name+" (refs)"); err != nil { // 故障注入: 读参考之后
			return nil, nil, err
		}
	}
	if c.Prepare != nil && missing == nil { // G6: 预处理(原样的输入从这里起不再用: 操作记录存预处理之后的)
		if in, err = c.Prepare(in, refs, env); err != nil {
			return nil, nil, internal(c.API, "prepare failed", err)
		}
	}
	var i I
	if c.Prepare == nil || missing == nil { // 有预处理、参考找不到: 业务拒绝(纯函数不执行),原样的输入不解
		if err := strictUnmarshal(in, &i); err != nil {
			return nil, nil, internal(c.API, "input does not match the rule's input type", c.redact(err))
		}
	}
	t0 := time.Now()
	var ns S
	var r R
	var events []aggregate.Event
	var ferr error
	var p any
	if missing != nil { // 参考找不到 + 找不到时: 报错 原因码 → 业务拒绝(纯函数不执行)
		ferr = missing
	} else {
		ns, r, events, ferr, p = call(c.fn(refs), s, i, env)
	}
	observeFn(c.API, time.Since(t0))
	if p != nil {
		return nil, nil, internal(c.API, "the rule panicked", fmt.Errorf("panic: %v", p))
	}
	if err := txn.AfterWrite(ctx, a.Name+" (rule)"); err != nil { // 故障注入: 纯函数之后
		return nil, nil, err
	}
	record := func(f *Error) error { // 失败也记下请求编号(同一个请求再来,得到同一个错误)
		b, err := json.Marshal(storedResponse{Error: &storedError{Code: f.Code.String(), Reason: f.Reason, Message: f.Msg}})
		if err != nil {
			return err
		}
		if err := insertRequest(ctx, tx, a.Name, keyText, requestID, c.API, digest, b, env.Now); err != nil {
			return err
		}
		return txn.AfterWrite(ctx, "factory_agg_requests") // 故障注入: 记下请求编号之后
	}
	if ferr != nil {
		rj, ok := aggregate.AsRejection(ferr)
		if !ok {
			return nil, nil, internal(c.API, "the rule returned an error that is not aggregate.Reject", ferr)
		}
		if !contains(a.Reasons, rj.Code) {
			return nil, nil, internal(c.API, "the rule rejected with an undeclared reason code "+strconv.Quote(rj.Code), ferr)
		}
		f := rejected(rj.Code, rj.Message)
		if err := record(f); err != nil {
			return nil, nil, err
		}
		return nil, f, nil
	}
	msgs, eventsJSON, err := c.messages(events)
	if err != nil {
		return nil, nil, internal(c.API, "events", err)
	}
	stateJSON, err := json.Marshal(ns)
	if err != nil {
		return nil, nil, internal(c.API, "new state cannot be encoded", err)
	}
	observeSize(a.Name, len(stateJSON))
	if a.MaxBytes > 0 && len(stateJSON) > a.MaxBytes {
		f := rejected(ReasonStateTooLarge, fmt.Sprintf("the new state is %d bytes, the limit is %d", len(stateJSON), a.MaxBytes))
		if err := record(f); err != nil {
			return nil, nil, err
		}
		return nil, f, nil
	}
	resultJSON, err := json.Marshal(r)
	if err != nil {
		return nil, nil, internal(c.API, "result cannot be encoded", err)
	}
	var viewJSON json.RawMessage
	if c.View != nil {
		v, p := callView(c.View, ns, env)
		if p != nil {
			return nil, nil, internal(c.API, "the view panicked", fmt.Errorf("panic: %v", p))
		}
		if viewJSON, err = json.Marshal(v); err != nil {
			return nil, nil, internal(c.API, "view cannot be encoded", err)
		}
	}
	version := int64(1)
	if cur == nil {
		err = insertRow(ctx, tx, a.Name, a.KeyColumn, key, stateJSON, a.Schema, env.Now)
	} else {
		version = cur.version + 1
		err = updateRow(ctx, tx, a.Name, a.KeyColumn, key, stateJSON, a.Schema, env.Now, cur.version)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := txn.AfterWrite(ctx, a.Name); err != nil { // 故障注入: 写回之后
		return nil, nil, err
	}
	respJSON, err := json.Marshal(storedResponse{Version: version, Result: resultJSON, View: viewJSON})
	if err != nil {
		return nil, nil, err
	}
	op := opRecord{
		Aggregate: a.Name, Key: keyText, Version: version, API: c.API, RequestID: requestID, Input: in,
		Seed: env.Seed, Now: env.Now, Actor: env.Actor, RulesVersion: RulesVersion(a.Rules), Schema: a.Schema,
		StateDigest: sha(stateJSON), ResponseDigest: sha(respJSON), Refs: refs, Events: eventsJSON,
	}
	if version == 1 || version%SnapshotEvery == 0 {
		op.Snapshot = stateJSON
	}
	if err := insertOp(ctx, tx, op); err != nil {
		return nil, nil, err
	}
	if err := txn.AfterWrite(ctx, "factory_agg_ops"); err != nil { // 故障注入: 操作记录之后
		return nil, nil, err
	}
	if len(msgs) > 0 { // 事件进 outbox(每一行计入故障注入: outbox 之后失败 → 什么都没有)
		if _, err := c.Outbox.Write(ctx, tx, msgs...); err != nil {
			return nil, nil, err
		}
	}
	if err := insertRequest(ctx, tx, a.Name, keyText, requestID, c.API, digest, respJSON, env.Now); err != nil {
		return nil, nil, err
	}
	if err := txn.AfterWrite(ctx, "factory_agg_requests"); err != nil { // 故障注入: 记下请求编号之后
		return nil, nil, err
	}
	return &Outcome{Version: version, Result: resultJSON, View: viewJSON}, nil, nil
}

// SnapshotEvery: 操作记录每隔多少个版本存一份完整的新状态(版本 1 也存)。重放(§6.4)从最近的一份开始。
const SnapshotEvery = 64

// decode: 存下来的状态(JSON)→ S。结构版本比当前旧 → 迁移;比当前新 → 错误。
// 严格: 状态里有规则的类型不认识的字段 = 错误(规则改了结构却没有升结构版本,悄悄丢字段比报错更糟)。
func (a *Aggregate[S]) decode(state []byte, schema int) (S, error) {
	var s S
	switch {
	case schema == a.Schema:
		return s, strictUnmarshal(state, &s)
	case schema > a.Schema:
		return s, fmt.Errorf("stored schema %d is newer than this program's %d", schema, a.Schema)
	case a.Migrate == nil:
		return s, fmt.Errorf("stored schema %d, current %d, and no migration", schema, a.Schema)
	}
	return callMigrate(a.Migrate, schema, state)
}

func strictUnmarshal(b []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func call[S, I, R any](fn func(S, I, aggregate.Env) (S, R, []aggregate.Event, error), s S, in I, env aggregate.Env) (ns S, r R, ev []aggregate.Event, err error, p any) {
	defer func() {
		if x := recover(); x != nil {
			p = x
			countPanic()
		}
	}()
	ns, r, ev, err = fn(s, in, env)
	return
}

func callView[S any](fn func(S, aggregate.Env) any, s S, env aggregate.Env) (v any, p any) {
	defer func() {
		if x := recover(); x != nil {
			p = x
			countPanic()
		}
	}()
	return fn(s, env), nil
}

func callMigrate[S any](fn func(int, []byte) (S, error), from int, old []byte) (s S, err error) {
	defer func() {
		if x := recover(); x != nil {
			err = fmt.Errorf("migration panicked: %v", x)
			countPanic()
		}
	}()
	return fn(from, old)
}

// envOf: 这个请求的环境(现在 = 请求开始的时刻,领域时区;种子;登录者)。
func envOf(ctx context.Context, loc *time.Location) (aggregate.Env, error) {
	// 微秒: 操作记录的 now 是 timestamptz(微秒),重放(§6.4)用记录里的值,纯函数看到的必须是同一个时刻
	now := clock.Now(ctx).Truncate(time.Microsecond)
	now = inZone(now, loc)
	seed, err := seedOf(ctx)
	if err != nil {
		return aggregate.Env{}, err
	}
	return aggregate.Env{Now: now, Seed: seed, Actor: actor.From(ctx)}, nil
}

func seedOf(ctx context.Context) (uint64, error) {
	if s, ok := ctx.Value(seedKey{}).(uint64); ok {
		return s, nil
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b[:]), nil
}

// inZone: 现在 → 领域时区(nil = UTC)。不能用进程的本地时区: 同一个请求在别的机器上重放(§6.4)要得到同一个 Env.Now。
func inZone(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		return t.UTC()
	}
	return t.In(loc)
}

// digestable: 参与请求编号比较的输入(去掉敏感的输入;没有敏感的 = 原样的 JSON)。
func (c *Command[S, I, R]) digestable(input map[string]any, in []byte) []byte {
	if len(c.Sensitive) == 0 {
		return in
	}
	rest := make(map[string]any, len(input))
	for k, v := range input {
		if !contains(c.Sensitive, k) {
			rest[k] = v
		}
	}
	b, err := json.Marshal(rest)
	if err != nil {
		return in
	}
	return b
}

// redact: 有敏感的输入时,解码的错误不带值(JSON 的错误消息里有数字的原样;日志里不能出现敏感的值)。
func (c *Command[S, I, R]) redact(err error) error {
	if len(c.Sensitive) == 0 || err == nil {
		return err
	}
	return errors.New("input cannot be decoded (details omitted: the command has sensitive inputs)")
}

func inputDigest(api string, in []byte) string {
	h := sha256.New()
	h.Write([]byte(api))
	h.Write([]byte{0})
	h.Write(in)
	return hex.EncodeToString(h.Sum(nil))
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 存下来的响应(factory_agg_requests.response)
// ---------------------------------------------------------------------------

type storedResponse struct {
	Version int64           `json:"version,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	View    json.RawMessage `json:"view,omitempty"`
	Error   *storedError    `json:"error,omitempty"`
}

type storedError = StoredError

// StoredError: 存下来的失败(业务拒绝 / STATE_TOO_LARGE)。
type StoredError struct {
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

type prevRequest struct {
	digest string
	resp   storedResponse
}

func (p *prevRequest) outcome() (*Outcome, error) {
	if e := p.resp.Error; e != nil {
		var code connect.Code
		if err := code.UnmarshalText([]byte(e.Code)); err != nil {
			code = connect.CodeFailedPrecondition
		}
		return nil, &Error{Code: code, Reason: e.Reason, Msg: e.Message}
	}
	return &Outcome{Version: p.resp.Version, Result: p.resp.Result, View: p.resp.View, Replayed: true}, nil
}

// ---------------------------------------------------------------------------
// SQL(标识符加引号,值一律是参数)
// ---------------------------------------------------------------------------

type row struct {
	state   []byte
	version int64
	schema  int
}

func ident(s string) string { return pgx.Identifier{s}.Sanitize() }

// LockSQL / ReadSQL: 锁住 / 读一份聚合(perf 的 EXPLAIN 和验收用同一份文字)。
func LockSQL(table, keyCol string) string { return ReadSQL(table, keyCol) + " FOR UPDATE" }

func ReadSQL(table, keyCol string) string {
	return "SELECT state, version, schema FROM " + ident(table) + " WHERE " + ident(keyCol) + " = $1"
}

func lockRow(ctx context.Context, tx pgx.Tx, table, keyCol string, key any) (*row, error) {
	var r row
	err := tx.QueryRow(ctx, LockSQL(table, keyCol), key).Scan(&r.state, &r.version, &r.schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// RequestSQL: 查一个请求编号(perf 的 EXPLAIN 用同一份文字)。
const RequestSQL = "SELECT input_digest, response FROM factory_agg_requests WHERE aggregate = $1 AND agg_key = $2 AND request_id = $3"

func findRequest(ctx context.Context, tx pgx.Tx, agg, key, requestID string) (*prevRequest, error) {
	var p prevRequest
	var resp []byte
	err := tx.QueryRow(ctx, RequestSQL, agg, key, requestID).Scan(&p.digest, &resp)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(resp, &p.resp); err != nil {
		return nil, fmt.Errorf("factory_agg_requests.response: %w", err)
	}
	return &p, nil
}

func insertRequest(ctx context.Context, tx pgx.Tx, agg, key, requestID, api, digest string, resp []byte, now time.Time) error {
	_, err := tx.Exec(ctx, "INSERT INTO factory_agg_requests (aggregate, agg_key, request_id, api, input_digest, response, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		agg, key, requestID, api, digest, string(resp), now)
	return raceOr(err)
}

func insertRow(ctx context.Context, tx pgx.Tx, table, keyCol string, key any, state []byte, schema int, now time.Time) error {
	_, err := tx.Exec(ctx, "INSERT INTO "+ident(table)+" ("+ident(keyCol)+", state, version, schema, created_at, updated_at) VALUES ($1, $2, 1, $3, $4, $4)",
		key, string(state), schema, now)
	return raceOr(err)
}

func updateRow(ctx context.Context, tx pgx.Tx, table, keyCol string, key any, state []byte, schema int, now time.Time, version int64) error {
	tag, err := tx.Exec(ctx, "UPDATE "+ident(table)+" SET state = $2, version = version + 1, schema = $3, updated_at = $4 WHERE "+ident(keyCol)+" = $1 AND version = $5",
		key, string(state), schema, now, version)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 { // 行锁住了,不会发生;发生 = 有人不经过执行器改了这一行(或者没有锁)
		return &txn.Error{Reason: txn.Retry, Op: -1, Table: table, Msg: "concurrent update: retry the request",
			Err: fmt.Errorf("aggregate %s: the row changed under the lock (version %d)", table, version)}
	}
	return nil
}

// opRecord: 操作记录的一行(§6.4)。
type opRecord struct {
	Aggregate, Key string
	Version        int64
	API, RequestID string
	Input          []byte
	Refs           []byte
	Seed           uint64
	Now            time.Time
	Actor          string
	RulesVersion   string
	Schema         int
	StateDigest    string
	ResponseDigest string
	Events         []byte
	Snapshot       []byte
}

func insertOp(ctx context.Context, tx pgx.Tx, op opRecord) error {
	var snapshot, refs, events any
	if op.Snapshot != nil { // jsonb 的参数用文本(QueryExecModeExec 下 []byte 是 bytea)
		snapshot = string(op.Snapshot)
	}
	if op.Refs != nil {
		refs = string(op.Refs)
	}
	if op.Events != nil {
		events = string(op.Events)
	}
	_, err := tx.Exec(ctx, `INSERT INTO factory_agg_ops (aggregate, agg_key, version, api, request_id, input, refs, seed, now, actor, rules_version,
	schema, state_digest, response_digest, events, snapshot, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $9)`,
		op.Aggregate, op.Key, op.Version, op.API, op.RequestID, string(op.Input), refs, int64(op.Seed), op.Now, op.Actor, op.RulesVersion,
		op.Schema, op.StateDigest, op.ResponseDigest, events, snapshot)
	return err
}

// raceOr: 主键冲突(新建的聚合 / 请求编号同时到达)→ errCreateRace(整个事务重来);其他错误原样。
func raceOr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return fmt.Errorf("%w: %s", errCreateRace, pe.ConstraintName)
	}
	return err
}

// NewCommand: 生成的代码用(类型参数从纯函数推导)。
func NewCommand[S, I, R any](api string, agg *Aggregate[S], fn func(S, I, aggregate.Env) (S, R, []aggregate.Event, error), create bool, view func(S, aggregate.Env) any) *Command[S, I, R] {
	c := &Command[S, I, R]{API: api, Aggregate: agg, Fn: fn, Create: create, View: view}
	Register(api, c)
	return c
}

// NewView: 生成的代码用(视图函数的结果类型 V 任意)。
func NewView[S, V any](api string, agg *Aggregate[S], fn func(S, aggregate.Env) V, initial bool) *View[S] {
	v := &View[S]{API: api, Aggregate: agg, Fn: func(s S, env aggregate.Env) any { return fn(s, env) }, Initial: initial}
	Register(api, v)
	return v
}

// ViewFunc: 视图函数(结果类型 V 任意)→ Command.View 的形状。
func ViewFunc[S, V any](fn func(S, aggregate.Env) V) func(S, aggregate.Env) any {
	return func(s S, env aggregate.Env) any { return fn(s, env) }
}
