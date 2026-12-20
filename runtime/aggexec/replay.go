package aggexec

// 重放(R7-3, docs/design/r7-aggregates.md §6.4 / §7.4): 从操作记录(factory_agg_ops)里的一份快照开始,按记录的
// 输入、参考的值、种子、现在、登录者重新执行纯函数,逐条和记录的状态摘要、响应摘要、事件比较,报告第一处不一致。
//
//   - 起点: 快照(版本 1 和每 SnapshotEvery 个版本存一份完整的新状态)。版本 1 的快照 = 从「不存在」新建的那次:
//     从初始状态把版本 1 也重新执行一遍。
//   - 参考: 用记录里的值,不重新读(读到的是现在的数据,不是当时的)。
//   - 规则的版本: 记录里写着当时的版本;和这个程序的不同 → 停在那里(只在同一个版本的段落里重放)。
//     AnyRules = 跨过去照样执行: 换规则之前的回归(新规则在旧的记录上从哪一步开始不一样)。
//   - 最后: 重放到记录的最后一条、而且表里的 version 就是它 → 表里的状态也比较(不经过执行器改了表 = 不一致)。
//
// 用途: 查问题(「这份聚合是怎么变成这样的」)、换规则版本之前的检查、确定性的线上抽查(factory agg replay;
// 服务器的子命令 agg-replay)。验收在状态差分、故障注入、并发之后用它(ReplayTestPath)。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// ReplayOptions: 重放的选项。
type ReplayOptions struct {
	// From: 0 = 从最近的一份快照开始;N = 从版本 N 或者更早的最近一份快照开始(1 = 从头)
	From int64 `json:"from,omitempty"`
	// AnyRules: 规则的版本和记录的不同也继续执行(换规则之前的回归);默认在那里停下
	AnyRules bool `json:"any_rules,omitempty"`
	// Base: 没有快照的起点(测试用: 直接写进表里的聚合,版本 1 不是执行器写的)。设置了就不找快照
	Base *ReplayBase `json:"base,omitempty"`
	// NoTable: 不比较表里现在的状态(验收: 重放之前故意改了参考的数据)
	NoTable bool `json:"no_table,omitempty"`
}

// ReplayBase: 起点的状态(版本 Version 之后的记录从这里开始)。
type ReplayBase struct {
	Version int64           `json:"version"`
	Schema  int             `json:"schema"`
	State   json.RawMessage `json:"state"`
}

// ReplayReport: 重放的结果。Mismatch = nil、Table = "" → 一致。
type ReplayReport struct {
	Aggregate string `json:"aggregate"`
	Key       string `json:"key"`
	Start     int64  `json:"start"`    // 起点: 这个版本的状态(0 = 从不存在开始)
	Last      int64  `json:"last"`     // 记录的最后一个版本
	Replayed  int    `json:"replayed"` // 重新执行了几条
	// Stopped: 在这个版本停下(规则的版本不同;0 = 没有停)
	Stopped      int64           `json:"stopped,omitempty"`
	StopReason   string          `json:"stop_reason,omitempty"`
	Mismatch     *ReplayMismatch `json:"mismatch,omitempty"`
	Table        string          `json:"table,omitempty"` // 表里的状态和重放的不一样(说明)
	TableVersion int64           `json:"table_version"`
}

// ReplayMismatch: 第一处不一致。What = state / response / events / failed(记录是成功,重放失败了)/ snapshot。
type ReplayMismatch struct {
	Version   int64  `json:"version"`
	API       string `json:"api"`
	RequestID string `json:"request_id"`
	What      string `json:"what"`
	Want      string `json:"want"` // 记录里的(摘要 / 事件)
	Got       string `json:"got"`  // 重放的
}

// OK: 一致(没有停下的情况下,重放的每一条和表都一样)。
func (r *ReplayReport) OK() bool { return r.Mismatch == nil && r.Table == "" }

// Beginner: 开只读事务(*pgxpool.Pool / *pgx.Conn 都满足)。
type Beginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// storedOp: 操作记录的一行(读回来的)。
type storedOp struct {
	Version        int64
	API, RequestID string
	Input, Refs    []byte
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

// replayer: 能重放的 API(聚合命令)。
type replayer interface {
	replayStep(ctx context.Context, tx pgx.Tx, state json.RawMessage, schema int, op storedOp) ApplyResult
	canonical(state []byte, schema int) ([]byte, error)
	aggregateInfo() (name, keyColumn, rules string, schema int)
}

// Replay: 重放一份聚合(只读事务,REPEATABLE READ: 记录和表是同一个时刻的)。
func Replay(ctx context.Context, db Beginner, aggregateName, key string, opt ReplayOptions) (*ReplayReport, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ops, err := readOps(ctx, tx, aggregateName, key)
	if err != nil {
		return nil, err
	}
	rep := &ReplayReport{Aggregate: aggregateName, Key: key}
	if len(ops) == 0 {
		return nil, fmt.Errorf("no operation records for %s %s", aggregateName, key)
	}
	rep.Last = ops[len(ops)-1].Version
	// 起点
	var state json.RawMessage
	schema, start, from := 0, -1, 0
	switch {
	case opt.Base != nil:
		state, schema = opt.Base.State, opt.Base.Schema
		rep.Start = opt.Base.Version
		for from < len(ops) && ops[from].Version <= opt.Base.Version {
			from++
		}
	default:
		for i, op := range ops {
			if op.Snapshot != nil && (opt.From == 0 || op.Version <= opt.From) {
				start = i
			}
		}
		if start < 0 {
			return nil, fmt.Errorf("%s %s: no snapshot at or before version %d (snapshots: version 1 and every %d versions)", aggregateName, key, opt.From, SnapshotEvery)
		}
		if ops[start].Version == 1 { // 新建的那次: 从不存在开始,版本 1 也重新执行
			rep.Start, from = 0, start
		} else {
			state, schema, rep.Start, from = ops[start].Snapshot, ops[start].Schema, ops[start].Version, start+1
		}
	}
	if from < len(ops) && ops[from].Version != rep.Start+1 {
		return nil, fmt.Errorf("%s %s: operation records are not contiguous: start %d, next record %d", aggregateName, key, rep.Start, ops[from].Version)
	}
	var keyColumn string
	tableSchema := 0
	if start >= 0 && rep.Start > 0 { // 快照本身: 规范化之后的摘要 = 记录的状态摘要
		op := ops[start]
		r, ok := lookupReplayer(op.API)
		if !ok {
			return nil, fmt.Errorf("API %s (version %d) is not an aggregate command of this program", op.API, op.Version)
		}
		if _, _, _, cur := r.aggregateInfo(); cur == op.Schema {
			if b, err := r.canonical(op.Snapshot, op.Schema); err != nil || sha(b) != op.StateDigest {
				rep.Mismatch = &ReplayMismatch{Version: op.Version, API: op.API, RequestID: op.RequestID, What: "snapshot", Want: op.StateDigest, Got: digestOr(b, err)}
				return rep, nil
			}
		}
	}
	last := rep.Start
	for _, op := range ops[from:] {
		if op.Version != last+1 {
			return nil, fmt.Errorf("%s %s: operation records are not contiguous: %d after %d", aggregateName, key, op.Version, last)
		}
		r, ok := lookupReplayer(op.API)
		if !ok {
			return nil, fmt.Errorf("API %s (version %d) is not an aggregate command of this program", op.API, op.Version)
		}
		name, kc, rules, _ := r.aggregateInfo()
		if name != aggregateName {
			return nil, fmt.Errorf("API %s is a command of aggregate %s, not %s", op.API, name, aggregateName)
		}
		keyColumn = kc
		if rv := RulesVersion(rules); rv != op.RulesVersion && !opt.AnyRules {
			rep.Stopped, rep.StopReason = op.Version, fmt.Sprintf("rules version %s in the record, this program %s (--any-rules to go on)", op.RulesVersion, rv)
			break
		}
		res := r.replayStep(ctx, tx, state, schema, op)
		rep.Replayed++
		mm := func(what, want, got string) *ReplayMismatch {
			return &ReplayMismatch{Version: op.Version, API: op.API, RequestID: op.RequestID, What: what, Want: want, Got: got}
		}
		switch {
		case res.Internal != "":
			rep.Mismatch = mm("failed", "ok", "internal: "+res.Internal)
		case res.Reject != nil:
			rep.Mismatch = mm("failed", "ok", "rejected: "+res.Reject.Reason)
		case sha(res.State) != op.StateDigest:
			rep.Mismatch = mm("state", op.StateDigest, sha(res.State)+" "+string(res.State))
		case ResponseDigest(op.Version, res.Result, res.View) != op.ResponseDigest:
			rep.Mismatch = mm("response", op.ResponseDigest, ResponseDigest(op.Version, res.Result, res.View))
		case !sameEvents(op.Events, res.Events):
			rep.Mismatch = mm("events", string(op.Events), string(res.Events))
		}
		if rep.Mismatch != nil {
			return rep, nil
		}
		state, schema, last = res.State, res.Schema, op.Version
		tableSchema = res.Schema
	}
	if opt.NoTable || rep.Stopped != 0 || keyColumn == "" {
		return rep, nil
	}
	var cur []byte
	err = tx.QueryRow(ctx, "SELECT state::text, version, schema FROM "+ident(aggregateName)+" WHERE "+ident(keyColumn)+"::text = $1", key).Scan(&cur, &rep.TableVersion, &tableSchema)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		rep.Table = "the aggregate is not in the table"
	case err != nil:
		return nil, err
	case rep.TableVersion != last:
		rep.Table = fmt.Sprintf("table version %d, last record %d", rep.TableVersion, last)
	default:
		r, _ := lookupReplayer(ops[len(ops)-1].API)
		if b, err := r.canonical(cur, tableSchema); err != nil || !bytes.Equal(b, state) {
			rep.Table = fmt.Sprintf("table state %s, replayed %s", digestOr(b, err), sha(state))
		}
	}
	return rep, nil
}

func digestOr(b []byte, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return sha(b)
}

func lookupReplayer(api string) (replayer, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	r, ok := registry[api].(replayer)
	return r, ok
}

func readOps(ctx context.Context, tx pgx.Tx, agg, key string) ([]storedOp, error) {
	rows, err := tx.Query(ctx, `SELECT version, api, request_id::text, input::text, refs::text, seed, now, actor, rules_version, schema,
	state_digest, response_digest, events::text, snapshot::text FROM factory_agg_ops WHERE aggregate = $1 AND agg_key = $2 ORDER BY version`, agg, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedOp
	for rows.Next() {
		var op storedOp
		var input string
		var refs, events, snapshot *string
		var seed int64
		if err := rows.Scan(&op.Version, &op.API, &op.RequestID, &input, &refs, &seed, &op.Now, &op.Actor, &op.RulesVersion, &op.Schema,
			&op.StateDigest, &op.ResponseDigest, &events, &snapshot); err != nil {
			return nil, err
		}
		op.Input, op.Seed = []byte(input), uint64(seed)
		if refs != nil {
			op.Refs = []byte(*refs)
		}
		if events != nil {
			op.Events = []byte(*events)
		}
		if snapshot != nil {
			op.Snapshot = []byte(*snapshot)
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// replayStep: 记录的一条 → 纯函数(参考 = 记录里的值)。
func (c *Command[S, I, R]) replayStep(ctx context.Context, tx pgx.Tx, state json.RawMessage, schema int, op storedOp) ApplyResult {
	// ctx / tx: 重放的只读事务。参考不重新读(读到的是现在的数据,不是当时的): 用记录里的值
	env := aggregate.Env{Now: op.Now, Seed: op.Seed, Actor: op.Actor}
	return c.Apply(ApplyRequest{API: c.API, State: state, Schema: schema, Input: op.Input, Now: env.Now, Seed: env.Seed, Actor: env.Actor,
		Refs: op.Refs, Prepared: true}) // 记录里的 input 是预处理之后的(G6)
}

// canonical: 存下来的状态 → 规则的类型 → JSON(和写回时同样的字节)。
func (c *Command[S, I, R]) canonical(state []byte, schema int) ([]byte, error) {
	s, err := c.Aggregate.decode(state, schema)
	if err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

func (c *Command[S, I, R]) aggregateInfo() (string, string, string, int) {
	a := c.Aggregate
	return a.Name, a.KeyColumn, a.Rules, a.Schema
}

// ResponseDigest: 操作记录的响应摘要(sha256(存下来的响应的 JSON))。验收的模型用同一个函数预测。
func ResponseDigest(version int64, result, view json.RawMessage) string {
	b, err := json.Marshal(storedResponse{Version: version, Result: result, View: view})
	if err != nil {
		return "error: " + err.Error()
	}
	return sha(b)
}

// sameEvents: 事件按 JSON 的值比较(jsonb 会重排键);null 和空 = 没有。
func sameEvents(a, b []byte) bool {
	empty := func(x []byte) bool { s := string(bytes.TrimSpace(x)); return s == "" || s == "null" || s == "[]" }
	if empty(a) || empty(b) {
		return empty(a) && empty(b)
	}
	var x, y any
	da, db := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	da.UseNumber()
	db.UseNumber()
	if da.Decode(&x) != nil || db.Decode(&y) != nil {
		return bytes.Equal(a, b)
	}
	return jsonEqual(x, y)
}

func jsonEqual(x, y any) bool {
	switch a := x.(type) {
	case map[string]any:
		b, ok := y.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			if w, ok := b[k]; !ok || !jsonEqual(v, w) {
				return false
			}
		}
		return true
	case []any:
		b, ok := y.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !jsonEqual(a[i], b[i]) {
				return false
			}
		}
		return true
	default:
		return x == y
	}
}

// ---------------------------------------------------------------------------
// 测试入口(验收用;只在 FACTORY_TEST_FAULTS=1 时响应)
// ---------------------------------------------------------------------------

// ReplayTestPath: 重放的测试入口(POST ReplayTestRequest → ReplayReport)。
const ReplayTestPath = "/factory.test/aggregate-replay"

// ReplayTestRequest: 测试入口的请求。
type ReplayTestRequest struct {
	Aggregate string        `json:"aggregate"`
	Key       string        `json:"key"`
	Options   ReplayOptions `json:"options"`
}

// ReplayTestHandler: 测试环境(FACTORY_TEST_FAULTS=1)的重放入口。生产环境 404(生产用服务器的子命令 agg-replay)。
func ReplayTestHandler(db Beginner) http.Handler {
	enabled := txn.TestFaultsEnabled()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req ReplayTestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rep, err := Replay(r.Context(), db, req.Aggregate, req.Key, req.Options)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rep)
	})
}
