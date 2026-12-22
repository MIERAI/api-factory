package accept

// 聚合命令 / 聚合读取(R7)的验收(docs/design/r7-aggregates.md §7)。参考模型 = 同一个纯函数: 服务器的测试入口
// (aggexec.TestPath,只在 FACTORY_TEST_FAULTS=1 时响应)只执行纯的部分(初始 / 迁移 / 纯函数 / 视图),不碰数据库;
// 外壳的部分(读、锁、版本、请求编号、大小上限、写回、操作记录、错误码)由这里的模型预测,和服务器、数据库比较。
//
//	例子: 每个用例从 之前 的状态开始,经过服务器: 结果 / 视图(写出来的键)、错误、之后(完整的状态)、版本、请求编号 / 操作记录
//	状态差分(§7.1): 随机的请求序列(键: 已有 / 新的 / 不存在;请求编号: 新 / 重发 / 同一个编号不同的输入 / 别的键上的同一个编号;
//	  坏的状态、结构版本比代码新),每个请求之后比较响应 + 聚合表的全部行 + 平台表的行数;§3.5 的结果都要出现
//	故障注入(§7.3): 第 k 个写之后失败 → INTERNAL、什么都没变;同一个请求编号再发 → 正常执行一次
//	并发(§7.5): 同一个请求编号 8 个同时 → 一次执行、响应相同;同一个键 N 个编号同时 → 可以串行化(按版本重放纯函数得到同样的结果);
//	  一个键被锁着时别的键不等

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/jackc/pgx/v5"

	"apifactory/factory/ir"
	"apifactory/factory/protoload"
	"apifactory/factory/spec"
)

// aggRow: 模型里的一份聚合。
type aggRow struct {
	state   json.RawMessage
	version int64
	schema  int
}

// aggSent: 记下来的请求编号(作用域 = 聚合 + 键)。
type aggSent struct {
	input string // 输入的 JSON(和 API 一起决定是不是同一个请求;去掉了敏感的输入,G6)
	full  string // 原样的输入(G6: 只有敏感的值不同的重发 = 同一个请求)
	rep   reply  // 第一次的响应
}

type aggEnv struct {
	sensitive        map[string]bool // G6: 发出去的敏感的值(落库检查)
	sensitiveReplays int             // G6: 只有敏感的值不同的重发的次数
	ctx              context.Context
	conn             *pgx.Conn
	url              string // API
	base             string // 服务器(测试入口)
	api              *ir.API
	x                *ir.Aggregate
	rnd              *rand.Rand
	seq              int        // 新的键 / 请求编号的序号
	val              *validator // 请求的规则(变体的输入只用合法的)

	msg        *msgEnv        // 有发出 / 聚合消息处理: outbox 和投递(R7-2)
	skipOutbox bool           // 并发测试: outbox 最后一起数
	lastEx     *ir.AggExample // exampleReq 的例子(loadBefore 给它的同一种聚合的参考放一份)

	rows map[string]*aggRow
	sent map[string]aggSent // 键 + "\x00" + 请求编号
	ops  int                // 操作记录的行数
	reqs int                // 请求编号的行数
	// R7-3: 操作记录的每一行(模型预测的;compare 逐字段比较)、直接写进表的聚合的起点(重放用: 版本 1 不是执行器写的)
	opRows []predOp
	starts map[string]*aggRow
	// 键 = 登录者 的差分: 参考的表里「属于登录者」的值现在等于哪些登录者(nil = 例子的登录者;followActor)
	follow map[string]bool
}

// predOp: 模型预测的操作记录的一行(§6.4)。
type predOp struct {
	key, api, rid           string
	version                 int64
	input                   string
	refs, events            json.RawMessage
	seed                    uint64
	now                     time.Time
	actor                   string
	schema                  int
	stateDigest, respDigest string
	snapshot                json.RawMessage // 版本 1 和每 aggexec.SnapshotEvery 个版本: 新状态;其他 = nil
}

func runAggregate(ctx context.Context, d *dbs, url string, api *ir.API, s *spec.Spec) ([]Result, error) {
	h := fnv.New64a()
	h.Write([]byte(api.ID + os.Getenv("FACTORY_DIFF_SEED")))
	e := &aggEnv{ctx: ctx, conn: d.main, url: url, api: api, x: api.Aggregate, rnd: rand.New(rand.NewSource(int64(h.Sum64())))}
	e.base = strings.TrimSuffix(url, "/"+api.ProtoPackage+"."+api.Service+"/"+api.Method)
	files, err := protoload.Load()
	if err != nil {
		return nil, err
	}
	md, err := protoload.FindMethod(files, api.ProtoPackage, api.Service, api.Method)
	if err != nil {
		return nil, err
	}
	e.val = &validator{md: md.Input()}
	if e.emitsOn() {
		e.msg = newMsgEnv(ctx, d, url, api)
		if e.x.Kind == "message" {
			e.base = e.msg.base
		}
	}
	var out []Result
	if e.x.Kind == "message" { // 聚合消息处理: 例子(纯函数 + 投递)+ 故障注入
		for _, ex := range e.x.Examples {
			ok, detail := e.pureExample(ex)
			if ok {
				ok, detail = e.messageExample(ex)
			}
			out = append(out, Result{Spec: s.ID(), Case: ex.Name, Passed: ok, Detail: detail})
		}
		p := e.messageFaults()
		out = append(out, diffResult(Result{Spec: s.ID(), Suite: "diff", Case: "聚合消息处理 故障注入", Passed: len(p) == 0, Detail: strings.Join(p, "; ")}))
		return out, nil
	}
	for i, ex := range e.x.Examples {
		ok, detail := e.example(ex, i)
		out = append(out, Result{Spec: s.ID(), Case: ex.Name, Passed: ok, Detail: detail})
	}
	auto := func(name string, problems []string) {
		r := Result{Spec: s.ID(), Suite: "diff", Case: name, Passed: len(problems) == 0, Detail: strings.Join(problems, "; ")}
		out = append(out, diffResult(r))
	}
	if e.x.Kind == "view" {
		auto("聚合 状态差分(读取)", e.viewDiff())
		return out, nil
	}
	auto("聚合 状态差分", e.diff())
	for _, r := range e.faults() {
		auto(r.Case, r.problems)
	}
	for _, r := range e.concurrency() {
		auto(r.Case, r.problems)
	}
	return out, nil
}

type namedProblems struct {
	Case     string
	problems []string
}

// ---------------------------------------------------------------------------
// 数据库和模型
// ---------------------------------------------------------------------------

func (e *aggEnv) table() string { return pgx.Identifier{e.x.Name}.Sanitize() }

// reset: 清空这种聚合的表和平台表里它的行;模型也清空。
func (e *aggEnv) reset() error {
	if _, err := e.conn.Exec(e.ctx, "DELETE FROM "+e.table()); err != nil {
		return err
	}
	for _, t := range []string{"factory_agg_requests", "factory_agg_ops"} {
		if _, err := e.conn.Exec(e.ctx, "DELETE FROM "+t+" WHERE aggregate = $1", e.x.Name); err != nil {
			return err
		}
	}
	e.rows, e.sent, e.ops, e.reqs = map[string]*aggRow{}, map[string]aggSent{}, 0, 0
	e.opRows, e.starts = nil, map[string]*aggRow{}
	if e.msg != nil {
		return e.msg.reset()
	}
	return nil
}

// keyArg: 键的文字 → 数据库的值。
func (e *aggEnv) keyArg(k string) any {
	if e.x.KeyType == "bigint" {
		n, _ := strconv.ParseInt(k, 10, 64)
		return n
	}
	return k
}

// put: 直接写一份聚合(之前的状态;坏的状态)。
func (e *aggEnv) put(key string, state json.RawMessage, version int64, schema int) error {
	_, err := e.conn.Exec(e.ctx, "INSERT INTO "+e.table()+" ("+pgx.Identifier{e.x.KeyColumn}.Sanitize()+", state, version, schema, created_at, updated_at) VALUES ($1, $2, $3, $4, now(), now())"+
		" ON CONFLICT ("+pgx.Identifier{e.x.KeyColumn}.Sanitize()+") DO UPDATE SET state = EXCLUDED.state, version = EXCLUDED.version, schema = EXCLUDED.schema",
		e.keyArg(key), string(state), version, schema)
	return err
}

// putNew: 新的键直接写一份聚合(version 1;例子的 之前),模型和重放的起点都记下。
func (e *aggEnv) putNew(key string, state json.RawMessage, schema int) error {
	if err := e.put(key, state, 1, schema); err != nil {
		return err
	}
	e.rows[key] = &aggRow{state: state, version: 1, schema: schema}
	if e.starts == nil {
		e.starts = map[string]*aggRow{}
	}
	e.starts[key] = &aggRow{state: state, version: 1, schema: schema}
	return nil
}

// exSchema: 例子的 之前 的结构版本(之前结构版本;没写 = 当前)。
func (e *aggEnv) exSchema(ex ir.AggExample) int {
	if ex.BeforeSchema > 0 {
		return ex.BeforeSchema
	}
	return e.x.Schema
}

type dbState struct {
	rows      map[string]aggRow
	ops, reqs int
}

func (e *aggEnv) read() (dbState, error) {
	st := dbState{rows: map[string]aggRow{}}
	rs, err := e.conn.Query(e.ctx, "SELECT "+pgx.Identifier{e.x.KeyColumn}.Sanitize()+"::text, state::text, version, schema FROM "+e.table())
	if err != nil {
		return st, err
	}
	for rs.Next() {
		var k, s string
		var r aggRow
		if err := rs.Scan(&k, &s, &r.version, &r.schema); err != nil {
			rs.Close()
			return st, err
		}
		r.state = json.RawMessage(s)
		st.rows[k] = r
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return st, err
	}
	if err := e.conn.QueryRow(e.ctx, "SELECT count(*) FROM factory_agg_ops WHERE aggregate = $1", e.x.Name).Scan(&st.ops); err != nil {
		return st, err
	}
	err = e.conn.QueryRow(e.ctx, "SELECT count(*) FROM factory_agg_requests WHERE aggregate = $1", e.x.Name).Scan(&st.reqs)
	return st, err
}

// compare: 数据库 = 模型(状态按 JSON 的值比较: jsonb 会重排键)。
func (e *aggEnv) compare() []string {
	st, err := e.read()
	if err != nil {
		return []string{err.Error()}
	}
	var p []string
	keys := map[string]bool{}
	for k := range st.rows {
		keys[k] = true
	}
	for k := range e.rows {
		keys[k] = true
	}
	for _, k := range sortedSet(keys) {
		got, inDB := st.rows[k]
		want := e.rows[k]
		switch {
		case want == nil:
			p = append(p, fmt.Sprintf("键 %s: 数据库里多了一份(version %d)", k, got.version))
		case !inDB:
			p = append(p, fmt.Sprintf("键 %s: 数据库里没有(模型 version %d)", k, want.version))
		default:
			if got.version != want.version || got.schema != want.schema {
				p = append(p, fmt.Sprintf("键 %s: version/schema %d/%d, 模型 %d/%d", k, got.version, got.schema, want.version, want.schema))
			}
			if !sameJSON(got.state, want.state) {
				p = append(p, fmt.Sprintf("键 %s: 状态 %s, 模型 %s", k, got.state, want.state))
			}
		}
	}
	if st.ops != e.ops {
		p = append(p, fmt.Sprintf("操作记录 %d 行, 模型 %d 行", st.ops, e.ops))
	} else if len(e.opRows) == e.ops { // 操作记录的内容(R7-3): 每一行的输入、参考、种子、现在、登录者、结构版本、摘要、事件、快照
		p = append(p, e.compareOps()...)
	}
	if st.reqs != e.reqs {
		p = append(p, fmt.Sprintf("请求编号 %d 行, 模型 %d 行", st.reqs, e.reqs))
	}
	p = append(p, e.leakCheck()...)
	if e.msg != nil && !e.skipOutbox { // 模型没有预测的 outbox 的行
		if rows, err := e.outboxNew(); err != nil || len(rows) > 0 {
			p = append(p, fmt.Sprintf("outbox 多了 %d 行(%v)", len(rows), err))
		}
	}
	return p
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sameJSON(a, b []byte) bool {
	var x, y any
	da, db := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	da.UseNumber()
	db.UseNumber()
	if da.Decode(&x) != nil || db.Decode(&y) != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(x, y)
}

// ---------------------------------------------------------------------------
// 请求、参考模型
// ---------------------------------------------------------------------------

// aggReq: 一个请求(键在 req 里或者是登录者)。
type aggReq struct {
	key   string
	rid   string
	req   map[string]any // 请求的字段(不含 request_id)
	now   time.Time
	seed  uint64
	actor string
	fault int
}

func (e *aggEnv) newRID() string {
	e.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", e.seq)
}

// send: 经过服务器。
func (e *aggEnv) send(r aggReq) reply {
	body := map[string]any{}
	for k, v := range r.req {
		body[k] = v
	}
	if e.x.Kind == "command" {
		body["request_id"] = r.rid
	}
	h := map[string]string{NowHeader: r.now.UTC().Format(time.RFC3339Nano), aggexec.SeedHeader: strconv.FormatUint(r.seed, 10)}
	if r.actor != "" {
		h[actor.TestHeader] = r.actor
	}
	if r.fault > 0 {
		h["X-Factory-Fail-After"] = strconv.Itoa(r.fault)
	}
	return postConnect(e.url, &e.api.Response, body, h)
}

// input: 交给纯函数的输入(和生成的 handler 的 xxxInput 一样: 必填的字段总是有,不传 = 零值;可选的不传 = 没有)。
func (e *aggEnv) input(req map[string]any) string {
	in := map[string]any{}
	for _, name := range e.x.Inputs {
		f := e.api.Request.Field(name)
		v, ok := req[name]
		if !ok || v == nil {
			if f == nil || f.Optional {
				continue
			}
			v = aggZero(f)
		}
		in[name] = normalizeNumber(f, v)
	}
	b, _ := json.Marshal(in)
	return string(b)
}

func aggZero(f *ir.Field) any {
	switch f.Kind {
	case "string":
		return ""
	case "bool":
		return false
	case "timestamp":
		return "1970-01-01T00:00:00Z"
	}
	return 0
}

// normalizeNumber: 整数的请求值(protojson 的 int64 是字符串)→ JSON 的数。
func normalizeNumber(f *ir.Field, v any) any {
	if f == nil {
		return v
	}
	switch f.Kind {
	case "int32", "int64", "uint32", "uint64":
		if x, ok := v.(float64); ok && x == math.Trunc(x) && math.Abs(x) < 1<<53 { // 例子的 JSON 解出来的整数(fmt 会写成 3.5e+07)
			return json.Number(strconv.FormatInt(int64(x), 10))
		}
		return json.Number(fmt.Sprint(v))
	}
	return v
}

// apply: 测试入口(同一个纯函数)。参考的值 = 现在的数据库按键读(refsOf)。
func (e *aggEnv) apply(state json.RawMessage, schema int, input string, r aggReq) (aggexec.ApplyResult, error) {
	refs, err := e.refsOf(r)
	if err != nil {
		return aggexec.ApplyResult{}, err
	}
	return e.applyReq(aggexec.ApplyRequest{API: e.api.Method, State: state, Schema: schema, Input: json.RawMessage(input), Now: r.now, Seed: r.seed, Actor: r.actor, Refs: refs})
}

func (e *aggEnv) applyReq(ar aggexec.ApplyRequest) (aggexec.ApplyResult, error) {
	var res aggexec.ApplyResult
	b, _ := json.Marshal(ar)
	resp, err := postTest(e.base+aggexec.TestPath, bytes.NewReader(b))
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return res, fmt.Errorf("测试入口 %s: %d %s", aggexec.TestPath, resp.StatusCode, raw)
	}
	return res, json.Unmarshal(raw, &res)
}

// outcome: 模型预测的结果。
type aggOutcome struct {
	kind    string // created / updated / replayed / reused / rejected / too_large / not_found / internal
	code    string // OK / 错误码
	reason  string
	version int64
	result  string
	view    string
	replay  *reply // replayed: 第一次的响应
	newRow  *aggRow
	record  bool       // 记请求编号
	events  []aggEvent // 成功时 outbox 新增的行(R7-2)
	op      *predOp    // 成功时: 操作记录的一行(R7-3)
}

// predict: 外壳的规则(docs/design/r7-aggregates.md §3.2 / §3.5;锁之后查请求编号)。
func (e *aggEnv) predict(r aggReq) (aggOutcome, error) {
	input := e.input(r.req)
	e.noteSensitive(r.req)
	if prev, ok := e.sent[r.key+"\x00"+r.rid]; ok {
		if prev.input == e.digestInput(r.req) {
			rep := prev.rep
			return aggOutcome{kind: "replayed", replay: &rep}, nil
		}
		return aggOutcome{kind: "reused", code: "FAILED_PRECONDITION", reason: aggexec.ReasonRequestIDReused}, nil
	}
	row := e.rows[r.key]
	if row == nil && !e.x.Create {
		return aggOutcome{kind: "not_found", code: "NOT_FOUND"}, nil
	}
	var state json.RawMessage
	schema, version := 0, int64(0)
	if row != nil {
		state, schema, version = row.state, row.schema, row.version
		if schema > e.x.Schema { // 结构版本比代码新
			return aggOutcome{kind: "internal", code: "INTERNAL"}, nil
		}
	}
	refs, err := e.refsOf(r)
	if err != nil {
		return aggOutcome{}, err
	}
	res, err := e.applyReq(aggexec.ApplyRequest{API: e.api.Method, State: state, Schema: schema, Input: json.RawMessage(input), Now: r.now, Seed: r.seed, Actor: r.actor, Refs: refs})
	if err != nil {
		return aggOutcome{}, err
	}
	switch {
	case res.Internal != "": // 规则的 bug(包括没声明的事件 / 违反契约的事件)
		return aggOutcome{kind: "internal", code: "INTERNAL"}, nil
	case res.Reject != nil:
		return aggOutcome{kind: "rejected", code: "FAILED_PRECONDITION", reason: res.Reject.Reason, record: true}, nil
	case len(res.State) > e.x.MaxBytes:
		return aggOutcome{kind: "too_large", code: "FAILED_PRECONDITION", reason: aggexec.ReasonStateTooLarge, record: true}, nil
	}
	o := aggOutcome{kind: "updated", code: "OK", version: version + 1, result: string(res.Result), view: string(res.View), record: true,
		newRow: &aggRow{state: res.State, version: version + 1, schema: e.x.Schema}}
	if len(res.Events) > 0 {
		if err := json.Unmarshal(res.Events, &o.events); err != nil {
			return aggOutcome{}, err
		}
	}
	if row == nil {
		o.kind = "created"
	}
	opInput := input
	if len(e.x.Sensitive) > 0 { // G6: 操作记录存预处理之后的输入(测试入口算出来的)
		if len(res.Input) == 0 {
			return aggOutcome{}, fmt.Errorf("测试入口没有返回预处理之后的输入(命令有 预处理)")
		}
		opInput = string(res.Input)
	}
	op := &predOp{key: r.key, api: e.api.Method, rid: r.rid, version: version + 1, input: opInput, refs: refs, events: res.Events,
		seed: r.seed, now: r.now, actor: r.actor, schema: e.x.Schema, stateDigest: shaHex(res.State),
		respDigest: aggexec.ResponseDigest(version+1, res.Result, res.View)}
	if op.version == 1 || op.version%aggexec.SnapshotEvery == 0 {
		op.snapshot = res.State
	}
	o.op = op
	return o, nil
}

// check: 服务器的响应 = 预测;对的话推进模型。
func (e *aggEnv) check(r aggReq, o aggOutcome, got reply) []string {
	if got.err != nil {
		return []string{got.err.Error()}
	}
	var p []string
	if o.replay != nil {
		if prev, ok := e.sent[r.key+"\x00"+r.rid]; ok && prev.full != e.input(r.req) {
			e.sensitiveReplays++ // G6: 只有敏感的值不同的重发
		}
		if got.code != o.replay.code || got.reason != o.replay.reason || got.msg != o.replay.msg || !reflect.DeepEqual(got.got, o.replay.got) {
			p = append(p, fmt.Sprintf("重发: 响应 %s %s %v, 第一次 %s %s %v", got.code, got.reason, got.got, o.replay.code, o.replay.reason, o.replay.got))
		}
		return p
	}
	if got.code != o.code || got.reason != o.reason {
		p = append(p, fmt.Sprintf("%s: 响应 %s %s(%s), 模型 %s %s", o.kind, got.code, got.reason, got.msg, o.code, o.reason))
		return p
	}
	if o.code == "OK" {
		if v := fmt.Sprint(orZero(got.got["version"])); v != strconv.FormatInt(o.version, 10) {
			p = append(p, fmt.Sprintf("version %s, 模型 %d", v, o.version))
		}
		if res := fmt.Sprint(orEmpty(got.got["result"])); res != o.result {
			p = append(p, fmt.Sprintf("result %s, 模型 %s", res, o.result))
		}
		if v := fmt.Sprint(orEmpty(got.got["view"])); v != o.view {
			p = append(p, fmt.Sprintf("view %s, 模型 %s", v, o.view))
		}
	}
	if e.msg != nil && !e.skipOutbox {
		p = append(p, e.checkEvents(o.events)...)
	}
	if len(p) > 0 {
		return p
	}
	if o.newRow != nil {
		e.rows[r.key] = o.newRow
		e.ops++
		if o.op != nil {
			e.opRows = append(e.opRows, *o.op)
		}
	}
	if o.record {
		e.sent[r.key+"\x00"+r.rid] = aggSent{input: e.digestInput(r.req), full: e.input(r.req), rep: got}
		e.reqs++
	}
	return nil
}

func orZero(v any) any {
	if v == nil {
		return "0"
	}
	return v
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// ---------------------------------------------------------------------------
// 例子
// ---------------------------------------------------------------------------

// exampleKey: 例子的键(输入里的键字段,或者登录者)。
func (e *aggEnv) exampleKey(ex ir.AggExample) string {
	if e.x.Key == "$actor" {
		return ex.Actor
	}
	return aggKeyText(ex.Request[e.x.Key])
}

func aggKeyText(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatInt(int64(n), 10)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func jsonOf(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}

func (e *aggEnv) exampleReq(ex ir.AggExample) aggReq {
	now, _ := time.Parse(time.RFC3339Nano, ex.Now)
	r := aggReq{key: e.exampleKey(ex), rid: e.newRID(), req: ex.Request, now: now, seed: ex.Seed, actor: ex.Actor}
	e.lastEx = &ex
	return r
}

// load: reset + 之前的状态(version 1;结构版本 = 最近的例子(exampleReq)的 之前结构版本)。
func (e *aggEnv) loadBefore(key string, before any) error {
	if err := e.reset(); err != nil {
		return err
	}
	if before != nil {
		schema := e.x.Schema
		if e.lastEx != nil && e.lastEx.BeforeSchema > 0 && reflect.DeepEqual(e.lastEx.Before, before) {
			schema = e.lastEx.BeforeSchema
		}
		if err := e.putNew(key, jsonOf(before), schema); err != nil {
			return err
		}
	}
	return e.ensureAggRefRows(key)
}

func (e *aggEnv) example(ex ir.AggExample, i int) (bool, string) {
	if ok, detail := e.pureExample(ex); !ok || e.hasAggRefValue(ex) {
		if ok {
			detail = "只验证了纯函数(参考了另一份聚合的视图: 从视图造不出状态)"
		}
		return ok, detail
	}
	r := e.exampleReq(ex)
	if err := e.loadBefore(r.key, ex.Before); err != nil {
		return false, err.Error()
	}
	if err := e.clearRefTables(); err != nil {
		return false, err.Error()
	}
	if err := e.putRefRows(ex.Refs); err != nil {
		return false, err.Error()
	}
	got := e.send(r)
	if got.err != nil {
		return false, got.err.Error()
	}
	var p []string
	wantCode, wantReason := "OK", ""
	switch ex.Error {
	case "":
	case "NOT_FOUND":
		wantCode = "NOT_FOUND"
	default:
		wantCode, wantReason = "FAILED_PRECONDITION", ex.Error
	}
	if got.code != wantCode || got.reason != wantReason {
		return false, fmt.Sprintf("响应 %s %s(%s), 想要 %s %s", got.code, got.reason, got.msg, wantCode, wantReason)
	}
	sub := func(what string, want any, gotText any) {
		if want == nil {
			return
		}
		var g any
		s := fmt.Sprint(orEmpty(gotText))
		if err := json.Unmarshal([]byte(s), &g); err != nil {
			p = append(p, fmt.Sprintf("%s: %q 不是 JSON", what, s))
			return
		}
		if msg := match(what, normalizeExample(want), g, nil); msg != "" {
			p = append(p, msg+" (got "+s+")")
		}
	}
	sub("结果", ex.Result, got.got["result"])
	sub("视图", ex.View, got.got["view"])
	p = append(p, e.exampleEvents(ex)...)
	st, err := e.read()
	if err != nil {
		return false, err.Error()
	}
	row, exists := st.rows[r.key]
	before := int64(0)
	if ex.Before != nil {
		before = 1
	}
	switch {
	case e.x.Kind == "view":
		if v := fmt.Sprint(orZero(got.got["version"])); wantCode == "OK" && v != strconv.FormatInt(before, 10) {
			p = append(p, fmt.Sprintf("version %s, 想要 %d", v, before))
		}
		if st.ops != 0 || st.reqs != 0 {
			p = append(p, "读取写了操作记录 / 请求编号")
		}
	case ex.Unchanged:
		if ex.Before == nil && exists {
			p = append(p, "之后: 想要 不存在, 数据库里有")
		}
		if ex.Before != nil && (!exists || row.version != 1 || row.schema != e.exSchema(ex) || !sameJSON(row.state, jsonOf(ex.Before))) {
			p = append(p, fmt.Sprintf("之后: 想要 不变, 数据库 %s (version %d)", row.state, row.version))
		}
	case ex.After != nil:
		if !exists || !sameJSON(row.state, jsonOf(ex.After)) {
			p = append(p, fmt.Sprintf("之后: 数据库 %s, 想要 %s", row.state, jsonOf(ex.After)))
		}
		if exists && row.version != before+1 {
			p = append(p, fmt.Sprintf("之后: version %d, 想要 %d", row.version, before+1))
		}
		if exists && row.schema != e.x.Schema { // 写回的状态是当前的结构版本(旧的之前 → 迁移过)
			p = append(p, fmt.Sprintf("之后: 结构版本 %d, 想要 %d", row.schema, e.x.Schema))
		}
	}
	if e.x.Kind == "command" {
		wantOps, wantReqs := 0, 0
		switch {
		case wantCode == "OK":
			wantOps, wantReqs = 1, 1
		case wantCode == "FAILED_PRECONDITION":
			wantReqs = 1
		}
		if st.ops != wantOps || st.reqs != wantReqs {
			p = append(p, fmt.Sprintf("操作记录 / 请求编号 %d / %d 行, 想要 %d / %d", st.ops, st.reqs, wantOps, wantReqs))
		}
		// 同一个请求编号再发: 同一个响应,什么都不变
		again := e.send(r)
		if again.code != got.code || again.reason != got.reason || !reflect.DeepEqual(again.got, got.got) {
			p = append(p, fmt.Sprintf("重发: %s %s %v, 第一次 %s %s %v", again.code, again.reason, again.got, got.code, got.reason, got.got))
		}
		if st2, err := e.read(); err == nil && (st2.ops != st.ops || st2.reqs != st.reqs || !reflect.DeepEqual(st2.rows, st.rows)) {
			if wantCode != "NOT_FOUND" {
				p = append(p, "重发改了数据库")
			}
		}
	}
	_ = i
	return len(p) == 0, strings.Join(p, "; ")
}

// normalizeExample: 例子的值(plan.json 里的数是 float64)→ match 的形式(json.Number 以外的数也能比较)。
func normalizeExample(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// ---------------------------------------------------------------------------
// 状态差分
// ---------------------------------------------------------------------------

// exampleInputs: 例子里的请求 + 变体(整数 ±1、文本加一个字;按 proto 的规则合法的才用),差分用它们的输入(键换掉)。
func (e *aggEnv) exampleInputs() []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	add := func(req map[string]any) {
		b, _ := json.Marshal(req)
		if seen[string(b)] {
			return
		}
		if e.val != nil {
			check := map[string]any{}
			for k, v := range req {
				check[k] = v
			}
			if e.x.Kind == "command" {
				check["request_id"] = "00000000-0000-4000-8000-000000000000"
			}
			if bad, err := e.val.invalid(check); err != nil || bad {
				return
			}
		}
		seen[string(b)] = true
		out = append(out, req)
	}
	for _, ex := range e.x.Examples {
		add(ex.Request)
	}
	for _, ex := range e.x.Examples {
		for _, name := range e.x.Inputs {
			f := e.api.Request.Field(name)
			v, ok := ex.Request[name]
			if f == nil || !ok || name == e.x.Key {
				continue
			}
			var variants []any
			switch f.Kind {
			case "int32", "int64", "uint32", "uint64":
				n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
				variants = []any{n + 1, n - 1}
			case "string":
				variants = []any{fmt.Sprint(v) + "x", fmt.Sprint(v) + "X", fmt.Sprint(v) + "9"} // 格式(代码 / 小写 …)不合法的变体会被过滤掉
			}
			for _, nv := range variants {
				req := map[string]any{}
				for k, x := range ex.Request {
					req[k] = x
				}
				req[name] = nv
				add(req)
			}
		}
	}
	return out
}

func (e *aggEnv) withKey(req map[string]any, key string) map[string]any {
	out := map[string]any{}
	for k, v := range req {
		out[k] = v
	}
	if e.x.Key != "$actor" {
		if e.x.KeyType == "bigint" {
			n, _ := strconv.ParseInt(key, 10, 64)
			out[e.x.Key] = n
		} else {
			out[e.x.Key] = key
		}
	}
	return out
}

func (e *aggEnv) newKey() string {
	e.seq++
	if e.x.KeyType == "bigint" {
		return strconv.Itoa(900000 + e.seq)
	}
	return fmt.Sprintf("k%d", e.seq)
}

// initial: 例子的 之前 的状态各放在一个键上(到得了拒绝 / 大小上限这些状态)。
func (e *aggEnv) initial() ([]string, error) {
	if err := e.reset(); err != nil {
		return nil, err
	}
	var keys []string
	if err := e.allRefRows(); err != nil {
		return nil, err
	}
	for _, ex := range e.x.Examples {
		if ex.Before == nil {
			continue
		}
		k := e.newKey()
		if err := e.putNew(k, jsonOf(ex.Before), e.exSchema(ex)); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// diffActors: 键不是登录者的 登录者 API 的差分用的登录者: 例子里的登录者 + 默认的测试用户(排好序、不重复)。
// 不设 = 服务器按 DefaultActor、参考模型拿到空的登录者,用到 Env.Actor 的规则对不上;
// 只有一个人 = 「几个人轮流改同一份聚合」(加入、轮到谁)的状态造不出来。
func (e *aggEnv) diffActors() []string {
	if e.x.Key == "$actor" || e.api.Access != "signed_in" {
		return nil
	}
	seen := map[string]bool{DefaultActor: true}
	out := []string{DefaultActor}
	for _, ex := range e.x.Examples {
		if ex.Actor != "" && !seen[ex.Actor] {
			seen[ex.Actor] = true
			out = append(out, ex.Actor)
		}
	}
	sort.Strings(out)
	return out
}

func (e *aggEnv) diff() []string {
	keys, err := e.initial()
	if err != nil {
		return []string{"初始状态: " + err.Error()}
	}
	inputs := e.exampleInputs()
	if len(inputs) == 0 {
		return []string{"没有例子的输入"}
	}
	var withBefore []ir.AggExample
	for _, ex := range e.x.Examples {
		if ex.Before != nil && ex.Error != "NOT_FOUND" {
			withBefore = append(withBefore, ex)
		}
	}
	actors := e.diffActors()
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	counts := map[string]int{}
	var sentList []aggReq
	var p []string
	const steps = 120
	for i := 0; i < steps && len(p) == 0; i++ {
		r := aggReq{rid: e.newRID(), now: t0.Add(time.Duration(i) * time.Minute), seed: e.rnd.Uint64()}
		existing := sortedRows(e.rows)
		r.req = e.withKey(inputs[e.rnd.Intn(len(inputs))], "")
		switch pick := e.rnd.Intn(100); {
		case pick < 15 && len(withBefore) > 0: // 例子的 之前 放在一个新键上 + 例子的输入(到得了拒绝 / 大小上限)
			ex := withBefore[e.rnd.Intn(len(withBefore))]
			r.key = e.newKey()
			if err := e.putNew(r.key, jsonOf(ex.Before), e.exSchema(ex)); err != nil {
				return []string{err.Error()}
			}
			r.req = ex.Request
			r.actor = ex.Actor
		case pick < 60 && len(existing) > 0: // 已有的键
			r.key = existing[e.rnd.Intn(len(existing))]
		case pick < 80 || len(keys) == 0: // 新的键(不存在时: 新建 / 找不到)
			r.key = e.newKey()
		default: // 用过的键(包括 找不到 的)
			r.key = keys[e.rnd.Intn(len(keys))]
		}
		keys = append(keys, r.key)
		r.req = e.refInputVariant(e.withKey(r.req, r.key))
		corrupt := ""
		switch q := e.rnd.Intn(100); {
		case q < 15 && len(sentList) > 0: // 重发
			r = sentList[e.rnd.Intn(len(sentList))]
			r.now = t0.Add(time.Duration(i) * time.Minute)
		case q < 25 && len(sentList) > 0: // 同一个编号、不同的输入(同一个键)
			prev := sentList[e.rnd.Intn(len(sentList))]
			for _, in := range inputs {
				cand := e.withKey(in, prev.key)
				if e.input(cand) != e.input(prev.req) {
					r.key, r.rid, r.req = prev.key, prev.rid, cand
					break
				}
			}
		case q < 28 && len(sentList) > 0 && len(e.x.Sensitive) > 0: // G6: 同一个编号、只有敏感的输入不同(定位会抖)→ 同一个请求
			prev := sentList[e.rnd.Intn(len(sentList))]
			r.key, r.rid, r.req = prev.key, prev.rid, e.jitterSensitive(prev.req)
		case q < 30 && len(sentList) > 0: // 别的键上用过的编号: 作用域是 聚合 + 键 → 新的请求
			r.rid = sentList[e.rnd.Intn(len(sentList))].rid
		case q < 34 && len(existing) > 0: // 坏的状态 / 结构版本比代码新 → INTERNAL,什么都不写
			r.key = existing[e.rnd.Intn(len(existing))]
			r.req = e.withKey(r.req, r.key)
			corrupt = []string{"state", "schema"}[e.rnd.Intn(2)]
		}
		if e.x.Key == "$actor" {
			r.actor = r.key
		} else if r.actor == "" && len(actors) > 0 { // 键不是登录者: 登录者从例子的登录者里挑(几个人改同一份聚合;模型和服务器拿到同一个)
			r.actor = actors[e.rnd.Intn(len(actors))]
		}
		if corrupt != "" {
			p = append(p, e.corruptStep(i, r, corrupt, counts)...)
			continue
		}
		if err := e.followActor(r.actor); err != nil {
			return []string{err.Error()}
		}
		o, err := e.predict(r)
		if err != nil {
			return []string{err.Error()}
		}
		got := e.send(r)
		if q := e.check(r, o, got); len(q) > 0 {
			p = append(p, fmt.Sprintf("#%d 键 %s 编号 …%s: %s", i, r.key, r.rid[len(r.rid)-4:], strings.Join(q, "; ")))
			break
		}
		counts[o.kind]++
		sentList = append(sentList, r)
		if q := e.compare(); len(q) > 0 {
			p = append(p, fmt.Sprintf("#%d 之后: %s", i, strings.Join(q, "; ")))
		}
	}
	// 随机序列没有走到的结果: 每个例子在新键上再执行一次(之前 → 例子的输入),补上
	for i, ex := range e.x.Examples {
		if len(p) > 0 {
			break
		}
		r := aggReq{rid: e.newRID(), key: e.newKey(), now: t0.Add(time.Duration(steps+i) * time.Minute), seed: ex.Seed, actor: ex.Actor}
		if e.x.Key == "$actor" {
			r.actor = r.key
		}
		if ex.Before != nil {
			if err := e.putNew(r.key, jsonOf(ex.Before), e.exSchema(ex)); err != nil {
				return []string{err.Error()}
			}
		}
		r.req = e.withKey(ex.Request, r.key)
		if err := e.followActor(r.actor); err != nil {
			return []string{err.Error()}
		}
		o, err := e.predict(r)
		if err != nil {
			return []string{err.Error()}
		}
		if counts[o.kind] > 0 {
			continue
		}
		if q := e.check(r, o, e.send(r)); len(q) > 0 {
			p = append(p, fmt.Sprintf("例子 %s(补覆盖): %s", ex.Name, strings.Join(q, "; ")))
			break
		}
		counts[o.kind]++
		if q := e.compare(); len(q) > 0 {
			p = append(p, fmt.Sprintf("例子 %s(补覆盖)之后: %s", ex.Name, strings.Join(q, "; ")))
		}
	}
	if len(p) > 0 {
		return p
	}
	// 重放(§7.4): 用操作记录从起点重放每个键 = 记录的每一步和最终的状态
	return append(e.coverage(counts), e.replayCheck()...)
}

// corruptStep: 把一份聚合改坏(状态解不开 / 结构版本比代码新)→ 请求 = INTERNAL,什么都不写;再改回来。
func (e *aggEnv) corruptStep(i int, r aggReq, what string, counts map[string]int) []string {
	row := e.rows[r.key]
	bad := *row
	if what == "state" {
		bad.state = json.RawMessage(`{"factory_corrupt": [1]}`)
	} else {
		bad.schema = e.x.Schema + 1
	}
	if err := e.put(r.key, bad.state, bad.version, bad.schema); err != nil {
		return []string{err.Error()}
	}
	e.rows[r.key] = &bad
	got := e.send(r)
	var p []string
	if got.code != "INTERNAL" {
		p = append(p, fmt.Sprintf("#%d 坏的%s: 响应 %s %s, 想要 INTERNAL", i, map[string]string{"state": "状态", "schema": "结构版本"}[what], got.code, got.reason))
	}
	if q := e.compare(); len(q) > 0 {
		p = append(p, fmt.Sprintf("#%d 坏的%s之后: %s", i, what, strings.Join(q, "; ")))
	}
	if err := e.put(r.key, row.state, row.version, row.schema); err != nil {
		return []string{err.Error()}
	}
	e.rows[r.key] = row
	counts["internal"]++
	return p
}

func sortedRows(m map[string]*aggRow) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// coverage: §3.5 的结果都出现了(例子里出现过的拒绝 / 大小上限也要出现)。
func (e *aggEnv) coverage(counts map[string]int) []string {
	need := []string{"updated", "replayed", "internal"}
	inputs := map[string]bool{}
	for _, in := range e.exampleInputs() {
		inputs[e.digestInput(e.withKey(in, ""))] = true
	}
	if len(e.x.Sensitive) > 0 { // G6: 同一个编号、只有敏感的输入不同的重发 = 同一个请求
		counts["sensitive_replayed"] = e.sensitiveReplays
		need = append(need, "sensitive_replayed")
	}
	if len(inputs) > 1 { // 只有一种输入(例: 没有输入的命令): 同一个编号不可能带不同的输入
		need = append(need, "reused")
	}
	creates := false // 例子里有「不存在 → 新建」才要求 created(有的规则对空的状态总是拒绝: 例 结算空的购物车)
	for _, ex := range e.x.Examples {
		creates = creates || (ex.Before == nil && ex.Error == "")
	}
	switch {
	case e.x.Create && creates:
		need = append(need, "created")
	case !e.x.Create:
		need = append(need, "not_found")
	}
	for _, ex := range e.x.Examples {
		switch ex.Error {
		case "", "NOT_FOUND":
		case aggexec.ReasonStateTooLarge:
			need = append(need, "too_large")
		default:
			need = append(need, "rejected")
		}
	}
	var p []string
	for _, k := range need {
		if counts[k] == 0 {
			p = append(p, fmt.Sprintf("状态差分没有出现 %s(%v)", k, counts))
		}
	}
	return dedup(p)
}

func dedup(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// viewDiff: 聚合读取: 已有 / 不存在 / 坏的状态的键,响应 = 视图函数(测试入口);读取不写任何东西。
func (e *aggEnv) viewDiff() []string {
	keys, err := e.initial()
	if err != nil {
		return []string{err.Error()}
	}
	inputs := e.exampleInputs()
	counts := map[string]int{}
	var p []string
	for i := 0; i < 30 && len(p) == 0; i++ {
		r := aggReq{now: time.Date(2026, 11, 1, 0, i, 0, 0, time.UTC), seed: e.rnd.Uint64()}
		switch q := e.rnd.Intn(10); {
		case q < 6 && len(keys) > 0:
			r.key = keys[e.rnd.Intn(len(keys))]
		default:
			r.key = e.newKey()
		}
		r.req = e.withKey(inputs[e.rnd.Intn(len(inputs))], r.key)
		if e.x.Key == "$actor" {
			r.actor = r.key
		}
		row := e.rows[r.key]
		want := aggOutcome{code: "OK"}
		switch {
		case row == nil && !e.x.Create:
			want = aggOutcome{kind: "not_found", code: "NOT_FOUND"}
		default:
			var state json.RawMessage
			schema := 0
			if row != nil {
				state, schema, want.version = row.state, row.schema, row.version
			}
			res, err := e.apply(state, schema, "{}", r)
			if err != nil {
				return []string{err.Error()}
			}
			want.view, want.kind = string(res.View), "found"
			if row == nil {
				want.kind = "initial"
			}
			if res.Internal != "" {
				want = aggOutcome{kind: "internal", code: "INTERNAL"}
			}
		}
		got := e.send(r)
		if q := e.check(r, want, got); len(q) > 0 {
			p = append(p, fmt.Sprintf("#%d 键 %s: %s", i, r.key, strings.Join(q, "; ")))
		}
		counts[want.kind]++
		if q := e.compare(); len(q) > 0 {
			p = append(p, fmt.Sprintf("#%d 之后: %s", i, strings.Join(q, "; ")))
		}
	}
	if len(keys) > 0 && len(p) == 0 { // 坏的状态 → INTERNAL
		k := keys[0]
		row := e.rows[k]
		if err := e.put(k, json.RawMessage(`{"factory_corrupt": [1]}`), row.version, row.schema); err != nil {
			return []string{err.Error()}
		}
		r := aggReq{key: k, now: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), req: e.withKey(inputs[0], k)}
		if e.x.Key == "$actor" {
			r.actor = k
		}
		if got := e.send(r); got.code != "INTERNAL" {
			p = append(p, fmt.Sprintf("坏的状态: 响应 %s, 想要 INTERNAL", got.code))
		}
		counts["internal"]++
	}
	if len(p) == 0 {
		need := []string{"found", "internal"}
		if e.x.Create {
			need = append(need, "initial")
		} else {
			need = append(need, "not_found")
		}
		for _, k := range need {
			if counts[k] == 0 {
				p = append(p, fmt.Sprintf("没有出现 %s(%v)", k, counts))
			}
		}
	}
	return p
}

// ---------------------------------------------------------------------------
// 故障注入
// ---------------------------------------------------------------------------

// faults: 成功的例子、拒绝的例子各一个: 第 k 个写之后失败 → INTERNAL、什么都没变;同一个编号再发 → 正常执行。
func (e *aggEnv) faults() []namedProblems {
	var out []namedProblems
	if err := e.allRefRows(); err != nil {
		return []namedProblems{{"故障注入", []string{err.Error()}}}
	}
	picked := map[string]bool{}
	for _, ex := range e.x.Examples {
		kind := "成功"
		switch ex.Error {
		case "":
		case "NOT_FOUND":
			continue
		default:
			kind = "拒绝"
		}
		if picked[kind] {
			continue
		}
		picked[kind] = true
		var p []string
		steps := 0
		for k := 1; k <= 20; k++ {
			r := e.exampleReq(ex)
			if err := e.loadBefore(r.key, ex.Before); err != nil {
				return []namedProblems{{"故障注入", []string{err.Error()}}}
			}
			o, err := e.predict(r)
			if err != nil {
				return []namedProblems{{"故障注入", []string{err.Error()}}}
			}
			r.fault = k
			got := e.send(r)
			if got.code != "INTERNAL" { // k 超过了写的次数: 正常执行
				if q := e.check(r, o, got); len(q) > 0 {
					p = append(p, fmt.Sprintf("k=%d(没有失败): %s", k, strings.Join(q, "; ")))
				}
				break
			}
			steps = k
			if q := e.compare(); len(q) > 0 {
				p = append(p, fmt.Sprintf("k=%d 失败之后: %s", k, strings.Join(q, "; ")))
				continue
			}
			r.fault = 0
			if q := e.check(r, o, e.send(r)); len(q) > 0 {
				p = append(p, fmt.Sprintf("k=%d 之后同一个编号再发: %s", k, strings.Join(q, "; ")))
			}
			if q := e.compare(); len(q) > 0 {
				p = append(p, fmt.Sprintf("k=%d 再发之后: %s", k, strings.Join(q, "; ")))
			}
			if q := e.sensitiveResend(r); len(q) > 0 {
				p = append(p, fmt.Sprintf("k=%d 之后只改敏感的输入再发: %s", k, strings.Join(q, "; ")))
			}
		}
		if steps < 2 {
			p = append(p, fmt.Sprintf("只有 %d 个故障点(读、纯函数、写 …: 至少 2 个)", steps))
		}
		if kind == "成功" && len(p) == 0 { // 失败的那几次什么都没留下: 重放只看见最后成功的那一次
			p = append(p, e.replayCheck()...)
		}
		out = append(out, namedProblems{fmt.Sprintf("聚合 故障注入(%s: %s,%d 个故障点)", kind, ex.Name, steps), p})
	}
	return out
}

// ---------------------------------------------------------------------------
// 并发
// ---------------------------------------------------------------------------

func (e *aggEnv) concurrency() []namedProblems {
	var ex *ir.AggExample
	for i := range e.x.Examples {
		if e.x.Examples[i].Error == "" {
			ex = &e.x.Examples[i]
			break
		}
	}
	if ex == nil {
		return []namedProblems{{"聚合 并发", []string{"没有成功的例子(并发测试要用一个)"}}}
	}
	e.skipOutbox = true // 同时的请求: outbox 的行按提交的顺序,最后一起数
	defer func() { e.skipOutbox = false }()
	if err := e.allRefRows(); err != nil {
		return []namedProblems{{"聚合 并发", []string{err.Error()}}}
	}
	return []namedProblems{
		{"聚合 并发: 同一个请求编号 8 个同时", e.withReplay(e.withOutboxCount(func() []string { return e.sameRID(*ex) }, 1))},
		{"聚合 并发: 同一个键 16 个编号同时(可串行化)", e.withReplay(e.sameKey(*ex))},
		{"聚合 并发: 一个键锁着时别的键不等", e.isolation(*ex)},
		{"聚合 并发: 别的事务锁着这一行时请求排队(悲观锁)", e.pessimistic(*ex)},
	}
}

// withReplay: 前一步没有问题 → 重放(§7.4)。
func (e *aggEnv) withReplay(p []string) []string {
	if len(p) > 0 {
		return p
	}
	return e.replayCheck()
}

// withOutboxCount: 并发测试之后 outbox 的行数 = 成功的请求数 × 例子的事件数(sameRID: 只执行一次)。
func (e *aggEnv) withOutboxCount(f func() []string, runs int) []string {
	p := f()
	if e.msg == nil || len(p) > 0 {
		return p
	}
	var n int
	if err := e.conn.QueryRow(e.ctx, "SELECT count(*) FROM factory_outbox").Scan(&n); err != nil {
		return []string{err.Error()}
	}
	var want int
	for _, ex := range e.x.Examples {
		if ex.Error == "" {
			want = len(ex.Emits) * runs
			if !ex.EmitsSet {
				return p
			}
			break
		}
	}
	if n != want {
		p = append(p, fmt.Sprintf("outbox %d 行, 想要 %d(同一个请求只发一次)", n, want))
	}
	return p
}

func parallel(n int, f func(i int) reply) []reply {
	out := make([]reply, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i] = f(i)
		}(i)
	}
	wg.Wait()
	return out
}

func (e *aggEnv) sameRID(ex ir.AggExample) []string {
	r := e.exampleReq(ex)
	if err := e.loadBefore(r.key, ex.Before); err != nil {
		return []string{err.Error()}
	}
	o, err := e.predict(r)
	if err != nil {
		return []string{err.Error()}
	}
	reps := parallel(8, func(int) reply { return e.send(r) })
	var p []string
	for i, got := range reps {
		if got.code != "OK" {
			p = append(p, fmt.Sprintf("#%d: %s %s", i, got.code, got.msg))
		} else if !reflect.DeepEqual(got.got, reps[0].got) {
			p = append(p, fmt.Sprintf("#%d 的响应 %v ≠ #0 %v", i, got.got, reps[0].got))
		}
	}
	if len(p) > 0 {
		return p
	}
	if q := e.check(r, o, reps[0]); len(q) > 0 {
		return q
	}
	if q := e.sensitiveResend(r); len(q) > 0 {
		return q
	}
	return e.compare()
}

// sensitiveResend: 同一个编号、只改敏感的输入再发一次 = 同一个请求(第一次的响应,什么都不写;G6)。没有敏感的输入: 不做。
func (e *aggEnv) sensitiveResend(r aggReq) []string {
	if len(e.x.Sensitive) == 0 {
		return nil
	}
	r2 := r
	r2.fault = 0
	r2.req = e.jitterSensitive(r.req)
	o, err := e.predict(r2)
	if err != nil {
		return []string{err.Error()}
	}
	if q := e.check(r2, o, e.send(r2)); len(q) > 0 {
		return q
	}
	return e.compare()
}

func (e *aggEnv) sameKey(ex ir.AggExample) []string {
	base := e.exampleReq(ex)
	if err := e.loadBefore(base.key, ex.Before); err != nil {
		return []string{err.Error()}
	}
	const n = 16
	reqs := make([]aggReq, n)
	for i := range reqs {
		reqs[i] = base
		reqs[i].rid, reqs[i].seed = e.newRID(), uint64(1000+i)
	}
	reps := parallel(n, func(i int) reply { return e.send(reqs[i]) })
	var p []string
	type okRep struct {
		i       int
		version int64
	}
	var oks []okRep
	rejected := 0
	for i, got := range reps {
		switch got.code {
		case "OK":
			v, _ := strconv.ParseInt(fmt.Sprint(got.got["version"]), 10, 64)
			oks = append(oks, okRep{i, v})
		case "FAILED_PRECONDITION":
			rejected++
		default:
			p = append(p, fmt.Sprintf("#%d: %s %s", i, got.code, got.msg))
		}
	}
	if len(p) > 0 {
		return p
	}
	sort.Slice(oks, func(a, b int) bool { return oks[a].version < oks[b].version })
	v0 := int64(0)
	if ex.Before != nil {
		v0 = 1
	}
	for j, o := range oks {
		if o.version != v0+int64(j)+1 {
			return []string{fmt.Sprintf("成功的版本不连续: %v", oks)}
		}
	}
	// 没有拒绝时: 按版本的顺序重放纯函数 = 每个响应 + 最后的状态(可串行化)
	if rejected == 0 {
		for _, o := range oks {
			want, err := e.predict(reqs[o.i])
			if err != nil {
				return []string{err.Error()}
			}
			if q := e.check(reqs[o.i], want, reps[o.i]); len(q) > 0 {
				return append(p, fmt.Sprintf("按版本 %d 重放: %s", o.version, strings.Join(q, "; ")))
			}
		}
		return e.compare()
	}
	st, err := e.read()
	if err != nil {
		return []string{err.Error()}
	}
	if row := st.rows[base.key]; row.version != v0+int64(len(oks)) || st.ops != len(oks) || st.reqs != n {
		p = append(p, fmt.Sprintf("version %d / 操作记录 %d / 请求编号 %d, 想要 %d / %d / %d", row.version, st.ops, st.reqs, v0+int64(len(oks)), len(oks), n))
	}
	return p
}

func (e *aggEnv) isolation(ex ir.AggExample) []string {
	a := e.exampleReq(ex)
	if err := e.loadBefore(a.key, ex.Before); err != nil {
		return []string{err.Error()}
	}
	if e.rows[a.key] == nil { // 被锁的键要存在
		first := e.send(a)
		if first.code != "OK" {
			return []string{"准备: " + first.code + " " + first.msg}
		}
		a.rid = e.newRID()
	}
	// 别的键(先放一份;在锁的事务之外写: 服务器要看得见)
	b := a
	b.key, b.rid = e.newKey(), e.newRID()
	if e.x.Key == "$actor" {
		b.actor = b.key
	}
	b.req = e.withKey(a.req, b.key)
	st, err := e.read()
	if err != nil {
		return []string{err.Error()}
	}
	if err := e.putNew(b.key, st.rows[a.key].state, st.rows[a.key].schema); err != nil { // 别的键也放一份(有的规则对空的状态总是拒绝)
		return []string{err.Error()}
	}
	tx, err := e.conn.Begin(e.ctx)
	if err != nil {
		return []string{err.Error()}
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, aggexec.LockSQL(e.x.Name, e.x.KeyColumn), e.keyArg(a.key)); err != nil {
		return []string{err.Error()}
	}
	var p []string
	done := make(chan reply, 1)
	go func() { done <- e.send(b) }()
	select {
	case got := <-done:
		// 参考的行属于 a 的登录者(followActor)时,b 可能被规则拒绝: 规则在锁住之后才执行,拒绝也证明了没有等
		if got.code != "OK" && !(len(e.followCols()) > 0 && got.reason != "") {
			p = append(p, "别的键: "+got.code+" "+got.msg)
		}
	case <-time.After(5 * time.Second):
		p = append(p, "别的键的请求等了 5 秒以上(被锁住的键挡住了)")
	}
	// 被锁的键: 等到释放
	waiting := make(chan reply, 1)
	go func() { waiting <- e.send(a) }()
	select {
	case got := <-waiting:
		p = append(p, fmt.Sprintf("锁着的键没有等就回答了: %s", got.code))
		return p
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(e.ctx); err != nil {
		return append(p, err.Error())
	}
	select {
	case got := <-waiting:
		if got.code != "OK" {
			p = append(p, "释放之后: "+got.code+" "+got.msg)
		}
	case <-time.After(5 * time.Second):
		p = append(p, "释放之后 5 秒还没有回答")
	}
	return p
}

// digestInput: 参与请求编号比较的输入(G6: 去掉敏感的输入;和运行库的 digestable 一样)。
func (e *aggEnv) digestInput(req map[string]any) string {
	if len(e.x.Sensitive) == 0 {
		return e.input(req)
	}
	rest := map[string]any{}
	for k, v := range req {
		if !contains(e.x.Sensitive, k) {
			rest[k] = v
		}
	}
	return e.input(rest)
}

// jitterSensitive: 只改敏感的输入(整数 +1 / 文本加一个字符;没传的保持没传)。
func (e *aggEnv) jitterSensitive(req map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range req {
		out[k] = v
	}
	for _, n := range e.x.Sensitive {
		v, ok := out[n]
		if !ok || v == nil {
			continue
		}
		switch x := v.(type) {
		case string:
			out[n] = x + "z"
		default:
			if i, err := strconv.ParseInt(fmt.Sprint(normalizeNumber(e.api.Request.Field(n), v)), 10, 64); err == nil {
				out[n] = i + 1 - 2*int64(e.rnd.Intn(2))
			}
		}
	}
	return out
}

// noteSensitive: 记下发出去的敏感的值(6 个字符以上的: 短的值会和别的数字碰巧相同)。
func (e *aggEnv) noteSensitive(req map[string]any) {
	for _, n := range e.x.Sensitive {
		v, ok := req[n]
		if !ok || v == nil {
			continue
		}
		s := fmt.Sprint(normalizeNumber(e.api.Request.Field(n), v))
		if len(s) >= 6 {
			if e.sensitive == nil {
				e.sensitive = map[string]bool{}
			}
			e.sensitive[s] = true
		}
	}
}

// leakCheck: 敏感的值不在聚合的表、操作记录(输入 / 事件 / 快照)、请求编号表(响应)、outbox 里(G6)。
// 参考的值不查: 参考是别的表的数据(例: 地点的中心),不是这个请求带来的。
func (e *aggEnv) leakCheck() []string {
	if len(e.x.Sensitive) == 0 || len(e.sensitive) == 0 {
		return nil
	}
	var texts []string
	q := []string{
		"SELECT state::text FROM " + e.table(),
		"SELECT input::text || coalesce(events::text, '') || coalesce(snapshot::text, '') FROM factory_agg_ops WHERE aggregate = '" + strings.ReplaceAll(e.x.Name, "'", "''") + "'",
		"SELECT response FROM factory_agg_requests WHERE aggregate = '" + strings.ReplaceAll(e.x.Name, "'", "''") + "'",
		"SELECT envelope::text FROM factory_outbox",
	}
	for _, sql := range q {
		rs, err := e.conn.Query(e.ctx, sql)
		if err != nil {
			return []string{"敏感的值的检查: " + err.Error()}
		}
		for rs.Next() {
			var s string
			if err := rs.Scan(&s); err != nil {
				rs.Close()
				return []string{err.Error()}
			}
			texts = append(texts, s)
		}
		rs.Close()
	}
	all := strings.Join(texts, "\n")
	var p []string
	for _, v := range sortedSet(e.sensitive) {
		if strings.Contains(all, v) {
			p = append(p, fmt.Sprintf("敏感的输入的值 %s 落库了(聚合的表 / 操作记录 / 请求编号表 / outbox;只能存预处理之后的)", v))
		}
	}
	return p
}
