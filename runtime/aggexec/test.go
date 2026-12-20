package aggexec

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/MIERAI/api-factory/runtime/aggregate"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// 测试钩子(和 R3 ⚖️ D3 同一个规则: 只在测试环境的环境变量打开时生效,生产环境请求头无效)。
const (
	// SeedHeader: 这次请求的随机种子(十进制的 uint64)。只在 FACTORY_TEST_SEED=1 时认
	SeedHeader = "X-Factory-Seed"
	// TestPath: 纯函数的测试入口(只在 FACTORY_TEST_FAULTS=1 时响应): 验收的参考模型用同一个纯函数算期待值(§7.1)
	TestPath = "/factory.test/aggregate"
)

// TestSeedEnv: 这个环境变量为 "1" 时才认 SeedHeader。
const TestSeedEnv = "FACTORY_TEST_SEED"

type seedKey struct{}

// WithSeed: ctx 里放进这次请求的种子(测试 / 自己组装 handler 时用)。
func WithSeed(ctx context.Context, seed uint64) context.Context {
	return context.WithValue(ctx, seedKey{}, seed)
}

// SeedFrom: ctx 里的这次请求的种子(测试的请求头 / WithSeed;没有 = false)。
func SeedFrom(ctx context.Context) (uint64, bool) {
	s, ok := ctx.Value(seedKey{}).(uint64)
	return s, ok
}

// TestSeedEnabled: FACTORY_TEST_SEED=1。
func TestSeedEnabled() bool { return os.Getenv(TestSeedEnv) == "1" }

// SeedFromHeader: 请求头 → 种子。testSeed = false(生产)时总是没有;格式不对 → 错误(测试写错了,不能悄悄用随机的)。
func SeedFromHeader(h http.Header, testSeed bool) (uint64, bool, error) {
	if !testSeed {
		return 0, false, nil
	}
	v := h.Get(SeedHeader)
	if v == "" {
		return 0, false, nil
	}
	s, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false, connect.NewError(connect.CodeInvalidArgument, errors.New(SeedHeader+": want a decimal uint64, got "+strconv.Quote(v)))
	}
	return s, true, nil
}

// NewSeedInterceptor: FACTORY_TEST_SEED=1 时把请求头 X-Factory-Seed 放进 ctx;否则什么都不做。
func NewSeedInterceptor() connect.UnaryInterceptorFunc {
	testSeed := TestSeedEnabled()
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if !testSeed {
				return next(ctx, req)
			}
			s, ok, err := SeedFromHeader(req.Header(), true)
			if err != nil {
				return nil, err
			}
			if ok {
				ctx = WithSeed(ctx, s)
			}
			return next(ctx, req)
		}
	}
}

// ---------------------------------------------------------------------------
// 纯函数的测试入口
// ---------------------------------------------------------------------------

// ApplyRequest: 测试入口的请求。State = nil: 聚合不存在(用初始状态)。
type ApplyRequest struct {
	API    string          `json:"api"`
	State  json.RawMessage `json:"state,omitempty"`
	Schema int             `json:"schema,omitempty"` // 0 = 当前的结构版本
	Input  json.RawMessage `json:"input"`
	Now    time.Time       `json:"now"`
	Seed   uint64          `json:"seed,string"`
	Actor  string          `json:"actor"`
	Refs   json.RawMessage `json:"refs,omitempty"` // 参考的值({名字: 值 | null};R7-2)
	// RefView: 不执行纯函数,只算参考 RefView(另一种聚合)的视图: State / Schema = 那份聚合的状态 → ApplyResult.View
	RefView string `json:"ref_view,omitempty"`
	// Prepared: Input 已经是预处理之后的(重放: 操作记录里的);false + 命令有预处理 = Input 是原样的,先预处理(G6)
	Prepared bool `json:"prepared,omitempty"`
}

// ApplyResult: 只有纯函数(和初始、迁移、视图)的结果,不碰数据库。
type ApplyResult struct {
	State  json.RawMessage `json:"state,omitempty"` // 新状态(拒绝 / panic 时没有)
	Schema int             `json:"schema"`          // 当前的结构版本
	Result json.RawMessage `json:"result,omitempty"`
	View   json.RawMessage `json:"view,omitempty"`
	Events json.RawMessage `json:"events,omitempty"`
	Reject *RejectInfo     `json:"reject,omitempty"`
	// Input: 预处理之后的输入(命令有预处理、执行了预处理时;= 操作记录里的 input)。G6
	Input json.RawMessage `json:"input,omitempty"`
	// Internal: 规则的错误(panic、状态解不开、没声明的原因码 …)
	Internal string `json:"internal,omitempty"`
}

// Applier: 一个 API 的纯的部分(测试入口、例子的单元测试用;不碰数据库)。
type Applier interface {
	Apply(r ApplyRequest) ApplyResult
}

var (
	regMu    sync.Mutex
	registry = map[string]Applier{}
)

// Register: 生成的代码在 init 里登记每个聚合命令 / 聚合读取(测试入口、重放)。
func Register(api string, a Applier) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[api] = a
}

// Registered: 登记过的 API(排好序)。
func Registered() []string {
	regMu.Lock()
	defer regMu.Unlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Apply: 只执行纯的部分(初始 / 迁移 / 纯函数 / 视图)。
func (c *Command[S, I, R]) Apply(r ApplyRequest) ApplyResult {
	a := c.Aggregate
	out := ApplyResult{Schema: a.Schema}
	env := aggregate.Env{Now: r.Now, Seed: r.Seed, Actor: r.Actor}
	env.Now = inZone(env.Now, a.Location)
	if r.RefView != "" {
		for _, ref := range c.Refs {
			if ref.Name == r.RefView && ref.view != nil {
				v, err := ref.view(r.State, r.Schema, env)
				if err != nil {
					out.Internal = err.Error()
				}
				out.View = v
				return out
			}
		}
		out.Internal = "no aggregate ref " + r.RefView
		return out
	}
	var s S
	if r.State == nil {
		s = a.New(env)
	} else {
		var err error
		schema := r.Schema
		if schema == 0 {
			schema = a.Schema
		}
		if s, err = a.decode(r.State, schema); err != nil {
			out.Internal = "stored state cannot be read: " + err.Error()
			return out
		}
	}
	missing := c.missingRef(r.Refs)
	raw := r.Input
	if c.Prepare != nil && !r.Prepared && missing == nil { // G6: 原样的输入 → 预处理
		pi, err := c.Prepare(raw, r.Refs, env)
		if err != nil {
			out.Internal = "prepare: " + err.Error()
			return out
		}
		raw, out.Input = pi, pi
	}
	var in I
	if c.Prepare == nil || r.Prepared || missing == nil {
		if err := strictUnmarshal(raw, &in); err != nil {
			out.Internal = "input: " + c.redact(err).Error()
			return out
		}
	}
	var ns S
	var res R
	var events []aggregate.Event
	var ferr error
	var p any
	if missing != nil {
		ferr = missing
	} else {
		ns, res, events, ferr, p = call(c.fn(r.Refs), s, in, env)
	}
	switch {
	case p != nil:
		out.Internal = "panic"
		return out
	case ferr != nil:
		rj, ok := aggregate.AsRejection(ferr)
		if !ok || !contains(a.Reasons, rj.Code) {
			out.Internal = "bad rejection: " + ferr.Error()
			return out
		}
		f := rejected(rj.Code, rj.Message)
		out.Reject = &RejectInfo{Code: f.Code.String(), Reason: f.Reason, Message: f.Msg}
		return out
	}
	var err error
	if out.State, err = json.Marshal(ns); err != nil {
		out.Internal = err.Error()
		return out
	}
	if out.Result, err = json.Marshal(res); err != nil {
		out.Internal = err.Error()
		return out
	}
	if _, ej, err := c.messages(events); err != nil {
		out.Internal = "events: " + err.Error()
		return out
	} else {
		out.Events = ej
	}
	if c.View != nil {
		v, p := callView(c.View, ns, env)
		if p != nil {
			out.Internal = "view panic"
			return out
		}
		out.View, _ = json.Marshal(v)
	}
	return out
}

// Apply: 只执行纯的部分(初始 / 迁移 / 视图)。
func (v *View[S]) Apply(r ApplyRequest) ApplyResult {
	a := v.Aggregate
	out := ApplyResult{Schema: a.Schema}
	env := aggregate.Env{Now: r.Now, Seed: r.Seed, Actor: r.Actor}
	env.Now = inZone(env.Now, a.Location)
	var s S
	if r.State == nil {
		s = a.New(env)
	} else {
		var err error
		schema := r.Schema
		if schema == 0 {
			schema = a.Schema
		}
		if s, err = a.decode(r.State, schema); err != nil {
			out.Internal = "stored state cannot be read: " + err.Error()
			return out
		}
	}
	x, p := callView(v.Fn, s, env)
	if p != nil {
		out.Internal = "view panic"
		return out
	}
	out.View, _ = json.Marshal(x)
	return out
}

// TestHandler: 测试环境(FACTORY_TEST_FAULTS=1)的纯函数入口: POST ApplyRequest → ApplyResult。生产环境 404。
func TestHandler() http.Handler {
	enabled := txn.TestFaultsEnabled()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req ApplyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		regMu.Lock()
		a := registry[req.API]
		regMu.Unlock()
		if a == nil {
			http.Error(w, "unknown aggregate API "+strconv.Quote(req.API), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.Apply(req))
	})
}

// RejectInfo: 业务拒绝(测试入口的结果)。
type RejectInfo = storedError

// missingRef: 参考的值里,找不到时 = 原因码 的参考是 null → 业务拒绝。
func (c *Command[S, I, R]) missingRef(refs json.RawMessage) error {
	if len(c.Refs) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(refs, &m)
	for _, r := range c.Refs {
		if v, ok := m[r.Name]; r.Missing != "" && (!ok || string(v) == "null") {
			return aggregate.Reject(r.Missing, "reference "+r.Name+" not found")
		}
	}
	return nil
}
