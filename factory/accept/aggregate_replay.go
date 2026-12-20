package accept

// 聚合(R7-3)的验收: 确定性(§7.4)、操作记录的内容、重放(§6.4 / §7.4)、悲观锁(⚖️ A1)。
//   - 确定性: 每个例子经过测试入口执行 DeterminismRuns 次,结果(新状态、结果、视图、事件、拒绝)逐字节相同。
//   - 操作记录: 状态差分的模型预测每一行(输入、参考的值、种子、现在、登录者、结构版本、状态摘要、响应摘要、事件、快照),
//     每个请求之后逐字段比较。
//   - 重放: 状态差分、故障注入(成功的例子)、并发之后,每个有操作记录的键从起点重放(服务器的 aggexec.ReplayTestPath):
//     每一步的状态摘要、响应摘要、事件 + 表里的状态都一致。有参考的命令再做一次: 先删掉参考的数据(表的参考的行、
//     参考的聚合的行),重放仍然一致(用记录里的参考的值,不重新读)。
//   - 悲观锁: 别的事务以 FOR KEY SHARE 锁着这一行时,请求要等(SELECT … FOR UPDATE 和它冲突);不等 = 读聚合时没有加锁。
//     只靠「同一个键同时 N 个」抓不稳: 没有锁时写回的 WHERE version = 旧版本 仍然挡住丢失的更新,只是冲突的请求变成
//     ABORTED,出不出现取决于时机。FOR KEY SHARE 和 UPDATE(不改键的列: FOR NO KEY UPDATE)不冲突,所以只有读的那一步加了
//     FOR UPDATE(或者 FOR SHARE 以上)时请求才会等。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/testkit"

	"apifactory/factory/ir"
)

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// deterministic: 测试入口再执行 DeterminismRuns - 1 次,响应逐字节相同。"" = 相同。
func (e *aggEnv) deterministic(ar aggexec.ApplyRequest) (string, error) {
	var first []byte
	for i := 1; i <= testkit.DeterminismRuns; i++ {
		b, err := e.applyRaw(ar)
		if err != nil {
			return "", err
		}
		if i == 1 {
			first = b
		} else if !bytes.Equal(b, first) {
			return fmt.Sprintf("纯函数不确定: 同一个例子第 %d 次的结果和第 1 次不同(map 的遍历顺序?env.Rand() 以外的随机来源?)\n 第 1 次: %s\n 第 %d 次: %s", i, first, i, b), nil
		}
	}
	return "", nil
}

func (e *aggEnv) applyRaw(ar aggexec.ApplyRequest) ([]byte, error) {
	b, _ := json.Marshal(ar)
	resp, err := http.Post(e.base+aggexec.TestPath, "application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("测试入口 %s: %d %s", aggexec.TestPath, resp.StatusCode, raw)
	}
	return raw, nil
}

// ---------------------------------------------------------------------------
// 操作记录的内容
// ---------------------------------------------------------------------------

type dbOp struct {
	key, api, rid, input, actor, rules, stateDigest, respDigest string
	version                                                     int64
	refs, events, snapshot                                      *string
	seed                                                        int64
	now                                                         time.Time
	schema                                                      int
}

// compareOps: 数据库的操作记录 = 模型预测的(按 键 + 版本)。
func (e *aggEnv) compareOps() []string {
	rows, err := e.conn.Query(e.ctx, `SELECT agg_key, version, api, request_id::text, input::text, refs::text, seed, now, actor, rules_version, schema,
	state_digest, response_digest, events::text, snapshot::text FROM factory_agg_ops WHERE aggregate = $1`, e.x.Name)
	if err != nil {
		return []string{err.Error()}
	}
	got := map[string]dbOp{}
	for rows.Next() {
		var o dbOp
		if err := rows.Scan(&o.key, &o.version, &o.api, &o.rid, &o.input, &o.refs, &o.seed, &o.now, &o.actor, &o.rules, &o.schema,
			&o.stateDigest, &o.respDigest, &o.events, &o.snapshot); err != nil {
			rows.Close()
			return []string{err.Error()}
		}
		got[fmt.Sprintf("%s\x00%d", o.key, o.version)] = o
	}
	rows.Close()
	var p []string
	for _, w := range e.opRows {
		g, ok := got[fmt.Sprintf("%s\x00%d", w.key, w.version)]
		if !ok {
			p = append(p, fmt.Sprintf("操作记录: 键 %s 版本 %d 没有", w.key, w.version))
			continue
		}
		where := fmt.Sprintf("操作记录(键 %s 版本 %d)", w.key, w.version)
		diff := func(what string, gv, wv any) {
			p = append(p, fmt.Sprintf("%s 的 %s: %v, 模型 %v", where, what, gv, wv))
		}
		switch {
		case g.api != w.api:
			diff("API", g.api, w.api)
		case g.rid != w.rid:
			diff("请求编号", g.rid, w.rid)
		case !sameJSON([]byte(g.input), []byte(w.input)):
			diff("输入", g.input, w.input)
		case !sameNullable(g.refs, w.refs):
			diff("参考的值", deref(g.refs), string(w.refs))
		case uint64(g.seed) != w.seed:
			diff("种子", uint64(g.seed), w.seed)
		case !g.now.Equal(w.now):
			diff("现在", g.now.UTC().Format(time.RFC3339Nano), w.now.UTC().Format(time.RFC3339Nano))
		case g.actor != w.actor:
			diff("登录者", g.actor, w.actor)
		case g.schema != w.schema:
			diff("结构版本", g.schema, w.schema)
		case g.rules == "":
			diff("规则的版本", "(空)", "非空")
		case g.stateDigest != w.stateDigest:
			diff("状态摘要", g.stateDigest, w.stateDigest)
		case g.respDigest != w.respDigest:
			diff("响应摘要", g.respDigest, w.respDigest)
		case !sameNullable(g.events, w.events):
			diff("事件", deref(g.events), string(w.events))
		case (g.snapshot == nil) != (w.snapshot == nil) || (w.snapshot != nil && !sameJSON([]byte(*g.snapshot), w.snapshot)):
			diff("快照", deref(g.snapshot), string(w.snapshot))
		}
		if len(p) > 3 {
			break
		}
	}
	return p
}

func deref(s *string) string {
	if s == nil {
		return "NULL"
	}
	return *s
}

// sameNullable: 数据库的 jsonb(NULL = nil)和模型的 JSON(nil / null / [] = 没有)。
func sameNullable(g *string, w json.RawMessage) bool {
	empty := func(s string) bool { s = strings.TrimSpace(s); return s == "" || s == "null" || s == "[]" }
	if g == nil || empty(*g) {
		return empty(string(w))
	}
	return sameJSON([]byte(*g), w)
}

// ---------------------------------------------------------------------------
// 重放
// ---------------------------------------------------------------------------

// replayCheck: 每个有操作记录的键重放一遍(起点: 直接写进表的 = 那份状态;执行器新建的 = 版本 1 的快照)。
// 有参考的命令: 再删掉参考的数据重放一遍(不比较表);之后清空(模型也清空),调用方的下一步从 reset 开始。
func (e *aggEnv) replayCheck() []string {
	keys, err := e.opKeys()
	if err != nil {
		return []string{err.Error()}
	}
	if len(keys) == 0 {
		return []string{"重放: 没有操作记录"}
	}
	p := e.replayKeys(keys, false, "")
	if len(p) > 0 || len(e.x.Refs) == 0 {
		return p
	}
	// 参考的数据变了(删掉): 重放用记录里的值,结果不变
	for _, t := range e.refTables() {
		if _, err := e.conn.Exec(e.ctx, "DELETE FROM "+pgx.Identifier{t}.Sanitize()); err != nil {
			return []string{err.Error()}
		}
	}
	for _, ref := range e.x.Refs {
		if ref.Ref != nil {
			if _, err := e.conn.Exec(e.ctx, "DELETE FROM "+pgx.Identifier{ref.Ref.Name}.Sanitize()); err != nil {
				return []string{err.Error()}
			}
		}
	}
	p = e.replayKeys(keys, true, "删掉参考的数据之后")
	if err := e.reset(); err != nil {
		p = append(p, err.Error())
	}
	if err := e.allRefRows(); err != nil {
		p = append(p, err.Error())
	}
	return p
}

func (e *aggEnv) opKeys() ([]string, error) {
	rows, err := e.conn.Query(e.ctx, "SELECT DISTINCT agg_key FROM factory_agg_ops WHERE aggregate = $1", e.x.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, rows.Err()
}

func (e *aggEnv) replayKeys(keys []string, noTable bool, label string) []string {
	var p []string
	for _, k := range keys {
		opt := aggexec.ReplayOptions{From: 1, NoTable: noTable}
		if b := e.starts[k]; b != nil {
			opt.Base = &aggexec.ReplayBase{Version: b.version, Schema: b.schema, State: b.state}
		}
		rep, err := e.replay(k, opt)
		switch {
		case err != nil:
			p = append(p, fmt.Sprintf("重放%s 键 %s: %v", label, k, err))
		case rep.Stopped != 0:
			p = append(p, fmt.Sprintf("重放%s 键 %s: 在版本 %d 停下(%s)", label, k, rep.Stopped, rep.StopReason))
		case rep.Mismatch != nil:
			m := rep.Mismatch
			p = append(p, fmt.Sprintf("重放%s 键 %s: 版本 %d(%s)的 %s 不一致: 记录 %s, 重放 %s", label, k, m.Version, m.API, m.What, m.Want, m.Got))
		case rep.Table != "":
			p = append(p, fmt.Sprintf("重放%s 键 %s: %s", label, k, rep.Table))
		case rep.Replayed != int(rep.Last-rep.Start):
			p = append(p, fmt.Sprintf("重放%s 键 %s: 重放了 %d 条, 记录 %d → %d", label, k, rep.Replayed, rep.Start, rep.Last))
		}
		if len(p) >= 3 {
			break
		}
	}
	return p
}

func (e *aggEnv) replay(key string, opt aggexec.ReplayOptions) (*aggexec.ReplayReport, error) {
	b, _ := json.Marshal(aggexec.ReplayTestRequest{Aggregate: e.x.Name, Key: key, Options: opt})
	resp, err := http.Post(e.base+aggexec.ReplayTestPath, "application/json", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %d %s", aggexec.ReplayTestPath, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var rep aggexec.ReplayReport
	return &rep, json.Unmarshal(raw, &rep)
}

// ---------------------------------------------------------------------------
// 悲观锁
// ---------------------------------------------------------------------------

// pessimistic: 另一个事务以 FOR KEY SHARE 锁着这一行 → 请求要等;放开之后正常执行。
func (e *aggEnv) pessimistic(ex ir.AggExample) []string {
	a := e.exampleReq(ex)
	if err := e.loadBefore(a.key, ex.Before); err != nil {
		return []string{err.Error()}
	}
	if e.rows[a.key] == nil { // 被锁的键要存在
		o, err := e.predict(a)
		if err != nil {
			return []string{err.Error()}
		}
		if q := e.check(a, o, e.send(a)); len(q) > 0 {
			return append([]string{"准备:"}, q...)
		}
		a.rid = e.newRID()
	}
	o, err := e.predict(a)
	if err != nil {
		return []string{err.Error()}
	}
	tx, err := e.conn.Begin(e.ctx)
	if err != nil {
		return []string{err.Error()}
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, "SELECT 1 FROM "+e.table()+" WHERE "+pgx.Identifier{e.x.KeyColumn}.Sanitize()+" = $1 FOR KEY SHARE", e.keyArg(a.key)); err != nil {
		return []string{err.Error()}
	}
	done := make(chan reply, 1)
	go func() { done <- e.send(a) }()
	var p []string
	var got reply
	early := false
	select {
	case got = <-done:
		early = true
		p = append(p, fmt.Sprintf("别的事务以 FOR KEY SHARE 锁着这一行时请求没有等(%s %s): 读聚合时没有 SELECT … FOR UPDATE(⚖️ A1 悲观锁)", got.code, got.reason))
	case <-time.After(700 * time.Millisecond):
	}
	_ = tx.Rollback(e.ctx)
	if !early {
		select {
		case got = <-done:
		case <-time.After(15 * time.Second):
			return append(p, "放开锁之后 15 秒请求还没有返回")
		}
	}
	if q := e.check(a, o, got); len(q) > 0 {
		return append(p, q...)
	}
	return append(p, e.compare()...)
}
