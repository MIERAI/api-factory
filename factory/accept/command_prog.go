package accept

// 命令工厂 R3-2 的验证(设计稿 §5.2–§5.5),对象 = 操作的列表(组合命令原样;新建 / 按键更新 / 按键删除 = 一个操作):
//   - 状态差分(组合命令): 随机的多表初始状态 + 随机的请求序列;每个请求之后比较 响应(含错误码、业务原因码)
//     + 全部相关的表,模型(factory/command 的 State.Run)vs 数据库。覆盖条件: 每个操作的成功和每种失败
//     (不存在 / 版本冲突 / 条件不满足 / 唯一约束冲突;幂等新建的 新建 / 命中)都出现 ≥ minOutcome 次。
//     请求按"目标"抽样: 对每个目标随机造请求,用模型判断结果,取第一个命中目标的(拒绝抽样)。
//   - 故障注入(§5.3): 第 k 个写操作之后强制失败(请求头 X-Factory-Fail-After,服务器 FACTORY_TEST_FAULTS=1),
//     每个 k = 1..操作数: 响应是错误,数据库的状态 = 请求之前。
//   - 并发(§5.4): 同一个请求同时发 N 个: 成功次数 ≤ 串行执行的成功次数(理论上限),之后的状态 = 串行执行 s 次的状态
//     (条件里的不等式、版本号、幂等键的唯一都由状态的比较检查);乐观锁另外跑"读版本 → 写 → 冲突就重读"的循环,
//     版本号 = 初始 + 成功次数(没有丢失的更新)。幂等新建: 所有请求都成功,只有一个 新建 = true,其余的输出相同。
//   - 重放(§5.5): 只有幂等新建的命令,同一个请求发 3 次: 结果(除了 新建)和状态与发 1 次相同。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math/big"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"math/rand"

	"github.com/jackc/pgx/v5"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/MIERAI/api-factory/runtime/secret"

	"apifactory/factory/command"
	"apifactory/factory/compiler"
	"apifactory/factory/constraints"
	"apifactory/factory/ir"
	"apifactory/factory/protoload"
)

const (
	progSamples   = 80 // 一个目标最多抽样几次
	progReloads   = 8  // 抽样不到时最多换几份随机的初始状态
	concurrentN   = 8  // 并发的请求数
	hotN          = 32 // 同时抢: 是(分桶)的 API: 同一个请求同时发几个(docs/design/hotspots.md §4.3)
	lockWorkers   = 4  // 乐观锁的循环: 几个并发的写入方
	lockSuccesses = 2  // 每个写入方要成功几次
)

type progEnv struct {
	ctx      context.Context
	conn     *pgx.Conn
	url      string
	plan     *ir.Plan
	api      *ir.API
	ops      []ir.CommandOp
	rnd      *rand.Rand
	val      validator
	state    *command.State
	tables   []string                  // 模型里的表(外键的顺序: 被引用的在前)
	cat      map[string]*command.Table //
	helper   map[string]*cmdEnv        // 每张表: 值域 / 主键的候选(R3-1 的造数据)
	keys     map[string][][]any        // 每张表: 主键的候选(数据库的写法)
	home     map[string][2]string      // 请求字段 → 写进的 表.列(值域、枚举的映射)
	base     map[string]any
	t0       time.Time
	seq      int
	unmetMsg map[string]bool
	msg      *msgEnv           // 有 发出 的组合命令(R4): outbox
	pre      map[string]string // 摘要的键(G2): 摘要 → 原文(准备数据按原文算摘要;请求按目标行的摘要取原文)
	sent     []string          // 验证(G7): 发过的码(不落库、不进日志的检查)
	jitter   bool              // 有 新建或更新 + 条件(G7 的闸门): 请求之间的时间间隔随机(1 分钟 / 30 秒 / 0),「太频繁」才造得出
	skew     time.Duration     // 累计少走的时间(now = t0 + seq 分钟 - skew,不倒退)
	last     string            // jitter: 最近一个成功的请求的登录者(同一个人连着请求)
	kinds    map[string]string // 验证(G7): 造的码 → 种类(篡改 / 重放 / 倒退;覆盖条件用)
	sentMu   sync.Mutex
}

// runProg: 一个命令的 R3-2 验证。diff = 是否跑状态差分(组合命令;R3-1 的命令有自己的差分,command_diff.go)。
func runProg(ctx context.Context, d *dbs, url string, plan *ir.Plan, api *ir.API, diff bool) []Result {
	e, fail := newProgEnv(ctx, d, url, plan, api)
	if fail != nil {
		return fail
	}
	var results []Result
	if diff {
		results = append(results, e.diff()...)
		if api.Command.Verify != nil { // 验证(G7): 码不落库、不进日志(每组测试之后各查一次)
			results = append(results, e.leaks("状态差分")...)
		}
	}
	// 每组测试从新的随机初始状态开始: 前面的请求可能用完了某种行(例: 重新上架之后没有已下架的商品了)
	for _, suite := range []func() []Result{e.faults, e.concurrency, e.replay, e.limits} {
		if err := e.load(); err != nil {
			return append(results, diffResult(Result{Spec: api.ID, Suite: "diff", Case: "R3-2 准备", Passed: false, Detail: "初始状态: " + err.Error()}))
		}
		before := len(results)
		results = append(results, suite()...)
		if api.Command.Verify != nil && len(results) > before {
			results = append(results, e.leaks(results[before].Case)...)
		}
	}
	return results
}

// newProgEnv: 验证的环境(随机的初始状态已经灌好)。失败 → 结果。
func newProgEnv(ctx context.Context, d *dbs, url string, plan *ir.Plan, api *ir.API) (*progEnv, []Result) {
	fail := func(format string, args ...any) []Result {
		return []Result{diffResult(Result{Spec: api.ID, Suite: "diff", Case: "R3-2 准备", Passed: false, Detail: fmt.Sprintf(format, args...)})}
	}
	h := fnv.New64a()
	h.Write([]byte(api.ID + "/prog" + os.Getenv("FACTORY_DIFF_SEED")))
	e := &progEnv{ctx: ctx, conn: d.main, url: url, plan: plan, api: api, ops: command.OpsOf(api.Command),
		rnd: rand.New(rand.NewSource(int64(h.Sum64()))), cat: map[string]*command.Table{}, helper: map[string]*cmdEnv{},
		keys: map[string][][]any{}, home: map[string][2]string{}, base: api.BaseRequest, t0: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)}
	if zone := todayZone(e.ops); zone != "" { // 今天: 时钟在运行的途中跨过领域的时区的零点
		t0, err := beforeMidnight(zone)
		if err != nil {
			return nil, fail("今天: %v", err)
		}
		e.t0 = t0
	}
	if v := api.Command.Verify; v.HasCounter() { // 计数标签(G7): 计数器 = 生成的代码的第一个写操作
		e.ops = append([]ir.CommandOp{command.CounterOp(v)}, e.ops...)
	}
	for _, op := range e.ops {
		if op.Kind == "upsert" && op.Cond != nil && op.Name != command.CounterOpName {
			e.jitter = true
		}
	}
	if len(api.Command.Emits) > 0 { // 发出(R4): 每个请求新增的 outbox 行和模型比较
		e.msg = newMsgEnv(ctx, d, url, api)
	}
	files, err := protoload.Load()
	if err != nil {
		return nil, fail("proto: %v", err)
	}
	md, err := protoload.FindMethod(files, api.ProtoPackage, api.Service, api.Method)
	if err != nil {
		return nil, fail("proto: %v", err)
	}
	e.val = validator{md: md.Input()}
	if _, err := e.conn.Exec(ctx, "SET TimeZone = 'UTC'"); err != nil {
		return nil, fail("%v", err)
	}
	if err := e.load(); err != nil {
		return nil, fail("初始状态: %v", err)
	}
	return e, nil
}

// ---------------------------------------------------------------------------
// 初始状态
// ---------------------------------------------------------------------------

func (e *progEnv) load() error {
	refs, err := foreignRefs(e.ctx, e.conn)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, op := range e.ops {
		names[op.Table] = true
	}
	// 外键相关的表: 写的表引用的(递归)+ 引用写的表的(删除的检查)
	for changed := true; changed; {
		changed = false
		for t := range names {
			for _, p := range refs[t] {
				if !names[p] {
					names[p], changed = true, true
				}
			}
		}
	}
	for child, ps := range refs {
		for _, p := range ps {
			if names[p] && !names[child] {
				for _, op := range e.ops {
					if op.Table == p && op.Kind == "delete" {
						names[child] = true
					}
				}
			}
		}
	}
	var list []string
	for t := range names {
		list = append(list, t)
	}
	e.tables = sortedTables(refs, list)
	var idents []string
	for _, t := range e.tables {
		ct, err := command.LoadTable(e.ctx, e.conn, t)
		if err != nil {
			return err
		}
		e.cat[t] = ct
		idents = append(idents, pgx.Identifier{t}.Sanitize())
	}
	if _, err := e.conn.Exec(e.ctx, "TRUNCATE "+strings.Join(idents, ", ")+" RESTART IDENTITY CASCADE"); err != nil {
		return err
	}
	if e.msg != nil {
		if err := e.msg.reset(); err != nil {
			return err
		}
	}
	// 请求字段 → 列(第一个写进的列)
	byCol := map[string]map[string]*ir.Field{}
	bind := func(table, col string, x *ir.CmdExpr) {
		if x == nil || x.Op != "input" {
			return
		}
		f := e.api.Request.Field(x.Name)
		if f == nil {
			return
		}
		if byCol[table] == nil {
			byCol[table] = map[string]*ir.Field{}
		}
		if byCol[table][col] == nil {
			byCol[table][col] = f
		}
		if _, ok := e.home[x.Name]; !ok {
			e.home[x.Name] = [2]string{table, col}
		}
	}
	for _, op := range e.ops {
		for _, v := range op.Key {
			bind(op.Table, v.Column, v.Expr)
		}
		for _, v := range op.Values {
			bind(op.Table, v.Column, v.Expr)
		}
		if op.Lock != nil {
			bind(op.Table, op.Lock.Column, op.Lock.Expr)
		}
	}
	for _, op := range e.ops { // 只出现在条件里的输入(和列比较): 值域跟着那一列
		if op.Cond == nil {
			continue
		}
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			if (x.Op == "=" || x.Op == "<>") && len(x.Args) == 2 && x.Args[0].Op == "col" && x.Args[1].Op == "input" {
				bind(op.Table, x.Args[0].Name, x.Args[1])
			}
		})
	}
	// 成对(G10): 成对的两列 = 同一种东西(会员 ↔ 会员)。和它们连着的列都是同一种东西: 写进同一个请求值(登录者 / 输入.x)
	// 的列、写进前面操作的返回值(操作.列)的列和那一列、条件里和登录者 / 输入比较的列。这些列用同一套值
	// (entityPrefix-序号): 关系的两端、计数表、对方的行、码的主人才对得上
	entity := e.entityColumns()
	entityPrefix := ""
	nEntity := entityKeys
	pairsHere := false
	for _, pr := range e.plan.Pairs {
		for _, op := range e.ops {
			pairsHere = pairsHere || op.Table == pr.Table
		}
		if entityPrefix == "" {
			entityPrefix = strings.ToUpper(pr.A[:min(3, len(pr.A))])
		}
	}
	if !pairsHere && len(entity) > 0 { // G13: 只有多行的「属于谁」: 人少一点(每个人的行多)
		if roots := e.manyOwnerRoots(); len(roots) > 0 {
			_, col, _ := strings.Cut(roots[0], ".")
			entityPrefix = strings.ToUpper(col[:min(3, len(col))])
			nEntity = ownerKeys
		}
	}
	var entityPool []any
	if len(entity) > 0 {
		for i := 0; i < nEntity; i++ {
			entityPool = append(entityPool, fmt.Sprintf("%s-%03d", entityPrefix, i+1))
		}
	}
	gated := e.gatedManyTables()
	e.state = &command.State{Tables: map[string]*command.TableState{}}
	for _, t := range e.tables {
		ct := e.cat[t]
		h := &cmdEnv{ctx: e.ctx, conn: e.conn, plan: e.plan, api: e.api, t: ct, rnd: e.rnd, val: e.val,
			byCol: map[string]*ir.Field{}, pools: map[string][]any{}, base: e.base}
		for c, f := range byCol[t] {
			h.byCol[c] = f
		}
		for _, c := range ct.Cols {
			h.pools[c.Name] = h.poolFor(c)
		}
		for _, c := range ct.Cols {
			if entity[t+"."+c.Name] && len(entityPool) > 0 && (pairsHere || c.Type == "text") {
				h.pools[c.Name] = entityPool
				if gated[t][c.Name] && len(entityPool) > emptyOwners*2 { // 带 仅当 的多行操作: 留几个在这张表里没有行的主人(零行)
					h.pools[c.Name] = entityPool[:len(entityPool)-emptyOwners]
				}
				if h.entity == nil {
					h.entity = map[string]bool{}
				}
				h.entity[c.Name] = true
				h.entityPrefix = entityPrefix
			}
		}
		digestKey := map[string]bool{}
		for _, op := range e.ops { // 摘要的键(G2): 值域 = 原文的摘要(请求写原文,按摘要找行)
			if op.Table != t {
				continue
			}
			for _, k := range op.Key {
				in, ok := command.DigestInput(k.Expr)
				if !ok {
					continue
				}
				var pool []any
				for i := 0; i < cmdInitialRows*6; i++ {
					d, ok := e.digestOf(k.Expr, in, e.plainText(in))
					if ok {
						pool = append(pool, d)
					}
				}
				h.pools[k.Column] = pool
				digestKey[k.Column] = true
			}
		}
		for _, op := range e.ops { // 存了标签的 UID 的列(验证.标签): 值域 = 合法的 UID
			if op.Table != t || op.Name == command.CounterOpName {
				continue
			}
			for _, c := range tagCols(op) {
				h.pools[c] = tagUIDs()
			}
		}
		for _, op := range e.ops { // 写进 / 按 / 比较 今天 的列: 值域 = 运行途中跨过的零点的两边和更早的一天(别的日期几乎碰不到 今天)
			if op.Table != t {
				continue
			}
			for _, c := range todayCols(op) {
				h.pools[c] = todayPool()
			}
		}
		for _, op := range e.ops { // 条件里的整数列: 值域加上 0(余额 / 库存用完的行,条件不满足要出现)
			if op.Table != t || op.Cond == nil {
				continue
			}
			walkExpr(op.Cond, func(x *ir.CmdExpr) {
				if x.Op == "col" && isIntSQL(x.Type) && byCol[t][x.Name] == nil {
					h.pools[x.Name] = append(h.pools[x.Name], int64(0), int64(0))
				}
				// 时间列和 现在(± 时长)比较(G2: 期限): 值域加上请求时刻的前后(过期 / 没过期都要出现;
				// 过期的、没过期的各几份: 用码成功的请求要够并发的场景用,过期的要够抓「没校验过期」)
				if cmpWordsSet[x.Op] && len(x.Args) == 2 {
					for i, a := range x.Args {
						b := x.Args[1-i]
						// 整数列 = 常数(例: uses = 0、status = 1): 值域里多放几份这个常数(满足条件的行够条件更新的并发场景用)
						if x.Op == "=" && a.Op == "col" && isIntSQL(a.Type) && b.Op == "const" && byCol[t][a.Name] == nil {
							if v, err := strconv.ParseInt(b.Value, 10, 64); err == nil {
								h.pools[a.Name] = append(h.pools[a.Name], v, v)
							}
						}
						// 整数列和常数比大小(例: 个数 < 100 的上限): 值域加上常数和它的前后(上限刚好到 / 差一个都要出现)
						if (x.Op == "<" || x.Op == "<=" || x.Op == ">" || x.Op == ">=") && a.Op == "col" && isIntSQL(a.Type) && b.Op == "const" && byCol[t][a.Name] == nil {
							if v, err := strconv.ParseInt(b.Value, 10, 64); err == nil {
								h.pools[a.Name] = append(h.pools[a.Name], v-1, v, v+1)
							}
						}
						if a.Op == "col" && strings.HasPrefix(a.Type, "timestamp") && (b.Op == "now" || b.Op == "now_add") {
							for _, d := range []time.Duration{-365 * 24 * time.Hour, -30 * 24 * time.Hour, -48 * time.Hour, -time.Minute,
								time.Minute, 72 * time.Hour, 30 * 24 * time.Hour, 365 * 24 * time.Hour, 72 * time.Hour, 30 * 24 * time.Hour, 365 * 24 * time.Hour} {
								h.pools[a.Name] = append(h.pools[a.Name], e.t0.Add(d))
							}
						}
					}
				}
			})
		}
		e.helper[t] = h
		generated := len(ct.PK) == 1 && ct.Col(ct.PK[0]).Default != nil && ct.Col(ct.PK[0]).Default.Generated
		if !generated {
			e.keys[t] = h.keySpace(cmdInitialRows * 6) // 新建 / 幂等新建要很多新的键(差分 + 故障注入 + 并发 + 重放)
			for j, col := range ct.PK {                // 摘要的键(G2): 主键的这一列取原文的摘要(请求按原文找得到)
				if !digestKey[col] {
					continue
				}
				p := h.pools[col]
				for i := range e.keys[t] {
					if len(p) > 0 {
						e.keys[t][i][j] = p[i%len(p)]
					}
				}
			}
		}
		n := cmdInitialRows
		perm := e.rnd.Perm(max(len(e.keys[t]), n))
		if days := e.todayKeys(t); days > 0 { // 主键里有 今天 的列: 前几个(人 / 类型 …)× 每一天都有行
			n = days
			perm = e.rnd.Perm(n)
		}
		if len(ct.PK) == 1 && h.entity[ct.PK[0]] && len(e.keys[t]) > nEntity { // 成对的东西的表(计数 / 对方): 先用和关系的两端相同的那些键(大约 3/4)
			head := e.rnd.Perm(nEntity)[:nEntity*3/4]
			rest := e.rnd.Perm(len(e.keys[t]) - nEntity)
			perm = perm[:0]
			perm = append(perm, head...)
			for _, x := range rest {
				perm = append(perm, x+nEntity)
			}
		}
		loneUnique := map[string]bool{} // 一列的唯一约束、请求不写的文本列: 值域很小,不加区分的话大部分行被唯一约束拒绝
		for _, u := range ct.Uniques {
			if len(u) == 1 && byCol[t][u[0]] == nil && ct.Col(u[0]).Type == "text" && !contains(ct.PK, u[0]) {
				loneUnique[u[0]] = true
			}
		}
		for _, op := range e.ops { // 标签的 UID(验证.标签): 加了区分就不是 UID 了(值域够大,重复的行跳过)
			if op.Table == t && op.Name != command.CounterOpName {
				for _, c := range tagCols(op) {
					delete(loneUnique, c)
				}
			}
		}
		manyNull := e.manyNullCols()
		// 一对一的子表、而且这个命令按输入的键幂等新建 / 新建或更新它（例：运营按编号给账号发码）
		oneToOne := false
		inputKeyed := false
		for _, op := range e.ops {
			if op.Table != t || (op.Kind != "insert_idempotent" && op.Kind != "upsert") || len(ct.PK) != 1 {
				continue
			}
			for _, v := range op.Values {
				if v.Column == ct.PK[0] && v.Expr != nil && v.Expr.Op == "input" {
					inputKeyed = true
				}
			}
		}
		for _, fk := range ct.FKs {
			if len(fk.Cols) == len(ct.PK) && len(fk.Cols) > 0 {
				same := true
				for j, c := range fk.Cols {
					same = same && c == ct.PK[j]
				}
				oneToOne = oneToOne || (same && inputKeyed)
			}
		}
		for i := 0; i < n; i++ {
			row := map[string]any{}
			if !generated {
				if i >= len(e.keys[t]) {
					break
				}
				for j, k := range ct.PK {
					row[k] = e.keys[t][perm[i]%len(e.keys[t])][j]
				}
			}
			fkCols := map[string]bool{}
			okFK := true
			for _, fk := range ct.FKs { // 外键: 取被引用的表里已有的行
				parent := e.state.Tables[fk.RefTable]
				if parent == nil || len(parent.Rows) == 0 {
					okFK = false
					break
				}
				pr := parent.Rows[e.rnd.Intn(len(parent.Rows))]
				for j, c := range fk.Cols {
					row[c] = rawOf(pr[fk.RefCols[j]])
					fkCols[c] = true
				}
			}
			if !okFK {
				continue
			}
			// 一对一的子表（主键 = 外键，例：每个账号最多一个码），命令按输入的键新建它：大约一半的父行不给子行。
			// 不然几乎每个父行都有子行，「父行在、子行还没有」（幂等新建的新建）抽样不到，覆盖条件和并发的场景造不出来
			if oneToOne && e.rnd.Intn(2) == 0 {
				continue
			}
			for _, c := range ct.Cols {
				if _, set := row[c.Name]; set || fkCols[c.Name] || (c.Default != nil && c.Default.Generated && contains(ct.PK, c.Name)) {
					continue
				}
				if p := h.pools[c.Name]; len(p) > 0 && (c.NotNull || e.rnd.Intn(4) > 0) && !(manyNull[t+"."+c.Name] && e.rnd.Intn(3) > 0) { // 多行的条件里的 为空(G13): 2/3 为空(一个人有多行)
					row[c.Name] = p[e.rnd.Intn(len(p))]
				}
				if v, ok := row[c.Name].(string); ok && loneUnique[c.Name] { // 单独的唯一键(请求不写的文本列,例: 凭证的摘要): 每行不同
					row[c.Name] = fmt.Sprintf("%s-%d", v, i)
				}
			}
			_ = h.insertRaw(row) // 违反约束的被拒绝: 跳过
		}
		if pr := e.plan.PairOf(t); pr != nil { // 成对(G10): 每行加上 A、B 对调的行(双向的关系的另一半)
			if err := mirrorPairs(e.ctx, e.conn, ct, pr); err != nil {
				return err
			}
		}
		// 序号的列(identity / serial;不只单列主键: 复合主键里的序号列也是,准备的行写了明确的值)→ 下一个值 = 最大值之后。
		// 各表错开(不然两张表的新的 id 总是一样,"取错了操作的 id"测不出来)
		var seqs [][2]string // 列, 序号
		for _, c := range ct.Cols {
			if c.Default == nil || !c.Default.Generated {
				continue
			}
			var seq *string
			if err := e.conn.QueryRow(e.ctx, "SELECT pg_get_serial_sequence($1, $2)", pgx.Identifier{t}.Sanitize(), c.Name).Scan(&seq); err != nil {
				return err
			}
			if seq != nil { // nil = 生成列(表达式),不是序号
				seqs = append(seqs, [2]string{c.Name, *seq})
			}
		}
		if len(seqs) > 0 {
			skip := 10*(len(e.state.Tables)+1) + e.rnd.Intn(7)
			for _, cs := range seqs {
				q := fmt.Sprintf("SELECT setval($1, coalesce((SELECT max(%s) FROM %s), 0) + %d)",
					pgx.Identifier{cs[0]}.Sanitize(), pgx.Identifier{t}.Sanitize(), skip)
				if _, err := e.conn.Exec(e.ctx, q, cs[1]); err != nil {
					return err
				}
			}
		}
		rows, err := command.ReadRows(e.ctx, e.conn, ct)
		if err != nil {
			return err
		}
		e.state.Tables[t] = &command.TableState{T: ct, Rows: rows}
	}
	return nil
}

func contains(xs []string, x string) bool { return indexOf(xs, x) >= 0 }

// mirrorPairs: 成对的表的每行加上 A、B 对调的行(已经有的 / 违反约束的跳过)。
func mirrorPairs(ctx context.Context, conn *pgx.Conn, ct *command.Table, pr *ir.Pair) error {
	var cols, sel []string
	for _, c := range ct.Cols {
		if c.Default != nil && c.Default.Generated {
			continue
		}
		name := c.Name
		switch name {
		case pr.A:
			name = pr.B
		case pr.B:
			name = pr.A
		}
		cols = append(cols, pgx.Identifier{c.Name}.Sanitize())
		sel = append(sel, pgx.Identifier{name}.Sanitize())
	}
	q := fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM %s WHERE %s <> %s ON CONFLICT DO NOTHING", pgx.Identifier{pr.Table}.Sanitize(),
		strings.Join(cols, ", "), strings.Join(sel, ", "), pgx.Identifier{pr.Table}.Sanitize(), pgx.Identifier{pr.A}.Sanitize(), pgx.Identifier{pr.B}.Sanitize())
	if _, err := conn.Exec(ctx, q); err != nil {
		return fmt.Errorf("成对 %s: %w", pr.Table, err)
	}
	return nil
}

func walkExpr(x *ir.CmdExpr, f func(*ir.CmdExpr)) {
	if x == nil {
		return
	}
	f(x)
	for _, a := range x.Args {
		walkExpr(a, f)
	}
}

// plainText: 摘要的键的输入的一个原文(和基础请求的值同样长,Crockford base32;请求的校验不通过 → 基础请求的值)。
func (e *progEnv) plainText(name string) string {
	base := fmt.Sprint(e.base[name])
	n := len(base)
	if _, ok := e.base[name]; !ok || n == 0 {
		n = 12
	}
	v := secret.CodeFromSeed(e.rnd.Uint64(), "plain", n, 0)
	req := map[string]any{}
	for k, x := range e.base {
		req[k] = x
	}
	req[name] = v
	if bad, err := e.val.invalid(req); err != nil || bad {
		return base
	}
	return v
}

// digestOf: 原文 → 摘要的键的值(记下 摘要 → 原文)。
func (e *progEnv) digestOf(x *ir.CmdExpr, name, plain string) (any, bool) {
	v, err := command.EvalValue(x, command.Inputs{name: plain}, e.now())
	if err != nil || v == nil {
		return nil, false
	}
	if e.pre == nil {
		e.pre = map[string]string{}
	}
	e.pre[fmt.Sprint(v)] = plain
	return v, true
}

// ---------------------------------------------------------------------------
// 请求的抽样
// ---------------------------------------------------------------------------

// sample: 一个随机的请求(protojson 的写法)。键 ~65% 取现有的行,版本号 ~70% 对,条件里的输入取值域 + 边界值。
func (e *progEnv) sample() map[string]any {
	req := map[string]any{}
	set := func(name string, v any) {
		if _, done := req[name]; !done {
			if name == ActorKey { // 登录者: 请求头(不是请求字段)
				if s := fmt.Sprint(rawOf(v)); v != nil && s != "" {
					req[name] = s
				}
				return
			}
			if f := e.api.Request.Field(name); f != nil {
				req[name] = e.jsonOf(f, v)
			}
		}
	}
	e.aimToday(set)
	for _, op := range e.ops {
		ts := e.state.Tables[op.Table]
		var target command.Row
		switch op.Kind {
		case "update", "delete":
			var keyIns []ir.CommandVal // 来自请求的键: 输入.x / 登录者
			for _, k := range op.Key {
				if _, ok := reqName(k.Expr); ok {
					keyIns = append(keyIns, k)
				}
			}
			assigned := len(keyIns) > 0
			for _, k := range keyIns {
				if n, _ := reqName(k.Expr); req[n] == nil {
					assigned = false
				}
			}
			switch {
			case assigned: // 前面的操作已经决定了键: 找那一行
				key := command.Row{}
				for _, k := range keyIns {
					n, _ := reqName(k.Expr)
					key[k.Column], _ = command.Canon(k.Type, req[n])
				}
				target = findRow(ts, key)
			case len(keyIns) > 0 && len(ts.Rows) > 0 && e.rnd.Intn(100) < 65:
				rows := e.todayRows(op, ts.Rows)
				if nn := nullRows(ts.Rows, op.Cond); len(nn) > 0 && e.rnd.Intn(2) == 0 { // 列 为空 / 不为空(G5): 一半挑满足它的行
					rows = nn // (前面的请求把空值填掉以后,别的子句不满足的请求也还造得出)
				}
				target = rows[e.rnd.Intn(len(rows))]
				for _, k := range keyIns {
					n, _ := reqName(k.Expr)
					v := rawOf(target[k.Column])
					if n == ActorKey && e.rnd.Intn(100) < 25 { // 别人的行(冒充无效: 登录者换成别人 → 找不到)
						v = e.otherActor(fmt.Sprint(v))
					}
					set(n, v)
				}
			case len(keyIns) > 0:
				if k := e.missingKey(op.Table); k != nil {
					for _, kv := range keyIns {
						n, _ := reqName(kv.Expr)
						set(n, k[indexOf(ts.T.PK, kv.Column)])
					}
				}
			}
			for _, k := range op.Key { // 摘要的键(G2): 目标行的摘要的原文 / 新的原文(找不到)
				in, ok := command.DigestInput(k.Expr)
				if !ok {
					continue
				}
				if req[in] != nil {
					if d, ok := e.digestOf(k.Expr, in, fmt.Sprint(req[in])); ok && target == nil {
						target = findRow(ts, command.Row{k.Column: d})
					}
					continue
				}
				if len(ts.Rows) > 0 && e.rnd.Intn(100) < 65 {
					r := ts.Rows[e.rnd.Intn(len(ts.Rows))]
					if p, ok := e.pre[fmt.Sprint(r[k.Column])]; ok {
						target = r
						set(in, p)
						continue
					}
				}
				set(in, e.plainText(in))
			}
			if op.Lock != nil && op.Lock.Expr.Op == "input" {
				v := int64(1 + e.rnd.Intn(3))
				if target != nil {
					n, _ := strconv.ParseInt(fmt.Sprint(target[op.Lock.Column]), 10, 64)
					v = n
					if e.rnd.Intn(100) >= 70 {
						if n > 1 && e.rnd.Intn(2) == 0 {
							v = n - 1
						} else {
							v = n + 1 + int64(e.rnd.Intn(2))
						}
					}
				}
				set(op.Lock.Expr.Name, v)
			}
			if op.Cond != nil {
				for _, name := range command.InputNames(op.Cond) {
					if c := e.condCandidates(name, op, target); len(c) > 0 {
						set(name, c[e.rnd.Intn(len(c))])
					}
				}
				if col := actorCondCol(op.Cond); col != "" && target != nil && target[col] != nil { // 条件 列 = 登录者(G5): 六成是这一行的人,四成是别人
					v := rawOf(target[col])
					if e.rnd.Intn(100) < 40 {
						v = e.otherActor(fmt.Sprint(v))
					}
					set(ActorKey, v)
				}
			}
		case "update_many", "delete_many": // G13
			e.sampleMany(op, ts, req, set)
		case "insert", "insert_idempotent":
			uniq := uniqueCols(ts.T)
			var keyRow command.Row // 唯一键的列一起取: 已有的行(冲突 / 命中)或者新的键
			if len(ts.Rows) > 0 && e.rnd.Intn(100) < 40 {
				rows := e.todayRows(op, ts.Rows)
				keyRow = rows[e.rnd.Intn(len(rows))]
			}
			var fresh []any
			if keyRow == nil {
				fresh = e.missingKey(op.Table)
			}
			for _, v := range op.Values {
				name, ok := reqName(v.Expr)
				if !ok {
					continue
				}
				f := e.api.Request.Field(name)
				switch {
				case uniq[v.Column] && keyRow != nil:
					set(name, rawOf(keyRow[v.Column]))
				case uniq[v.Column] && fresh != nil && indexOf(ts.T.PK, v.Column) >= 0:
					set(name, fresh[indexOf(ts.T.PK, v.Column)])
				case f != nil && f.Presence && e.rnd.Intn(4) == 0:
					req[name] = nil // 可以不传的输入: 不传(下面删掉)
				default:
					if p := e.helper[op.Table].pools[v.Column]; len(p) > 0 {
						set(name, p[e.rnd.Intn(len(p))])
					}
				}
			}
		}
	}
	for _, op := range e.ops { // 每项(R5): 请求的列表随机 1 ~ 3 个元素(唯一键取不同的值;偶尔重复 → 参数错误)
		f := e.api.Request.Field(op.Each)
		if op.Each == "" || f == nil || f.Message == nil {
			continue
		}
		if _, done := req[f.Name]; done {
			continue
		}
		n := 1 + e.rnd.Intn(3)
		used := map[string]bool{}
		var list []any
		for i := 0; i < n*4 && len(list) < n; i++ {
			el := map[string]any{}
			for j := range f.Message.Fields {
				sf := &f.Message.Fields[j]
				vals := fieldVals(sf)
				el[sf.Name] = vals[e.rnd.Intn(len(vals))]
			}
			k := ""
			for _, u := range op.EachKey {
				k += fmt.Sprint(el[u]) + "|"
			}
			if len(op.EachKey) > 0 && used[k] && e.rnd.Intn(10) > 0 {
				continue
			}
			used[k] = true
			list = append(list, el)
		}
		req[f.Name] = list
	}
	for _, f := range e.api.Request.Fields { // 剩下的字段: 写进的列的值域,或者基础请求
		if _, done := req[f.Name]; done {
			continue
		}
		if h, ok := e.home[f.Name]; ok {
			if p := e.helper[h[0]].pools[h[1]]; len(p) > 0 {
				set(f.Name, p[e.rnd.Intn(len(p))])
				continue
			}
		}
		if v, ok := e.base[f.Name]; ok {
			req[f.Name] = v
		}
	}
	for k, v := range req {
		if v == nil {
			delete(req, k)
		}
	}
	if _, ok := req[ActorKey]; !ok && e.api.Command.UsesActor() { // 登录者: 现有的行的(自己的)或者新的人
		req[ActorKey] = e.actorFor()
	}
	if e.jitter && e.last != "" && e.rnd.Intn(100) < 35 { // 同一个人连着请求(闸门的「太频繁」)
		req[ActorKey] = e.last
	}
	if v := e.api.Command.Verify; v != nil { // 验证(G7): 码
		req[v.Code] = e.sampleCode(req)
	}
	return req
}

// reqName: 值来自请求吗(输入.x → 字段名;登录者 → ActorKey)。
func reqName(x *ir.CmdExpr) (string, bool) {
	switch {
	case x == nil:
	case x.Op == "input":
		return x.Name, true
	case x.Op == "actor":
		return ActorKey, true
	}
	return "", false
}

// nullRows: 满足条件里全部 列 为空 / 列 不为空 的子句的行(条件里没有这种子句 = nil)。
func nullRows(rows []command.Row, c *ir.CmdExpr) []command.Row {
	var checks []*ir.CmdExpr
	walkExpr(c, func(x *ir.CmdExpr) {
		if (x.Op == "isnull" || x.Op == "notnull") && len(x.Args) == 1 && x.Args[0].Op == "col" {
			checks = append(checks, x)
		}
	})
	if len(checks) == 0 {
		return nil
	}
	var out []command.Row
	for _, r := range rows {
		ok := true
		for _, x := range checks {
			ok = ok && (r[x.Args[0].Name] == nil) == (x.Op == "isnull")
		}
		if ok {
			out = append(out, r)
		}
	}
	return out
}

// actorCondCol: 条件里 列 = 登录者 的这一行的列(只看 =: 自己的行才能改;<> 是「不能对自己」,照旧随机)。没有 = ""。
func actorCondCol(c *ir.CmdExpr) string {
	col := ""
	walkExpr(c, func(x *ir.CmdExpr) {
		if x.Op == "=" && len(x.Args) == 2 && col == "" {
			a, b := x.Args[0], x.Args[1]
			if b.Op == "col" {
				a, b = b, a
			}
			if a.Op == "col" && b.Op == "actor" {
				col = a.Name
			}
		}
	})
	return col
}

// actorFor: 一个登录者: ~70% 是现有的行里写着的人(登录者写进去的列 / 条件里 列 = 登录者 的列),否则新的人。
func (e *progEnv) actorFor() string {
	var have []string
	for _, op := range e.ops {
		ts := e.state.Tables[op.Table]
		if col := actorCondCol(op.Cond); col != "" && ts != nil {
			for _, r := range ts.Rows {
				if s := fmt.Sprint(rawOf(r[col])); r[col] != nil && s != "" {
					have = append(have, s)
				}
			}
		}
		for _, v := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
			if v.Expr == nil || v.Expr.Op != "actor" || ts == nil {
				continue
			}
			for _, r := range ts.Rows {
				if s := fmt.Sprint(rawOf(r[v.Column])); r[v.Column] != nil && s != "" {
					have = append(have, s)
				}
			}
		}
	}
	sort.Strings(have)
	if len(have) > 0 && e.rnd.Intn(100) < 70 {
		return have[e.rnd.Intn(len(have))]
	}
	return fmt.Sprintf("user-%d", e.rnd.Intn(5))
}

// otherActor: 和 who 不同的登录者(别人)。
func (e *progEnv) otherActor(who string) string {
	for {
		if a := e.actorFor(); a != who {
			return a
		}
		if a := fmt.Sprintf("user-%d", e.rnd.Intn(5)); a != who {
			return a
		}
	}
}

func findRow(ts *command.TableState, key command.Row) command.Row {
	for _, r := range ts.Rows {
		ok := len(key) > 0
		for c, v := range key {
			if v == nil || !command.Equal(r[c], v) {
				ok = false
			}
		}
		if ok {
			return r
		}
	}
	return nil
}

// uniqueCols: 主键 / 唯一键里的列。
func uniqueCols(t *command.Table) map[string]bool {
	out := map[string]bool{}
	for _, u := range t.Uniques {
		for _, c := range u {
			out[c] = true
		}
	}
	return out
}

func (e *progEnv) missingKey(table string) []any {
	ts := e.state.Tables[table]
	var free [][]any
	for _, k := range e.keys[table] {
		r := command.Row{}
		for j, col := range ts.T.PK {
			r[col], _ = command.Canon(ts.T.Col(col).Type, k[j])
		}
		if findRow(ts, r) == nil {
			free = append(free, k)
		}
	}
	if len(free) == 0 {
		return nil
	}
	return free[e.rnd.Intn(len(free))]
}

// condCandidates: 条件里的输入的候选值: 值域 + 让条件正好在边界上(± 1)的值(按对象的行的列和条件里的常量)。
func (e *progEnv) condCandidates(name string, op ir.CommandOp, target command.Row) []any {
	f := e.api.Request.Field(name)
	if f == nil {
		return nil
	}
	var cands []any
	if h, ok := e.home[name]; ok {
		cands = append(cands, e.helper[h[0]].pools[h[1]]...)
	}
	if d := constraints.DomainOf(f); d != nil {
		for _, v := range d.Values {
			cands = append(cands, dbForm("", v))
		}
	}
	typ, _ := compiler.InputSQLType(f)
	if isIntSQL(typ) || typ == "numeric" {
		var anchors []*big.Rat
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			switch x.Op {
			case "col":
				if target != nil {
					if r, ok := new(big.Rat).SetString(fmt.Sprint(target[x.Name])); ok {
						anchors = append(anchors, r)
					}
				}
			case "const":
				if r, ok := new(big.Rat).SetString(x.Value); ok {
					anchors = append(anchors, r)
				}
			}
		})
		anchors = append(anchors, new(big.Rat))
		for _, a := range anchors {
			for _, b := range anchors {
				for _, d := range []int64{-1, 0, 1} {
					for _, sign := range []int64{1, -1} {
						v := new(big.Rat).Sub(a, b)
						v.Mul(v, big.NewRat(sign, 1))
						v.Add(v, big.NewRat(d, 1))
						if isIntSQL(typ) {
							if !v.IsInt() {
								continue
							}
							cands = append(cands, v.Num().Int64())
						} else {
							cands = append(cands, ratText(v))
						}
					}
				}
			}
		}
	}
	var ok []any
	seen := map[string]bool{}
	for _, v := range cands {
		k := fmt.Sprint(v)
		if seen[k] {
			continue
		}
		seen[k] = true
		req := map[string]any{}
		for bk, bv := range e.base {
			req[bk] = bv
		}
		req[name] = e.jsonOf(f, v)
		if bad, err := e.val.invalid(req); err == nil && !bad {
			ok = append(ok, v)
		}
	}
	return ok
}

var cmpWordsSet = map[string]bool{"=": true, "<>": true, "<": true, "<=": true, ">": true, ">=": true}

func isIntSQL(t string) bool { return t == "int2" || t == "int4" || t == "int8" }

// jsonOf: 数据库的写法 → 请求里的写法(protojson)。
func (e *progEnv) jsonOf(f *ir.Field, v any) any {
	if f.Kind == "enum" {
		if h, ok := e.home[f.Name]; ok {
			if en := e.plan.Enum(h[0], h[1]); en != nil {
				for _, x := range en.Values {
					if fmt.Sprint(x.DB) == fmt.Sprint(v) {
						return x.Name
					}
				}
			}
		}
		return v
	}
	switch x := v.(type) {
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case int64:
		if f.Kind == "int64" || f.Kind == "uint64" {
			return strconv.FormatInt(x, 10)
		}
		return x
	case string:
		switch f.Kind {
		case "bool":
			return x == "true"
		case "int32", "uint32":
			n, err := strconv.ParseInt(x, 10, 64)
			if err == nil {
				return n
			}
		}
		if strings.Contains(x, "/") { // 十进制的规范形(分数)→ 小数的文本
			if r, ok := new(big.Rat).SetString(x); ok {
				return ratText(r)
			}
		}
	}
	return v
}

// run: 请求在模型上执行(生成 的码: 请求带种子 = 确定的码,没有 = 不知道的码 Gen;G2)。
func (e *progEnv) run(m *command.State, req map[string]any) command.ProgResult {
	return e.runOps(m, e.ops, req)
}

// runOps: run,操作换成 ops(子句的目标用: 条件换成一部分子句)。
func (e *progEnv) runOps(m *command.State, ops []ir.CommandOp, req map[string]any) command.ProgResult {
	code := func(string, int, int) any { return command.NewGen() }
	if s, ok := req[SeedKey]; ok {
		seed, _ := strconv.ParseUint(fmt.Sprint(s), 10, 64)
		code = func(name string, n, attempt int) any { return secret.CodeFromSeed(seed, name, n, attempt) }
	}
	if e.api.Command.Verify != nil { // 验证(G7): 不通过 = 不执行任何操作
		vr, bad := e.verifyGate(req)
		if bad != nil {
			bad.Via = e.viaOf(req, vr, false)
			return *bad
		}
		r := m.RunGen(ops, e.api.Command.Gens, e.inputs(req), e.now(), code)
		r.Via = e.viaOf(req, vr, true)
		return r
	}
	return m.RunGen(ops, e.api.Command.Gens, e.inputs(req), e.now(), code)
}

// clauseHit: 操作 a.op 的条件里只有第 a.clause 个子句不满足(只留这个子句 → 不满足;去掉这个子句 → 这个操作执行成功)。
// 「没校验某一项」(例: 没校验过期)的错误只在这种请求上和正确的实现不同。
func (e *progEnv) clauseHit(req map[string]any, a progAim) bool {
	cond := e.ops[a.op].Cond
	j := a.clause - 1
	only := slices.Clone(e.ops)
	only[a.op].Cond = cond.Args[j]
	if r := e.runOps(e.state.Clone(), only, req); !hits(r, progAim{a.op, command.Unmet, 0}) { // 不满足: 跳过 的操作也算(G5)
		return false
	}
	rest := slices.Clone(e.ops)
	others := slices.Delete(slices.Clone(cond.Args), j, j+1)
	switch len(others) {
	case 0:
		rest[a.op].Cond = nil
	case 1:
		rest[a.op].Cond = others[0]
	default:
		rest[a.op].Cond = &ir.CmdExpr{Op: "and", Args: others}
	}
	r := e.runOps(e.state.Clone(), rest, req)
	return len(r.Ops) > a.op && r.Ops[a.op].Ran
}

// clauseAims: 「并且」的条件的每个子句各一个目标(不算进覆盖条件: 造不出时跳过)。
func (e *progEnv) clauseAims() []progAim {
	var out []progAim
	for i, op := range e.ops {
		if op.Cond != nil && op.Cond.Op == "and" && len(op.Cond.Args) > 1 && !op.Many() { // 多行(G13): 条件选行,不会「不满足」(漏了子句由状态差分抓)
			for j := range op.Cond.Args {
				out = append(out, progAim{i, command.Unmet, j + 1})
			}
		}
	}
	return out
}

// inputs: 请求 → 模型的输入(枚举的名字 → 数据库值)。
func (e *progEnv) inputs(req map[string]any) command.Inputs {
	in := command.Inputs{}
	for k, v := range req {
		if k == NowKey || k == SeedKey {
			continue
		}
		f := e.api.Request.Field(k)
		if f != nil && f.Kind == "enum" {
			if h, ok := e.home[k]; ok {
				if en := e.plan.Enum(h[0], h[1]); en != nil {
					for _, x := range en.Values {
						if x.Name == fmt.Sprint(v) {
							v = x.DB
						}
					}
				}
			}
		}
		in[k] = v
	}
	if e.api.Command.Verify != nil { // 验证(G7): 核对过的字段($v.名字)
		if r, bad := e.verifyGate(req); bad == nil {
			command.VerifiedInputs(in, r)
		}
	}
	return in
}

// ---------------------------------------------------------------------------
// 一个请求
// ---------------------------------------------------------------------------

type progAim struct {
	op     int
	out    command.Outcome
	clause int // 条件不满足的目标: 0 = 整个条件; j+1 = 只有第 j 个子句(「并且」的一项)不满足,其余满足
}

func (a progAim) String() string {
	if a.op < 0 {
		if a.clause > 0 { // 验证(G7)
			return fmt.Sprintf("%s(第 %d 个)", a.out, a.clause)
		}
		return string(a.out)
	}
	if a.clause > 0 {
		return fmt.Sprintf("%d:%s(子句 %d)", a.op+1, a.out, a.clause)
	}
	return fmt.Sprintf("%d:%s", a.op+1, a.out)
}

// hits: 结果命中目标吗。op 的 成功 = 这个操作执行成功了(后面的操作可能失败)。
func hits(r command.ProgResult, a progAim) bool {
	switch a.out {
	case command.OK:
		if a.op < 0 {
			return r.Outcome == command.OK
		}
		return len(r.Ops) > a.op && r.Ops[a.op].Ran
	case command.Created, command.Hit:
		return r.Outcome == command.OK && len(r.Ops) > a.op && r.Ops[a.op].Ran && r.Ops[a.op].Created == (a.out == command.Created)
	case command.Invalid:
		return r.Outcome == command.Invalid
	case command.Unmet: // 不满足: 跳过 的操作: 没有执行、行在(Row = 现在的行)
		if a.op >= 0 && len(r.Ops) > a.op && !r.Ops[a.op].Ran && r.Ops[a.op].Row != nil {
			return true
		}
	case command.NotFound: // 找不到时: 跳过(G5): 没有执行、行不在
		if a.op >= 0 && len(r.Ops) > a.op && r.Ops[a.op].Missing {
			return true
		}
	case viaAny, viaMethod, viaTamper, viaKind: // 验证(G7)
		return hitsVia(r, a)
	case manyRows: // G13: 碰到了 ≥ 2 行
		return len(r.Ops) > a.op && r.Ops[a.op].Count >= 2
	case noRows: // G13: 执行了、一行都没碰到
		return len(r.Ops) > a.op && r.Ops[a.op].Exec && r.Ops[a.op].Count == 0
	}
	return r.Failed == a.op && r.Outcome == a.out
}

// find: 抽样到命中目标的请求(没有 → nil)。
func (e *progEnv) find(a progAim) map[string]any {
	for i := 0; i < progSamples; i++ {
		req := e.sample()
		if a.out == command.Invalid {
			if !e.breakReq(req) {
				return nil
			}
			return req
		}
		if bad, err := e.val.invalid(req); err != nil || bad {
			continue
		}
		if a.clause > 0 && a.out == command.Unmet {
			if e.clauseHit(req, a) {
				return req
			}
			continue
		}
		if hits(e.run(e.state.Clone(), req), a) {
			return req
		}
	}
	return nil
}

// findWrites: 抽样到成功、而且至少做 k 个写操作的请求(仅当 / 不满足: 跳过 的操作没有执行就不算写)。
func (e *progEnv) findWrites(k int) map[string]any {
	for i := 0; i < progSamples; i++ {
		req := e.sample()
		if bad, err := e.val.invalid(req); err != nil || bad {
			continue
		}
		r := e.run(e.state.Clone(), req)
		if r.Outcome != command.OK {
			continue
		}
		n := len(command.RunEmits(e.api.Command, e.inputs(req), e.now(), r.Ops)) // 仅当 不成立的消息不写(G13)
		for _, o := range r.Ops {
			if o.Ran || o.Exec { // 多行的写(G13): 0 行也是一个写操作
				n++
			}
		}
		if n >= k {
			return req
		}
	}
	return nil
}

func (e *progEnv) breakReq(req map[string]any) bool {
	for _, i := range e.rnd.Perm(len(e.api.Request.Fields)) {
		f := &e.api.Request.Fields[i]
		bs, _ := constraints.Boundaries(f, req)
		for _, b := range bs {
			if !b.Valid && !b.Unset {
				req[f.Name] = b.Value
				return true
			}
		}
	}
	return false
}

func (e *progEnv) now() any {
	v, _ := command.Canon("timestamptz", e.t0.Add(time.Duration(e.seq)*time.Minute-e.skew))
	return v
}

func (e *progEnv) nowText() string {
	return e.t0.Add(time.Duration(e.seq)*time.Minute - e.skew).Format(time.RFC3339Nano)
}

// reply: 服务器的回答。
type reply struct {
	code, msg, reason string
	got               map[string]any
	err               error
}

// call: 发一个请求(Connect 的 HTTP/JSON)。fault > 0 = 第 fault 个写操作之后强制失败。
func (e *progEnv) call(req map[string]any, now string, fault int) reply {
	h := map[string]string{NowHeader: now}
	if v := e.api.Command.Verify; v != nil {
		if s, ok := req[v.Code].(string); ok {
			e.sentMu.Lock()
			e.sent = append(e.sent, s)
			e.sentMu.Unlock()
		}
	}
	if fault > 0 {
		h["X-Factory-Fail-After"] = strconv.Itoa(fault)
	}
	return postConnect(e.url, &e.api.Response, req, h)
}

// postConnect: 发一个请求(Connect 的 HTTP/JSON,加上请求头)。错误时从 ErrorInfo 里取原因码。
func postConnect(url string, out *ir.Message, req map[string]any, headers map[string]string) reply {
	body, _ := json.Marshal(withoutMeta(req))
	hr, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	for k, v := range headers {
		hr.Header.Set(k, v)
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Connect-Protocol-Version", "1")
	setCaller(hr.Header, url, req)
	setSeed(hr.Header, req)
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		return reply{err: err}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var x struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Details []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"details"`
		}
		_ = json.Unmarshal(raw, &x)
		r := reply{code: strings.ToUpper(x.Code), msg: x.Message}
		for _, d := range x.Details {
			if d.Type != "google.rpc.ErrorInfo" {
				continue
			}
			b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(d.Value, "="))
			var info errdetails.ErrorInfo
			if err == nil && proto.Unmarshal(b, &info) == nil {
				r.reason = info.Reason
			}
		}
		return r
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded map[string]any
	if err := dec.Decode(&decoded); err != nil {
		return reply{err: fmt.Errorf("bad json: %s", raw)}
	}
	got, _ := protoKeys(decoded, out).(map[string]any)
	return reply{code: "OK", got: got}
}

// readState: 数据库里全部相关的表。
func (e *progEnv) readState() (map[string][]command.Row, error) {
	out := map[string][]command.Row{}
	for _, t := range e.tables {
		rows, err := command.ReadRows(e.ctx, e.conn, e.cat[t])
		if err != nil {
			return nil, err
		}
		out[t] = rows
	}
	return out, nil
}

// diffState: 模型 vs 数据库(adopt = 模型采用数据库生成的值)。
func (e *progEnv) diffState(m *command.State, db map[string][]command.Row, adopt bool) []string {
	var out []string
	for _, t := range e.tables {
		if d := command.Diff(e.cat[t], m.Tables[t].Rows, db[t], adopt); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func (e *progEnv) syncState(db map[string][]command.Row) {
	for _, t := range e.tables {
		e.state.Tables[t].Rows = db[t]
	}
}

// checkReply: 回答 vs 模型的结果(错误码、业务原因码、输出)。
func (e *progEnv) checkReply(want command.ProgResult, r reply) []string {
	var out []string
	if r.err != nil {
		return []string{r.err.Error()}
	}
	if r.code != want.Code() {
		return []string{fmt.Sprintf("错误码: 模型 %s(%s %s),服务器 %s(%s)", want.Code(), want.Outcome, want.Detail, r.code, r.msg)}
	}
	if want.Outcome == command.Unmet {
		if r.reason != want.Reason {
			out = append(out, fmt.Sprintf("业务原因码: 模型 %s,服务器 ErrorInfo.reason %q", want.Reason, r.reason))
		}
		if !strings.HasPrefix(r.msg, want.Reason+":") {
			out = append(out, fmt.Sprintf("消息要以业务原因码开头: %q", r.msg))
		}
	}
	if r.code == "OK" {
		out = append(out, e.compareOutputs(want, r.got)...)
	}
	return out
}

// outputs: 响应字段的来源(组合命令 = Outputs;R3-1 的命令 = 写之后的行的同名列)。
func (e *progEnv) outputs() []ir.CommandOut {
	c := e.api.Command
	if c.Op == "command" {
		return c.Outputs
	}
	var out []ir.CommandOut
	for i, col := range c.Returning {
		out = append(out, ir.CommandOut{Field: e.api.Response.Fields[i].Name, Op: c.Op, Table: c.Table, Column: col.Name, Type: col.Type, NotNull: col.NotNull})
	}
	return out
}

func (e *progEnv) compareOutputs(want command.ProgResult, got map[string]any) []string {
	var out []string
	idx := map[string]int{}
	for i, op := range e.ops {
		idx[op.Name] = i
	}
	for i, o := range e.outputs() {
		f := &e.api.Response.Fields[i]
		if o.Gen != "" { // 生成的码(G2): 模型的码(种子确定的;不知道 = Gen,和任何不为空的值相等)
			v, present := got[f.Name]
			wv := want.Gens[o.Gen]
			if !present || !command.Equal(wv, fmt.Sprint(v)) {
				out = append(out, fmt.Sprintf("响应.%s(生成.%s): 模型 %s,服务器 %v", f.Name, o.Gen, command.Show(wv), v))
			}
			continue
		}
		j := idx[o.Op]
		if j >= len(want.Ops) {
			out = append(out, fmt.Sprintf("响应.%s: 模型没有操作 %s 的结果", f.Name, o.Op))
			continue
		}
		v, present := got[f.Name]
		if o.Created {
			gb := present && fmt.Sprint(v) == "true"
			if gb != want.Ops[j].Created {
				out = append(out, fmt.Sprintf("响应.%s(新建): 模型 %v,服务器 %v", f.Name, want.Ops[j].Created, gb))
			}
			continue
		}
		if o.Updated { // G5: 是否真的更新了
			gb := present && fmt.Sprint(v) == "true"
			if gb != want.Ops[j].Ran {
				out = append(out, fmt.Sprintf("响应.%s(已更新): 模型 %v,服务器 %v", f.Name, want.Ops[j].Ran, gb))
			}
			continue
		}
		if o.Count { // G13: 碰到了几行(没传 = 0)
			gn := "0"
			if present {
				gn = fmt.Sprint(v)
			}
			if gn != strconv.Itoa(want.Ops[j].Count) {
				out = append(out, fmt.Sprintf("响应.%s(行数): 模型 %d,服务器 %s", f.Name, want.Ops[j].Count, gn))
			}
			continue
		}
		wv := want.Ops[j].Row[o.Column]
		ct := e.cat[o.Table].Col(o.Column)
		var gv any
		var err error
		switch {
		case !present && f.Presence:
			gv = nil
		case !present:
			gv, err = command.Canon(ct.Type, zeroOf(o.Type))
		case f.Kind == "enum":
			gv = "<枚举 " + fmt.Sprint(v) + ">"
			if en := e.plan.Enum(o.Table, o.Column); en != nil {
				for _, x := range en.Values {
					if x.Name == fmt.Sprint(v) {
						gv, err = command.Canon(ct.Type, x.DB)
					}
				}
			}
		default:
			gv, err = command.Canon(ct.Type, v)
		}
		if err != nil {
			out = append(out, fmt.Sprintf("响应.%s: %v", f.Name, err))
			continue
		}
		if !command.Equal(wv, gv) {
			out = append(out, fmt.Sprintf("响应.%s: 模型 %s,服务器 %s", f.Name, command.Show(wv), command.Show(gv)))
		}
	}
	return out
}

// step: 一个请求: 模型 → 服务器 → 状态(采用数据库生成的值)→ 响应。不一致 → 模型同步成数据库的状态。
func (e *progEnv) step(name string, req map[string]any) (Result, command.ProgResult, reply) {
	e.seq++
	if e.jitter {
		e.skew += time.Duration(e.rnd.Intn(3)) * 30 * time.Second
	}
	if len(e.api.Command.Gens) > 0 { // 生成(G2): 每个请求一个种子 → 模型算出服务器生成的码(比较响应和摘要的列)
		req[SeedKey] = strconv.FormatUint(e.rnd.Uint64(), 10)
	}
	model := e.state.Clone()
	var want command.ProgResult
	bad, err := e.val.invalid(req)
	if err != nil {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: "请求: " + err.Error()}), want, reply{}
	}
	if bad {
		want = command.ProgResult{Outcome: command.Invalid, Failed: -1}
	} else {
		want = e.run(model, req)
	}
	if e.msg != nil {
		_, _ = e.msg.newRows() // 前面不检查的请求(并发 …)发出的
	}
	r := e.call(req, e.nowText(), 0)
	db, err := e.readState()
	if err != nil {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: err.Error()}), want, r
	}
	problems := e.diffState(model, db, true)
	for i := range problems {
		problems[i] = "状态: " + problems[i]
	}
	if e.msg != nil { // 发出(R4): 成功 = 模型的消息(和写入同一个事务),失败 = 没有消息
		var emits []command.Msg
		if want.Outcome == command.OK {
			emits = command.RunEmits(e.api.Command, e.inputs(req), e.now(), want.Ops)
		}
		rows, err := e.msg.newRows()
		if err != nil {
			problems = append(problems, err.Error())
		}
		problems = append(problems, e.msg.checkRows(emits, rows)...)
	}
	problems = append(e.checkReply(want, r), problems...)
	desc := fmt.Sprintf("%s → %s", describeReq(req), outcomeText(want))
	if len(problems) > 0 {
		e.syncState(db)
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: desc + " | " + strings.Join(problems, " | ")}), want, r
	}
	e.state = model
	if s, _ := req[ActorKey].(string); e.jitter && want.Outcome == command.OK && s != "" {
		e.last = s
	}
	return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: desc}), want, r
}

func outcomeText(r command.ProgResult) string {
	switch {
	case r.Outcome == command.Unmet:
		return fmt.Sprintf("第 %d 个操作 %s(%s)", r.Failed+1, r.Outcome, r.Reason)
	case r.Failed >= 0:
		return fmt.Sprintf("第 %d 个操作 %s", r.Failed+1, r.Outcome)
	}
	var tags []string
	for i, o := range r.Ops {
		if o.Created {
			tags = append(tags, fmt.Sprintf("%d:新建", i+1))
		} else if o.Ran && o.Row != nil && len(r.Ops) > 0 {
			continue
		}
	}
	if len(tags) > 0 {
		return "成功(" + strings.Join(tags, " ") + ")"
	}
	return string(r.Outcome)
}

func describeReq(req map[string]any) string {
	keys := make([]string, 0, len(req))
	for k := range req {
		if k != NowKey {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, req[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// ---------------------------------------------------------------------------
// 状态差分(组合命令)
// ---------------------------------------------------------------------------

// needs: 覆盖条件 = 每个操作要出现的结果。
func (e *progEnv) needs() []progAim {
	var out []progAim
	for i, op := range e.ops {
		out = append(out, progAim{i, command.OK, 0})
		switch op.Kind {
		case "update", "delete":
			if e.mirrorOf(i) >= 0 { // 成对: 前面的操作删 / 改了对调的行,这一行一定在(不存在是数据坏了,不是要覆盖的结果)
				if op.Cond != nil {
					out = append(out, progAim{i, command.Unmet, 0})
				}
				continue
			}
			for _, k := range op.Key {
				if e.ensured(i) || e.keyedBefore(i) { // 前面的幂等新建按同一个键建了这一行 / 前面的操作按同一个键读过: 不会不存在
					break
				}
				if _, dig := command.DigestInput(k.Expr); k.Expr.Op == "input" || dig {
					out = append(out, progAim{i, command.NotFound, 0})
					break
				}
			}
			if op.Lock != nil {
				out = append(out, progAim{i, command.Conflict, 0})
			}
			if op.Cond != nil {
				out = append(out, progAim{i, command.Unmet, 0})
			}
		case "insert_idempotent":
			out = append(out, progAim{i, command.Created, 0}, progAim{i, command.Hit, 0})
		case "insert":
			if e.inputUnique(op) {
				out = append(out, progAim{i, command.Unique, 0})
			}
		case "update_many", "delete_many": // G13: 碰到多行(≥ 2)/ 一行都没碰到 都要出现
			out = append(out, progAim{i, manyRows, 0}, progAim{i, noRows, 0})
		case "check": // G7: 找不到(前面的操作按同一个键读过同一张表,或者键是外键的列 = 不会找不到)/ 条件不成立
			if !e.keyedBefore(i) && !e.heldByFK(i) {
				out = append(out, progAim{i, command.NotFound, 0})
			}
			if op.Cond != nil {
				out = append(out, progAim{i, command.Unmet, 0})
			}
		case "upsert": // G7: 新建 / 更新(已有的行)/ 条件不成立
			out = append(out, progAim{i, command.Created, 0}, progAim{i, command.Hit, 0})
			if op.Cond != nil {
				out = append(out, progAim{i, command.Unmet, 0})
			}
		}
	}
	if e.api.Command.Verify != nil {
		out = append(out, e.verifyNeeds()...)
	}
	return out
}

// entityColumns: 成对的表的两列和连着的列("表.列")。没有成对的表 → 空。
func (e *progEnv) entityColumns() map[string]bool {
	parent := map[string]string{}
	var find func(x string) string
	find = func(x string) string {
		if p, ok := parent[x]; ok && p != x {
			r := find(p)
			parent[x] = r
			return r
		}
		parent[x] = x
		return x
	}
	union := func(a, b string) { parent[find(a)] = find(b) }
	tableOf := map[string]string{}
	for _, op := range e.ops {
		tableOf[op.Name] = op.Table
	}
	token := func(x *ir.CmdExpr) string {
		if n, ok := reqName(x); ok {
			return "req:" + n
		}
		if x != nil && x.Op == "ref" {
			return "col:" + tableOf[x.Ref] + "." + x.Name
		}
		return ""
	}
	for _, op := range e.ops {
		for _, v := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
			if tk := token(v.Expr); tk != "" {
				union("col:"+op.Table+"."+v.Column, tk)
			}
		}
		walkExpr(op.Cond, func(x *ir.CmdExpr) {
			if (x.Op == "=" || x.Op == "<>") && len(x.Args) == 2 && x.Args[0].Op == "col" {
				if tk := token(x.Args[1]); tk != "" {
					union("col:"+op.Table+"."+x.Args[0].Name, tk)
				}
			}
		})
	}
	roots := map[string]bool{}
	for _, c := range e.manyOwnerRoots() { // G13: 多行的「属于谁」的列和连着的列(同一个登录者 / 输入)用同一套值
		roots[find("col:"+c)] = true
	}
	for _, pr := range e.plan.Pairs {
		for _, op := range e.ops {
			if op.Table == pr.Table {
				roots[find("col:"+pr.Table+"."+pr.A)] = true
				roots[find("col:"+pr.Table+"."+pr.B)] = true
			}
		}
	}
	out := map[string]bool{}
	for x := range parent {
		if strings.HasPrefix(x, "col:") && roots[find(x)] {
			out[strings.TrimPrefix(x, "col:")] = true
		}
	}
	return out
}

// ensured: 操作 i(更新 / 删除)之前有同一张表的幂等新建,主键的每一列的值和 i 的键一样(行一定在)。
func (e *progEnv) ensured(i int) bool {
	op := e.ops[i]
	for j := 0; j < i; j++ {
		p := e.ops[j]
		if p.Table != op.Table || p.Kind != "insert_idempotent" || p.Each != op.Each {
			continue
		}
		vals := map[string]string{}
		for _, v := range p.Values {
			vals[v.Column] = command.Format(v.Expr)
		}
		same := len(op.Key) > 0
		for _, k := range op.Key {
			if x, ok := vals[k.Column]; !ok || x != command.Format(k.Expr) {
				same = false
			}
		}
		if same {
			return true
		}
	}
	return false
}

// mirrorOf: 操作 i 的键是前面某个同一张成对的表、同一种操作的键的 A、B 对调 → 那个操作的下标;否则 -1。
func (e *progEnv) mirrorOf(i int) int {
	op := e.ops[i]
	pr := e.plan.PairOf(op.Table)
	if pr == nil {
		return -1
	}
	keyOf := func(o ir.CommandOp, col string) string {
		for _, k := range o.Key {
			if k.Column == col {
				return command.Format(k.Expr)
			}
		}
		return "?" + col
	}
	for j := 0; j < i; j++ {
		p := e.ops[j]
		if p.Table == op.Table && p.Kind == op.Kind && keyOf(p, pr.A) == keyOf(op, pr.B) && keyOf(p, pr.B) == keyOf(op, pr.A) {
			return j
		}
	}
	return -1
}

// inputUnique: 新建的某个唯一键的列全部来自输入(重复的键会冲突)。
func (e *progEnv) inputUnique(op ir.CommandOp) bool {
	fromInput := map[string]bool{}
	for _, v := range op.Values {
		if v.Expr.Op == "input" {
			fromInput[v.Column] = true
		}
	}
	for _, u := range e.cat[op.Table].Uniques {
		all := true
		for _, c := range u {
			all = all && fromInput[c]
		}
		if all {
			return true
		}
	}
	return false
}

func (e *progEnv) diff() []Result {
	needs := e.needs()
	var aims []progAim
	for _, a := range needs {
		for i := 0; i <= minOutcome+1; i++ {
			aims = append(aims, a)
		}
	}
	aims = append(aims, progAim{-1, command.Invalid, 0}, progAim{-1, command.Invalid, 0})
	for _, a := range e.clauseAims() { // 每个子句 3 次(变异的余量 ≥ 3: 去掉一个子句的变异要被 3 个用例抓到)
		aims = append(aims, a, a, a)
	}
	total := max(cmdRequests, len(aims)+8)
	for len(aims) < total {
		aims = append(aims, needs[e.rnd.Intn(len(needs))])
	}
	e.rnd.Shuffle(len(aims), func(i, j int) { aims[i], aims[j] = aims[j], aims[i] })
	counts := map[progAim]int{}
	var results []Result
	one := func(i int, a progAim, reloads int) {
		name := fmt.Sprintf("请求 #%02d 目标 %s", i+1, a)
		req := e.find(a)
		var loadErr error
		for try := 0; req == nil && try < reloads; try++ { // 状态里没有合适的行了: 换一份新的随机初始状态再试
			if loadErr = e.load(); loadErr != nil {
				break
			}
			req = e.find(a)
		}
		if loadErr != nil {
			results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: "初始状态: " + loadErr.Error()}))
			return
		}
		if req == nil {
			results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: "跳过: 造不出命中目标的请求"}))
			return
		}
		res, want, _ := e.step(name, req)
		results = append(results, res)
		if want.Outcome == command.Invalid {
			counts[progAim{-1, command.Invalid, 0}]++
			return
		}
		for k, o := range want.Ops {
			if o.Ran {
				counts[progAim{k, command.OK, 0}]++
			}
			if !o.Ran && o.Row != nil && e.ops[k].Skip { // 不满足: 跳过
				counts[progAim{k, command.Unmet, 0}]++
			}
			if o.Missing { // 找不到时: 跳过(G5)
				counts[progAim{k, command.NotFound, 0}]++
			}
			if o.Count >= 2 { // G13
				counts[progAim{k, manyRows, 0}]++
			}
			if o.Exec && o.Count == 0 {
				counts[progAim{k, noRows, 0}]++
			}
			if (e.ops[k].Kind == "insert_idempotent" || e.ops[k].Kind == "upsert") && o.Ran { // 新建或更新(G7): 新建 / 更新了已有的行
				if o.Created {
					counts[progAim{k, command.Created, 0}]++
				} else {
					counts[progAim{k, command.Hit, 0}]++
				}
			}
		}
		if want.Failed >= 0 || (want.Failed == -1 && want.Outcome == command.Unmet) { // 验证不通过(G7) = -1
			counts[progAim{want.Failed, want.Outcome, 0}]++
		}
		for _, a := range needs { // 验证(G7): 认出来的方式 / 旧的密钥 / 篡改 / 重放 / 倒退
			if a.op < 0 && a.out != command.Unmet && hitsVia(want, a) {
				counts[a]++
			}
		}
	}
	for i, a := range aims {
		one(i, a, 1)
	}
	// 随机的状态里很少见的组合(例: 两个少见的条件要同时成立)有时凑不够 minOutcome 次: 再补几个请求,多换几份状态。
	// 条件不变(还是每种结果 minOutcome 次);已经够的 API 一个请求都不多发
	n := len(aims)
	for _, a := range needs {
		for try := 0; counts[a] < minOutcome && try < 2*minOutcome; try++ {
			one(n, a, progReloads)
			n++
		}
	}
	var parts, weak []string
	for _, a := range needs {
		opName := "验证"
		if a.op >= 0 {
			opName = e.ops[a.op].Name
		}
		parts = append(parts, fmt.Sprintf("%s(%s) %d", a, opName, counts[a]))
		if counts[a] < minOutcome {
			weak = append(weak, a.String())
		}
	}
	text := fmt.Sprintf("结果: %s(%d 个请求)", strings.Join(parts, " / "), n)
	if len(weak) > 0 {
		text += fmt.Sprintf(" ✗ 少于 %d 次: %v", minOutcome, weak)
	}
	return append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: "覆盖条件(组合命令)", Passed: len(weak) == 0, Detail: text}))
}

// ---------------------------------------------------------------------------
// 故障注入(§5.3)
// ---------------------------------------------------------------------------

func (e *progEnv) faults() []Result {
	var results []Result
	reps := 2
	if e.msg != nil { // 发出: 第 k 个写 = outbox 的行时也要抓到"另开事务写 outbox"(≥ 3 个用例)
		reps = 3
	}
	for k := 1; k <= len(e.ops)+len(e.api.Command.Emits); k++ { // 发出: outbox 的每一行也是一个写操作
		for rep := 1; rep <= reps; rep++ {
			name := fmt.Sprintf("故障注入: 第 %d 个写操作之后失败 #%d", k, rep)
			req := e.findWrites(k)
			for try := 0; req == nil && try < progReloads; try++ { // 这份随机初始状态里造不出来(例: 没有已下架的商品可以重新上架;仅当 / 跳过 的操作都执行的组合少见)→ 换一份
				if err := e.load(); err != nil {
					break
				}
				req = e.findWrites(k)
			}
			if req == nil {
				results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: "造不出全部成功的请求"}))
				continue
			}
			e.seq++
			if e.msg != nil {
				_, _ = e.msg.newRows()
			}
			r := e.call(req, e.nowText(), k)
			db, err := e.readState()
			if err != nil {
				results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: err.Error()}))
				continue
			}
			var problems []string
			switch {
			case r.err != nil:
				problems = append(problems, r.err.Error())
			case r.code == "OK":
				problems = append(problems, "响应是成功(故障没有注入: 服务器要 FACTORY_TEST_FAULTS=1)")
			case r.code != "INTERNAL":
				problems = append(problems, fmt.Sprintf("错误码 %s(%s),期待 INTERNAL", r.code, r.msg))
			}
			if d := e.diffState(e.state, db, false); len(d) > 0 {
				problems = append(problems, "状态应该不变(事务回滚): "+strings.Join(d, "; "))
				e.syncState(db)
			}
			if e.msg != nil { // 发出(R4): 回滚 = outbox 里也没有
				if rows, _ := e.msg.newRows(); len(rows) > 0 {
					problems = append(problems, fmt.Sprintf("回滚了却有 %d 条消息进了 outbox", len(rows)))
				}
			}
			results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: len(problems) == 0, Detail: describeReq(req) + " | " + strings.Join(append([]string{"回滚 ✓"}, problems...), " | ")}))
		}
	}
	return results
}

// ---------------------------------------------------------------------------
// 并发(§5.4)
// ---------------------------------------------------------------------------

func (e *progEnv) concurrency() []Result {
	var results []Result
	hasCond, hasLock, hasIdem := -1, -1, -1
	for i, op := range e.ops {
		if op.Cond != nil && hasCond < 0 {
			hasCond = i
		}
		if op.Lock != nil && hasLock < 0 {
			hasLock = i
		}
		if op.Kind == "insert_idempotent" && hasIdem < 0 {
			hasIdem = i
		}
	}
	scenarios := 0
	if hasCond >= 0 {
		for rep := 1; rep <= 2; rep++ {
			results = append(results, e.burst(fmt.Sprintf("并发: 条件更新(%s)#%d", e.ops[hasCond].Name, rep), progAim{-1, command.OK, 0}, true))
		}
		scenarios++
	}
	if hasLock >= 0 {
		for rep := 1; rep <= 2; rep++ {
			results = append(results, e.burst(fmt.Sprintf("并发: 同一个版本号(%s)#%d", e.ops[hasLock].Name, rep), progAim{-1, command.OK, 0}, false))
		}
		results = append(results, e.lockLoop(hasLock))
		scenarios++
	}
	if hasIdem >= 0 {
		for rep := 1; rep <= 2; rep++ {
			results = append(results, e.burst(fmt.Sprintf("并发: 幂等新建(%s)#%d", e.ops[hasIdem].Name, rep), progAim{hasIdem, command.Created, 0}, false))
		}
		scenarios++
	}
	if scenarios == 0 {
		results = append(results, e.burst("并发: 同一个请求", progAim{-1, command.OK, 0}, false))
	}
	// 同时抢: 是(分桶的生产线): 同一个键 32 个请求同时取,一部分成功、一部分不够: 不超卖(成功 ≤ 串行的上限、之后的数量 =
	// 串行执行成功次数之后的)、不"假的不够"(没有冲突错误时成功 = 串行的上限: 桶不够时回退到合计)
	if e.api.Hot == "yes" && hasCond >= 0 {
		if b := e.plan.Bucket(e.ops[hasCond].Table); b != nil { // 每个键 16~23 个(写进表 = 合计设成这个值,平分到桶)
			q := pgx.Identifier{b.Column}.Sanitize()
			if _, err := e.conn.Exec(e.ctx, fmt.Sprintf("UPDATE %s SET %s = 16 + (hashtext(%s::text) & 7)", pgx.Identifier{b.Table}.Sanitize(), q,
				pgx.Identifier{b.Key[0]}.Sanitize())); err != nil {
				return append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: "并发: 同时抢 准备", Passed: false, Detail: err.Error()}))
			}
			db, err := e.readState()
			if err != nil {
				return append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: "并发: 同时抢 准备", Passed: false, Detail: err.Error()}))
			}
			e.syncState(db)
		}
		for rep := 1; rep <= 3; rep++ {
			results = append(results, e.burstN(fmt.Sprintf("并发: 同时抢(分桶,%s)#%d", e.ops[hasCond].Name, rep), progAim{-1, command.OK, 0}, true, hotN))
		}
	}
	return results
}

// serial: 同一个请求在模型上串行执行 n 次: 每次的结果 + 第 s 次成功之后的状态(snaps[0] = 之前)。
func (e *progEnv) serial(req map[string]any, n int) ([]command.ProgResult, []*command.State) {
	m := e.state.Clone()
	snaps := []*command.State{m.Clone()}
	var rs []command.ProgResult
	for i := 0; i < n; i++ {
		r := e.run(m, req)
		rs = append(rs, r)
		if r.Outcome == command.OK {
			snaps = append(snaps, m.Clone())
		}
	}
	return rs, snaps
}

// burst: 同一个请求同时发 concurrentN 个。spread = 选串行成功次数在中间的请求(条件更新: 一部分成功、一部分不满足)。
func (e *progEnv) burst(name string, aim progAim, spread bool) Result {
	return e.burstN(name, aim, spread, concurrentN)
}

// burstN: burst 的并发数 = n。
func (e *progEnv) burstN(name string, aim progAim, spread bool, concurrentN int) Result {
	fail := func(f string, a ...any) Result {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: fmt.Sprintf(f, a...)})
	}
	e.seq++
	var req map[string]any
	var rs []command.ProgResult
	var snaps []*command.State
	best := -1
	for i := 0; i < 20; i++ {
		cand := e.find(aim)
		if cand == nil && req == nil && i >= 10 && i%3 == 1 { // 状态里没有合适的行了(前面的场景用完了): 新的随机初始状态(最多 4 次)
			if err := e.load(); err != nil {
				return fail("初始状态: %v", err)
			}
			cand = e.find(aim)
		}
		if cand == nil {
			continue
		}
		crs, csnaps := e.serial(cand, concurrentN)
		s := len(csnaps) - 1
		score := s
		if spread {
			score = -abs(2*s - concurrentN) // 越接近一半越好
			if s == 0 {
				score = -1000
			}
		}
		if req == nil || score > best {
			req, rs, snaps, best = cand, crs, csnaps, score
		}
		if !spread || (s >= 2 && s <= concurrentN-1) {
			break
		}
	}
	if req == nil {
		return fail("造不出这种请求")
	}
	sMax := len(snaps) - 1
	allowed := map[string]bool{"ABORTED": true} // 并发冲突重试之后仍然失败(序列化失败 / 死锁)
	if concurrentN > 8 {
		allowed["UNAVAILABLE"] = true // 同时抢: 测试服务器的连接池(4)排队超时 = 过载时的回答,不是错的结果
	}
	for _, r := range rs {
		if r.Outcome != command.OK {
			allowed[r.Code()] = true
		}
	}
	if e.msg != nil { // G13: 之前的请求发出的消息不算进这次
		_, _ = e.msg.newRows()
	}
	replies := make([]reply, concurrentN)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range replies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			replies[i] = e.call(req, e.nowText(), 0)
		}(i)
	}
	close(start)
	wg.Wait()
	s, aborted, created := 0, 0, 0
	var problems []string
	var first map[string]any
	for _, r := range replies {
		switch {
		case r.err != nil:
			problems = append(problems, r.err.Error())
		case r.code == "OK":
			s++
			if e.createdOf(r.got) {
				created++
			}
			if first == nil {
				first = r.got
			} else if d := e.sameOutputs(first, r.got); d != "" {
				if aim.out == command.Created { // 幂等新建: 所有请求的结果相同(除了 新建)
					problems = append(problems, "幂等新建的结果不同: "+d)
				}
			}
		case !allowed[r.code]:
			problems = append(problems, fmt.Sprintf("错误码 %s(%s)不是串行执行时会出现的", r.code, r.msg))
		}
		if r.code == "ABORTED" || r.code == "UNAVAILABLE" {
			aborted++
		}
	}
	if s > sMax {
		problems = append(problems, fmt.Sprintf("成功 %d 次,超过理论上限 %d(串行执行的成功次数)", s, sMax))
	}
	if aborted == 0 && s < sMax {
		problems = append(problems, fmt.Sprintf("成功 %d 次,少于串行执行的 %d 次(没有并发冲突的错误,却有请求失败)", s, sMax))
	}
	if s <= sMax {
		problems = append(problems, e.burstEmits(req, rs, s, sMax)...)
	}
	if want, ok := wantCreated(e.outputs(), e.ops, rs); aim.out == command.Created && ok && created != want {
		problems = append(problems, fmt.Sprintf("新建 = true 的回答有 %d 个(参考模型一个一个执行时 %d 个)", created, want))
	}
	db, err := e.readState()
	if err != nil {
		return fail("%v", err)
	}
	if s <= sMax {
		if d := e.diffState(snaps[s], db, true); len(d) > 0 {
			problems = append(problems, fmt.Sprintf("状态 ≠ 串行执行 %d 次的状态: %s", s, strings.Join(d, "; ")))
			e.syncState(db)
		} else {
			e.state = snaps[s]
		}
	} else {
		e.syncState(db)
	}
	detail := fmt.Sprintf("%s × %d → 成功 %d / 理论上限 %d / ABORTED %d", describeReq(req), concurrentN, s, sMax, aborted)
	if aim.out == command.Created {
		detail += fmt.Sprintf(" / 新建 = true %d", created)
	}
	if len(problems) > 0 {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: detail + " | " + strings.Join(problems, " | ")})
	}
	return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: detail})
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// wantCreated: 同样的请求一个一个执行(参考模型的串行结果 rs)时,回答里 新建 = true 的个数。ok = 有 新建 的输出。
// 不能写死成 1: 瞄准的幂等新建只新建一次,但 新建 的输出可能来自另一个操作 ——
// 例: 码的使用记录是新的、好友关系本来就有 → 一个一个执行也没有一个回答是 新建 = true(0 个才对)。
func wantCreated(outs []ir.CommandOut, ops []ir.CommandOp, rs []command.ProgResult) (int, bool) {
	j := -1
	for _, o := range outs {
		if o.Created {
			for i, op := range ops {
				if op.Name == o.Op {
					j = i
				}
			}
			break
		}
	}
	if j < 0 {
		return 0, false
	}
	n := 0
	for _, r := range rs {
		if r.Outcome == command.OK && j < len(r.Ops) && r.Ops[j].Created {
			n++
		}
	}
	return n, true
}

func (e *progEnv) createdOf(got map[string]any) bool {
	for i, o := range e.outputs() {
		if o.Created {
			return fmt.Sprint(got[e.api.Response.Fields[i].Name]) == "true"
		}
	}
	return false
}

// sameOutputs: 两个回答的输出(除了 新建)相同吗。
func (e *progEnv) sameOutputs(a, b map[string]any) string {
	for i, o := range e.outputs() {
		if o.Created || o.Updated || o.Gen != "" { // 生成的码: 每个请求不同;已更新: 只有一个请求真的更新
			continue
		}
		n := e.api.Response.Fields[i].Name
		if fmt.Sprint(a[n]) != fmt.Sprint(b[n]) {
			return fmt.Sprintf("%s: %v / %v", n, a[n], b[n])
		}
	}
	return ""
}

// lockLoop: 乐观锁的写入方的循环(读版本 → 写 → 版本冲突就重读),lockWorkers 个同时跑,各成功 lockSuccesses 次:
// 版本号 = 初始 + 成功的总数,状态 = 串行执行同样次数的状态(没有丢失的更新)。
func (e *progEnv) lockLoop(k int) Result {
	op := e.ops[k]
	name := fmt.Sprintf("并发: 乐观锁的重读循环(%s)", op.Name)
	fail := func(f string, a ...any) Result {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: fmt.Sprintf(f, a...)})
	}
	total := lockWorkers * lockSuccesses
	e.seq++
	// 请求: 全部成功,而且换成新的版本号重复执行也一直成功(条件被自己的效果变成假的命令不跑这个循环)
	var req map[string]any
	var keyRow command.Row
	for i := 0; i < 20 && req == nil; i++ {
		cand := e.find(progAim{-1, command.OK, 0})
		if cand == nil {
			continue
		}
		m := e.state.Clone()
		ok := true
		for j := 0; j < total && ok; j++ {
			c := e.withVersion(cand, m, op)
			ok = c != nil && e.run(m, c).Outcome == command.OK
		}
		if ok {
			req = cand
		}
	}
	if req == nil {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: "跳过: 重复执行会失败(条件被自己的效果变成假的),同一个版本号的并发已经检查"})
	}
	_ = keyRow
	var mu sync.Mutex
	succ, attempts := 0, 0
	var problems []string
	var wg sync.WaitGroup
	for w := 0; w < lockWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := 0
			for try := 0; try < 60 && mine < lockSuccesses; try++ {
				v, err := e.readVersion(req, op)
				if err != nil {
					mu.Lock()
					problems = append(problems, err.Error())
					mu.Unlock()
					return
				}
				c := map[string]any{}
				for kk, vv := range req {
					c[kk] = vv
				}
				c[op.Lock.Expr.Name] = e.jsonOf(e.api.Request.Field(op.Lock.Expr.Name), v)
				r := e.call(c, e.nowText(), 0)
				mu.Lock()
				attempts++
				switch r.code {
				case "OK":
					mine++
					succ++
				case "ABORTED":
				default:
					problems = append(problems, fmt.Sprintf("错误码 %s(%s)", r.code, r.msg))
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	m := e.state.Clone()
	for j := 0; j < succ; j++ {
		c := e.withVersion(req, m, op)
		if c == nil || e.run(m, c).Outcome != command.OK {
			return fail("模型: 第 %d 次串行执行失败", j+1)
		}
	}
	db, err := e.readState()
	if err != nil {
		return fail("%v", err)
	}
	if succ != total {
		problems = append(problems, fmt.Sprintf("成功 %d 次,期待 %d 次(重读之后应该能写进去)", succ, total))
	}
	if d := e.diffState(m, db, true); len(d) > 0 {
		problems = append(problems, "状态 ≠ 串行执行同样次数的状态(丢失的更新?): "+strings.Join(d, "; "))
		e.syncState(db)
	} else {
		e.state = m
	}
	detail := fmt.Sprintf("%d 个写入方 × %d 次: 成功 %d / 尝试 %d(其余是版本冲突后重读)", lockWorkers, lockSuccesses, succ, attempts)
	if len(problems) > 0 {
		return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: false, Detail: detail + " | " + strings.Join(problems, " | ")})
	}
	return diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: name, Passed: true, Detail: detail + ",版本号 = 初始 + 成功次数 ✓"})
}

// withVersion: 请求的版本号换成模型里这一行现在的版本号。
func (e *progEnv) withVersion(req map[string]any, m *command.State, op ir.CommandOp) map[string]any {
	key := command.Row{}
	for _, k := range op.Key {
		if k.Expr.Op != "input" {
			return nil
		}
		key[k.Column], _ = command.Canon(k.Type, req[k.Expr.Name])
	}
	row := findRow(m.Tables[op.Table], key)
	if row == nil {
		return nil
	}
	c := map[string]any{}
	for kk, vv := range req {
		c[kk] = vv
	}
	c[op.Lock.Expr.Name] = e.jsonOf(e.api.Request.Field(op.Lock.Expr.Name), rawOf(row[op.Lock.Column]))
	return c
}

// readVersion: 数据库里这一行现在的版本号(写入方读到的)。
func (e *progEnv) readVersion(req map[string]any, op ir.CommandOp) (int64, error) {
	var conds []string
	var args []any
	for _, k := range op.Key {
		args = append(args, req[k.Expr.Name])
		conds = append(conds, fmt.Sprintf("%s::text = $%d::text", pgx.Identifier{k.Column}.Sanitize(), len(args)))
	}
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s", pgx.Identifier{op.Lock.Column}.Sanitize(), pgx.Identifier{op.Table}.Sanitize(), strings.Join(conds, " AND "))
	conn, err := pgx.Connect(e.ctx, e.conn.Config().ConnString())
	if err != nil {
		return 0, err
	}
	defer conn.Close(e.ctx)
	var v int64
	for i, a := range args {
		args[i] = fmt.Sprint(a)
	}
	return v, conn.QueryRow(e.ctx, q, args...).Scan(&v)
}

// ---------------------------------------------------------------------------
// 重放(§5.5)
// ---------------------------------------------------------------------------

func (e *progEnv) replay() []Result {
	if len(e.api.Command.Gens) > 0 { // 生成(G2): 每次请求一个新的码,重放的结果本来就不同
		return nil
	}
	idem := -1
	for i, op := range e.ops {
		if op.Kind != "insert_idempotent" {
			return nil // 不可重入的操作: 重放会再写一次(可重入的检查是 R4 的 DRC)
		}
		if idem < 0 {
			idem = i
		}
	}
	if idem < 0 {
		return nil
	}
	var results []Result
	for _, aim := range []progAim{{idem, command.Created, 0}, {idem, command.Hit, 0}} {
		req := e.find(aim)
		if req == nil {
			results = append(results, diffResult(Result{Spec: e.api.ID, Suite: "diff", Case: "重放 " + aim.String(), Passed: false, Detail: "造不出这种请求"}))
			continue
		}
		var first map[string]any
		for n := 1; n <= 3; n++ {
			name := fmt.Sprintf("重放: %s 第 %d 次", aim, n)
			res, want, r := e.step(name, req)
			if n > 1 && res.Passed {
				var problems []string
				if want.Outcome != command.OK || (len(want.Ops) > idem && want.Ops[idem].Created) {
					problems = append(problems, "模型: 重放应该命中已有的行")
				}
				if d := e.sameOutputs(first, r.got); d != "" {
					problems = append(problems, "结果和第一次不同: "+d)
				}
				if e.createdOf(r.got) {
					problems = append(problems, "重放的 新建 应该是 false")
				}
				if len(problems) > 0 {
					res.Passed, res.Detail = false, res.Detail+" | "+strings.Join(problems, " | ")
					res = diffResult(res) // 创建时是通过的(没有计数),现在是失败: 计入早停的计数
				} else {
					res.Detail += " | 和第一次相同 ✓"
				}
			}
			if n == 1 {
				first = r.got
			}
			results = append(results, res)
		}
	}
	return results
}

// heldByFK: 键的每一列都是前面的操作读到的那一行的列,而且那些列(不能为空)是指向这张表的外键 → 这一行一定在。
func (e *progEnv) heldByFK(i int) bool {
	op := e.ops[i]
	if len(op.Key) == 0 {
		return false
	}
	ref, want := "", map[string]string{} // 前面的操作;这张表的列 → 那一行的列
	for _, k := range op.Key {
		if k.Expr == nil || k.Expr.Op != "ref" || (ref != "" && k.Expr.Ref != ref) {
			return false
		}
		ref, want[k.Column] = k.Expr.Ref, k.Expr.Name
	}
	for _, p := range e.ops[:i] {
		if p.Name != ref || p.NotFoundSkip {
			continue
		}
		t := e.cat[p.Table]
		for _, fk := range t.FKs {
			held := fk.RefTable == op.Table && len(fk.Cols) == len(want)
			for j := 0; held && j < len(fk.Cols); j++ {
				c := t.Col(fk.Cols[j])
				held = want[fk.RefCols[j]] == fk.Cols[j] && c != nil && c.NotNull
			}
			if held {
				return true
			}
		}
	}
	return false
}

// keyedBefore: 前面有按同一个键读 / 改同一张表的操作(找不到 = 那个操作先失败,这个操作不会找不到;G7 的检查)。
func (e *progEnv) keyedBefore(i int) bool {
	op := e.ops[i]
	for _, p := range e.ops[:i] {
		if p.Table != op.Table || p.NotFoundSkip || len(p.Key) != len(op.Key) || (p.Kind != "check" && p.Kind != "update" && p.Kind != "delete") {
			continue
		}
		same := true
		for j := range p.Key {
			same = same && p.Key[j].Column == op.Key[j].Column && command.Format(p.Key[j].Expr) == command.Format(op.Key[j].Expr)
		}
		if same {
			return true
		}
	}
	return false
}
