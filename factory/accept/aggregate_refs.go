package accept

// 聚合(R7-2)的验收: 参考(§3.4)、发出(outbox,R4 的契约)、聚合消息处理(§6.3)。
//   - 参考: 表的参考 = 这里独立地按键读(to_jsonb,和运行时同一种表示);聚合的参考 = 读那份聚合的状态 + 测试入口算它的视图。
//     参考模型(测试入口)收到同样的值。例子的 参考 = 表的行写进表(jsonb_populate_record);聚合的参考的值是视图,
//     从视图造不出状态 → 那个例子只验证纯函数(测试入口)。
//   - 发出: 成功时 outbox 新增的行 = 纯函数的事件(类型、data 逐字段相等),data 满足契约的 proto 规则;失败时一行都没有。
//   - 聚合消息处理: 例子经过消息的进程内投递(consume 的测试入口);同一个去重值再来一次(不同的消息 id)= 不再执行;
//     同一个去重值、不同的内容 = 毒消息;故障注入的每一步失败都什么都不留。

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/MIERAI/api-factory/runtime/aggexec"

	"apifactory/factory/ir"
	"apifactory/factory/protoload"
)

// refTables: 表的参考读的表(例子的行写进去;reset 时清空)。
func (e *aggEnv) refTables() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range e.x.Refs {
		if r.Ref == nil && !seen[r.Table] {
			seen[r.Table] = true
			out = append(out, r.Table)
		}
	}
	return out
}

// hasAggRefValue: 例子给了另一种聚合的参考的值(视图)→ 只验证纯函数。
func (e *aggEnv) hasAggRefValue(ex ir.AggExample) bool {
	for _, r := range e.x.Refs {
		if r.Ref != nil && ex.Refs[r.Name] != nil {
			return true
		}
	}
	return false
}

// putRefRows: 例子的表的参考的行写进表(主键冲突 = 保留先写的)。
func (e *aggEnv) putRefRows(refs map[string]any) error {
	for _, r := range e.x.Refs {
		v := refs[r.Name]
		if r.Ref != nil || v == nil {
			continue
		}
		t := pgx.Identifier{r.Table}.Sanitize()
		row, err := e.fillNotNull(r.Table, v)
		if err != nil {
			return err
		}
		if _, err := e.conn.Exec(e.ctx, "INSERT INTO "+t+" SELECT * FROM jsonb_populate_record(NULL::"+t+", $1::jsonb) ON CONFLICT DO NOTHING", string(jsonOf(row))); err != nil {
			return fmt.Errorf("参考 %s 的行写不进表 %s: %w", r.Name, r.Table, err)
		}
	}
	return nil
}

// allRefRows: 清空表的参考的表,写进全部例子的行(主键冲突 = 先写的;变体的输入 = 找不到)。
func (e *aggEnv) allRefRows() error {
	if err := e.clearRefTables(); err != nil {
		return err
	}
	e.follow = nil
	for _, ex := range e.x.Examples {
		if err := e.putRefRows(ex.Refs); err != nil {
			return err
		}
	}
	return nil
}

// followCols: 键 = 登录者 时,表的参考里「属于登录者」的列: 某个例子的参考的行里这一列的值 = 那个例子的登录者
// (例: 预约记录的 user_id)。参考的键的列不算(参考按输入读,换了就读不到)。
func (e *aggEnv) followCols() []tableCol {
	if e.x.Key != "$actor" {
		return nil
	}
	seen := map[tableCol]bool{}
	var out []tableCol
	for _, ex := range e.x.Examples {
		if ex.Actor == "" {
			continue
		}
		for _, r := range e.x.Refs {
			row, ok := ex.Refs[r.Name].(map[string]any)
			if r.Ref != nil || !ok {
				continue
			}
			keyCol := map[string]bool{}
			for _, c := range r.Columns {
				keyCol[c] = true
			}
			for col, v := range row {
				tc := tableCol{r.Table, col}
				if s, isStr := v.(string); isStr && s == ex.Actor && !keyCol[col] && !seen[tc] {
					seen[tc] = true
					out = append(out, tc)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].table+"."+out[i].col < out[j].table+"."+out[j].col })
	return out
}

type tableCol struct{ table, col string }

// followActor: 键 = 登录者 的差分: 生成的键(k1 …)就是登录者,例子的参考的行写的是例子的登录者
// (user-1 …),「这条记录是不是本人的」这种规则永远不成立,差分造不出成功。发请求之前把 followCols 里等于例子的登录者
// (或者上一次换成的登录者)的值换成这个请求的登录者: 例子里属于登录者的行跟着登录者走,别人的行(值不是例子的登录者)不动。
// 参考模型照样从数据库读(refsOf),所以预测和服务器看到的是同一份。
func (e *aggEnv) followActor(to string) error {
	cols := e.followCols()
	if to == "" || len(cols) == 0 {
		return nil
	}
	if e.follow == nil {
		e.follow = map[string]bool{}
		for _, ex := range e.x.Examples {
			if ex.Actor != "" {
				e.follow[ex.Actor] = true
			}
		}
	}
	var from []string
	for a := range e.follow {
		if a != to {
			from = append(from, a)
		}
	}
	if len(from) > 0 {
		for _, c := range cols {
			if _, err := e.conn.Exec(e.ctx, "UPDATE "+pgx.Identifier{c.table}.Sanitize()+" SET "+pgx.Identifier{c.col}.Sanitize()+" = $1 WHERE "+
				pgx.Identifier{c.col}.Sanitize()+" = ANY($2)", to, from); err != nil {
				return fmt.Errorf("参考 %s.%s 换成登录者 %s: %w", c.table, c.col, to, err)
			}
		}
	}
	e.follow = map[string]bool{to: true}
	return nil
}

// pureExample: 例子直接经过测试入口(纯函数;参考 = 例子写的值)。和生成的单元测试同一个判断。
func (e *aggEnv) pureExample(ex ir.AggExample) (bool, string) {
	if ex.Error == "NOT_FOUND" { // 聚合不存在: 纯函数不执行
		return true, ""
	}
	now, _ := time.Parse(time.RFC3339Nano, ex.Now)
	ar := aggexec.ApplyRequest{API: e.api.Method, Input: json.RawMessage(e.input(ex.Request)), Now: now, Seed: ex.Seed, Actor: ex.Actor}
	if ex.Before != nil {
		ar.State, ar.Schema = jsonOf(ex.Before), ex.BeforeSchema
	}
	if ex.Refs != nil {
		ar.Refs = jsonOf(ex.Refs)
	}
	res, err := e.applyReq(ar)
	if err != nil {
		return false, err.Error()
	}
	// 确定性(§7.4): 同一个例子再执行 DeterminismRuns - 1 次,测试入口的结果逐字节相同(map 的遍历顺序、遗漏的随机来源)
	if msg, err := e.deterministic(ar); err != nil {
		return false, err.Error()
	} else if msg != "" {
		return false, msg
	}
	if res.Internal != "" {
		return false, "纯函数: " + res.Internal
	}
	switch ex.Error {
	case aggexec.ReasonStateTooLarge:
		if res.Reject != nil {
			return false, "纯函数拒绝了: " + res.Reject.Reason
		}
		return true, ""
	case "":
		if res.Reject != nil {
			return false, "纯函数拒绝了: " + res.Reject.Reason
		}
	default:
		if res.Reject == nil || res.Reject.Reason != ex.Error {
			return false, fmt.Sprintf("纯函数: 想要拒绝 %s, 结果 %+v", ex.Error, res.Reject)
		}
		return true, ""
	}
	var p []string
	sub := func(what string, want any, got json.RawMessage) {
		if want == nil {
			return
		}
		var g any
		_ = json.Unmarshal(got, &g)
		if msg := match(what, normalizeExample(want), g, nil); msg != "" {
			p = append(p, "纯函数 "+msg+" (got "+string(got)+")")
		}
	}
	sub("结果", ex.Result, res.Result)
	sub("视图", ex.View, res.View)
	if ex.After != nil && !sameJSON(res.State, jsonOf(ex.After)) {
		p = append(p, fmt.Sprintf("纯函数 之后 %s, 想要 %s", res.State, jsonOf(ex.After)))
	}
	if ex.EmitsSet {
		var got []aggEvent
		_ = json.Unmarshal(res.Events, &got)
		if len(got) != len(ex.Emits) {
			p = append(p, fmt.Sprintf("纯函数 发出 %d 条, 想要 %d 条", len(got), len(ex.Emits)))
		} else {
			for i, w := range ex.Emits {
				var g any
				_ = json.Unmarshal(got[i].Data, &g)
				if got[i].Type != w.Type {
					p = append(p, fmt.Sprintf("纯函数 发出[%d] %s, 想要 %s", i, got[i].Type, w.Type))
				} else if msg := match("发出 "+w.Type, normalizeExample(w.Data), g, nil); msg != "" {
					p = append(p, "纯函数 "+msg)
				}
			}
		}
	}
	return len(p) == 0, strings.Join(p, "; ")
}

// fillNotNull: 例子的行没写的 NOT NULL(没有默认值)的列 → 类型的零值(例子只写规则用到的列)。
func (e *aggEnv) fillNotNull(table string, v any) (map[string]any, error) {
	row, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("参考的表 %s 的值要写成 { 列: 值 }", table)
	}
	out := map[string]any{}
	for k, x := range row {
		out[k] = x
	}
	rs, err := e.conn.Query(e.ctx, `SELECT column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1 AND is_nullable = 'NO' AND column_default IS NULL`, table)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var col, typ string
		if err := rs.Scan(&col, &typ); err != nil {
			return nil, err
		}
		if _, ok := out[col]; ok {
			continue
		}
		switch {
		case strings.Contains(typ, "timestamp"):
			out[col] = "2000-01-01T00:00:00Z"
		case typ == "date":
			out[col] = "2000-01-01"
		case typ == "boolean":
			out[col] = false
		case typ == "text" || strings.Contains(typ, "char"):
			out[col] = ""
		case typ == "jsonb" || typ == "json":
			out[col] = map[string]any{}
		case typ == "uuid":
			out[col] = "00000000-0000-0000-0000-000000000000"
		default:
			out[col] = 0
		}
	}
	return out, rs.Err()
}

// clearRefTables: 清空表的参考的表。
func (e *aggEnv) clearRefTables() error {
	for _, t := range e.refTables() {
		if _, err := e.conn.Exec(e.ctx, "DELETE FROM "+pgx.Identifier{t}.Sanitize()); err != nil {
			return err
		}
	}
	return nil
}

// refsOf: 一个请求的参考的值({名字: 值 | null};和运行时同一种读法)。
func (e *aggEnv) refsOf(r aggReq) (json.RawMessage, error) {
	if len(e.x.Refs) == 0 {
		return nil, nil
	}
	var in map[string]any
	dec := json.NewDecoder(strings.NewReader(e.input(r.req)))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, err
	}
	arg := func(name string) any {
		if n, ok := in[name].(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				return i
			}
		}
		return in[name]
	}
	out := map[string]json.RawMessage{}
	for _, ref := range e.x.Refs {
		var v json.RawMessage
		if ref.Ref == nil {
			var where []string
			var args []any
			for i, c := range ref.Columns {
				where = append(where, fmt.Sprintf("%s = $%d", pgx.Identifier{c}.Sanitize(), i+1))
				args = append(args, arg(ref.Inputs[i]))
			}
			var row string
			err := e.conn.QueryRow(e.ctx, "SELECT to_jsonb(t)::text FROM "+pgx.Identifier{ref.Table}.Sanitize()+" t WHERE "+strings.Join(where, " AND "), args...).Scan(&row)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				return nil, err
			default:
				v = json.RawMessage(row)
			}
		} else {
			var state string
			var schema int
			err := e.conn.QueryRow(e.ctx, "SELECT state::text, schema FROM "+pgx.Identifier{ref.Ref.Name}.Sanitize()+" WHERE "+pgx.Identifier{ref.Ref.KeyColumn}.Sanitize()+"::text = $1",
				fmt.Sprint(arg(ref.Inputs[0]))).Scan(&state, &schema)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				return nil, err
			default:
				res, err := e.applyReq(aggexec.ApplyRequest{API: e.api.Method, RefView: ref.Name, State: json.RawMessage(state), Schema: schema, Now: r.now, Seed: r.seed, Actor: r.actor})
				if err != nil {
					return nil, err
				}
				if res.Internal != "" {
					return nil, fmt.Errorf("参考 %s 的视图: %s", ref.Name, res.Internal)
				}
				v = res.View
			}
		}
		if v == nil {
			v = json.RawMessage("null")
		}
		out[ref.Name] = v
	}
	return json.Marshal(out)
}

// ensureAggRefRows: 例子参考了同一种聚合的另一份(值不是 null)→ 在那个键上放一份状态(例子里的 之前 / 之后),
// 故障注入、并发测试用的成功的例子才走得到成功。参考模型照样从数据库读(refsOf),所以放什么状态都一致。
func (e *aggEnv) ensureAggRefRows(key string) error {
	ex := e.lastEx
	if ex == nil {
		return nil
	}
	var state any
	for _, x := range e.x.Examples {
		before := x.Before
		if x.BeforeSchema > 0 { // 旧的结构版本的状态: 不当成当前版本的放
			before = nil
		}
		for _, v := range []any{before, x.After} {
			if state == nil && v != nil {
				state = v
			}
		}
	}
	for _, ref := range e.x.Refs {
		if ref.Ref == nil || ref.Ref.Name != e.x.Name || ex.Refs[ref.Name] == nil || state == nil {
			continue
		}
		k := aggKeyText(ex.Request[ref.Inputs[0]])
		if k == "" || k == key || e.rows[k] != nil {
			continue
		}
		if err := e.putNew(k, jsonOf(state), e.x.Schema); err != nil {
			return err
		}
	}
	return nil
}

// refInputVariant: 差分: 参考同一种聚合的输入,一半换成已有的键(否则几乎都是 找不到)。
func (e *aggEnv) refInputVariant(req map[string]any) map[string]any {
	existing := sortedRows(e.rows)
	for _, ref := range e.x.Refs {
		if ref.Ref == nil || ref.Ref.Name != e.x.Name || len(existing) == 0 || e.rnd.Intn(2) == 0 {
			continue
		}
		out := map[string]any{}
		for k, v := range req {
			out[k] = v
		}
		k := existing[e.rnd.Intn(len(existing))]
		if e.x.KeyType == "bigint" {
			n, _ := strconv.ParseInt(k, 10, 64)
			out[ref.Inputs[0]] = n
		} else {
			out[ref.Inputs[0]] = k
		}
		req = out
	}
	return req
}

// ---------------------------------------------------------------------------
// 发出
// ---------------------------------------------------------------------------

type aggEvent struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// emitsOn: 有发出(或者是消息处理器)= 要看 outbox。
func (e *aggEnv) emitsOn() bool { return len(e.x.Emits) > 0 || e.x.Kind == "message" }

// outboxNew: 上次之后 outbox 新增的行。
func (e *aggEnv) outboxNew() ([]outRow, error) {
	if e.msg == nil {
		return nil, nil
	}
	return e.msg.newRows()
}

// checkEvents: outbox 新增的行 = 想要的事件(类型、data 的值相等),data 满足契约的 proto 规则。
func (e *aggEnv) checkEvents(want []aggEvent) []string {
	if e.msg == nil {
		return nil
	}
	rows, err := e.outboxNew()
	if err != nil {
		return []string{err.Error()}
	}
	if len(rows) != len(want) {
		var types []string
		for _, r := range rows {
			types = append(types, r.Type)
		}
		return []string{fmt.Sprintf("outbox 新增 %d 行 %v, 想要 %d 条", len(rows), types, len(want))}
	}
	var p []string
	for i, w := range want {
		g := rows[i]
		data, _ := json.Marshal(g.Data)
		if g.Type != w.Type || !sameJSON(data, w.Data) {
			p = append(p, fmt.Sprintf("outbox 第 %d 行 %s %s, 想要 %s %s", i+1, g.Type, data, w.Type, w.Data))
			continue
		}
		if msg := e.contractValid(g.Type, data); msg != "" {
			p = append(p, fmt.Sprintf("outbox 第 %d 行 %s: 违反契约: %s", i+1, g.Type, msg))
		}
	}
	return p
}

// contractValid: data 按契约的 proto 消息(protojson + protovalidate)合法。"" = 合法。
func (e *aggEnv) contractValid(typ string, data []byte) string {
	var ct *ir.Contract
	for i := range e.api.Command.Contracts {
		if e.api.Command.Contracts[i].Type == typ {
			ct = &e.api.Command.Contracts[i]
		}
	}
	if ct == nil {
		return "没有这个契约"
	}
	md, err := e.contractMsg(ct.Message.Name)
	if err != nil {
		return err.Error()
	}
	msg := dynamicpb.NewMessage(md)
	if err := protojson.Unmarshal(data, msg); err != nil {
		return err.Error()
	}
	if err := protovalidate.Validate(msg); err != nil {
		return err.Error()
	}
	return ""
}

func (e *aggEnv) contractMsg(name string) (protoreflect.MessageDescriptor, error) {
	files, err := protoload.Load()
	if err != nil {
		return nil, err
	}
	d, err := files.FindDescriptorByName(protoreflect.FullName(e.api.ProtoPackage + "." + name))
	if err != nil {
		return nil, err
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s is not a message", name)
	}
	return md, nil
}

// exampleEvents: 例子的 发出(子集比较)。
func (e *aggEnv) exampleEvents(ex ir.AggExample) []string {
	if e.msg == nil || !ex.EmitsSet {
		return nil
	}
	rows, err := e.outboxNew()
	if err != nil {
		return []string{err.Error()}
	}
	if len(rows) != len(ex.Emits) {
		return []string{fmt.Sprintf("发出: outbox 新增 %d 行, 想要 %d 条", len(rows), len(ex.Emits))}
	}
	var p []string
	for i, w := range ex.Emits {
		g := rows[i]
		data, _ := json.Marshal(g.Data)
		if g.Type != w.Type {
			p = append(p, fmt.Sprintf("发出[%d]: 类型 %s, 想要 %s", i, g.Type, w.Type))
			continue
		}
		var gv any
		_ = json.Unmarshal(data, &gv)
		if msg := match("发出 "+w.Type, normalizeExample(w.Data), gv, nil); msg != "" {
			p = append(p, msg+" (got "+string(data)+")")
		}
		if msg := e.contractValid(g.Type, data); msg != "" {
			p = append(p, fmt.Sprintf("发出 %s: 违反契约: %s", g.Type, msg))
		}
	}
	return p
}

// ---------------------------------------------------------------------------
// 聚合消息处理
// ---------------------------------------------------------------------------

// dedupValue: 消息的去重字段的值。
func (e *aggEnv) dedupValue(req map[string]any) string {
	return aggKeyText(req[e.x.Dedup])
}

// deliverReq: 一条消息(新的消息 id)经过进程内投递。
func (e *aggEnv) deliverReq(r aggReq) (delivered, error) {
	data := map[string]any{}
	for k, v := range r.req {
		data[k] = v
	}
	e.seq++
	id := fmt.Sprintf("00000000-0000-7000-8000-%012d", e.seq)
	return e.msg.deliver(e.msg.envelope(id, data), r.now.UTC().Format(time.RFC3339Nano), r.fault)
}

// messageExample: 聚合消息处理的一个例子: 投递 → 业务结果 / 状态 / outbox;同一个去重值再来 = 不再执行;不同的内容 = 毒消息。
func (e *aggEnv) messageExample(ex ir.AggExample) (bool, string) {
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
	got, err := e.deliverReq(r)
	if err != nil {
		return false, err.Error()
	}
	var p []string
	wantOutcome, wantBusiness := "ok", ""
	switch ex.Error {
	case "":
	case "NOT_FOUND":
		wantOutcome = "poison"
	default:
		wantBusiness = "rejected:" + ex.Error
	}
	if got.Outcome != wantOutcome || got.Business != wantBusiness {
		return false, fmt.Sprintf("投递: %s %q(%s), 想要 %s %q", got.Outcome, got.Business, got.Error, wantOutcome, wantBusiness)
	}
	st, err := e.read()
	if err != nil {
		return false, err.Error()
	}
	row, exists := st.rows[r.key]
	switch {
	case ex.Unchanged || ex.Error != "":
		if ex.Before != nil && (!exists || row.version != 1 || !sameJSON(row.state, jsonOf(ex.Before))) {
			p = append(p, fmt.Sprintf("之后: 想要 不变, 数据库 %s (version %d)", row.state, row.version))
		}
		if ex.Before == nil && exists {
			p = append(p, "之后: 想要 不存在, 数据库里有")
		}
	case ex.After != nil:
		if !exists || !sameJSON(row.state, jsonOf(ex.After)) {
			p = append(p, fmt.Sprintf("之后: 数据库 %s, 想要 %s", row.state, jsonOf(ex.After)))
		}
	}
	p = append(p, e.exampleEvents(ex)...)
	if ex.Error == "NOT_FOUND" {
		return len(p) == 0, strings.Join(p, "; ")
	}
	// 同一个去重值、新的消息 id → 不再执行(状态、outbox 不变),确认
	again, err := e.deliverReq(r)
	if err != nil {
		return false, err.Error()
	}
	if again.Outcome != "ok" {
		p = append(p, fmt.Sprintf("同一个 %s 再来: %s(%s), 想要 ok", e.x.Dedup, again.Outcome, again.Error))
	}
	if st2, err := e.read(); err == nil && (!reflect.DeepEqual(st2.rows, st.rows) || st2.ops != st.ops) {
		p = append(p, fmt.Sprintf("同一个 %s 再来: 又执行了一次", e.x.Dedup))
	}
	if rows, _ := e.outboxNew(); len(rows) > 0 {
		p = append(p, fmt.Sprintf("同一个 %s 再来: 又发出了 %d 条", e.x.Dedup, len(rows)))
	}
	// 同一个去重值、不同的内容 → 毒消息
	if v := e.otherContent(r); v != nil {
		bad, err := e.deliverReq(*v)
		if err != nil {
			return false, err.Error()
		}
		if bad.Outcome != "poison" {
			p = append(p, fmt.Sprintf("同一个 %s、不同的内容: %s, 想要 poison", e.x.Dedup, bad.Outcome))
		}
	}
	return len(p) == 0, strings.Join(p, "; ")
}

// otherContent: 同一个去重值、同一个键、别的输入(合法的)。
func (e *aggEnv) otherContent(r aggReq) *aggReq {
	for _, name := range e.x.Inputs {
		if name == e.x.Dedup || name == e.x.Key {
			continue
		}
		f := e.api.Request.Field(name)
		if f == nil {
			continue
		}
		req := map[string]any{}
		for k, v := range r.req {
			req[k] = v
		}
		switch f.Kind {
		case "int32", "int64", "uint32", "uint64":
			n, _ := strconv.ParseInt(fmt.Sprint(req[name]), 10, 64)
			req[name] = n + 1
		case "string":
			req[name] = fmt.Sprint(req[name]) + "x"
		default:
			continue
		}
		if bad, err := e.val.invalid(req); err != nil || bad {
			continue
		}
		v := r
		v.req = req
		return &v
	}
	return nil
}

// messageFaults: 第 k 个写操作之后失败(k = 1 …): 什么都不留(状态、操作记录、请求编号、outbox、去重表),最后一次成功。
func (e *aggEnv) messageFaults() []string {
	var ex *ir.AggExample
	for i := range e.x.Examples {
		if e.x.Examples[i].Error == "" {
			ex = &e.x.Examples[i]
			break
		}
	}
	if ex == nil {
		return []string{"没有成功的例子(故障注入要一个)"}
	}
	r := e.exampleReq(*ex)
	if err := e.loadBefore(r.key, ex.Before); err != nil {
		return []string{err.Error()}
	}
	if err := e.allRefRows(); err != nil {
		return []string{err.Error()}
	}
	base, err := e.read()
	if err != nil {
		return []string{err.Error()}
	}
	var p []string
	for k := 1; k <= 20; k++ {
		r.fault = k
		got, err := e.deliverReq(r)
		if err != nil {
			return []string{err.Error()}
		}
		if got.Outcome != "retry" {
			if got.Outcome != "ok" {
				p = append(p, fmt.Sprintf("k=%d: %s(%s), 想要 retry 或 ok", k, got.Outcome, got.Error))
			}
			if k < 3 {
				p = append(p, fmt.Sprintf("第 %d 个写操作之后就成功了(写操作太少?)", k))
			}
			return p
		}
		st, err := e.read()
		if err != nil {
			return []string{err.Error()}
		}
		if !reflect.DeepEqual(st.rows, base.rows) || st.ops != base.ops || st.reqs != base.reqs {
			p = append(p, fmt.Sprintf("第 %d 个写操作之后失败: 留下了东西", k))
		}
		if rows, _ := e.outboxNew(); len(rows) > 0 {
			p = append(p, fmt.Sprintf("第 %d 个写操作之后失败: outbox 留下了 %d 行", k, len(rows)))
		}
	}
	return append(p, "20 次都没有成功")
}
