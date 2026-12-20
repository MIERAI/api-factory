package accept

// 验收的调用方(docs/design/runtime-auth.md): 被测服务器在 FACTORY_TEST_ACTOR=1 时认请求头 X-Factory-Actor(登录者)/
// X-Factory-Operator(运营),注册的认证器不调用 —— 验收不需要知道项目的令牌格式。
//
// 请求(map)里的 ActorKey 不是请求字段,是这个请求的调用方: 登录者的标识,或者 AnonymousActor / OperatorActor。
// 没写 = 按 API 的访问级别的默认(公开 = 匿名,登录者 = DefaultActor,运营 = 运营)。测试入口一律以运营调用。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/server"

	"apifactory/factory/command"
	"apifactory/factory/core"
	"apifactory/factory/ir"
	"apifactory/factory/spec"
)

// ActorKey: 请求(map)里的这个键 = 调用方(不进请求体)。人写的用例的 登录者、差分测试选的登录者都放这里。
const ActorKey = command.ActorInput

const (
	AnonymousActor = "$anonymous" // 没有登录(不带任何凭证)
	OperatorActor  = "$operator"  // 运营
	DefaultActor   = "factory-test-user"
	testOperatorID = "factory-test"
)

var access struct {
	sync.RWMutex
	level map[string]string // "/包.服务/方法" → public / signed_in / operator
}

// registerAccess: 计划里每个 API 的访问级别(按路径)。
func registerAccess(plan *ir.Plan) {
	access.Lock()
	defer access.Unlock()
	if access.level == nil {
		access.level = map[string]string{}
	}
	for _, a := range plan.APIs {
		access.level["/"+a.ProtoPackage+"."+a.Service+"/"+a.Method] = a.Access
	}
}

func levelOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	access.RLock()
	defer access.RUnlock()
	return access.level[u.Path]
}

// SeedKey: 请求(map)里的这个键 = 随机的种子(请求头 X-Factory-Seed;有 生成 的组合命令,G2)。
const SeedKey = "$seed"

// setSeed: 请求头 X-Factory-Seed(请求里有 SeedKey 时)。
func setSeed(h http.Header, req map[string]any) {
	if s, ok := req[SeedKey]; ok && s != nil {
		h.Set(aggexec.SeedHeader, fmt.Sprint(s))
	}
}

// setCaller: 请求头 = 这个请求的调用方(ActorKey,没有 = 按 API 的级别的默认)。已经设置了测试的请求头的不改。
// 部署后的验收(API_TOKEN): 服务器 AUTH_MODE=token 的令牌另外带上。
func setCaller(h http.Header, rawURL string, req map[string]any) {
	if t := os.Getenv("API_TOKEN"); t != "" {
		h.Set("Authorization", "Bearer "+t)
	}
	if h.Get(actor.TestHeader) != "" || h.Get(actor.TestOperatorHeader) != "" {
		return
	}
	who, _ := req[ActorKey].(string)
	if who == "" {
		switch levelOf(rawURL) {
		case "signed_in":
			who = DefaultActor
		case "operator":
			who = OperatorActor
		default:
			who = AnonymousActor
		}
	}
	switch who {
	case AnonymousActor:
	case OperatorActor:
		h.Set(actor.TestOperatorHeader, testOperatorID)
	default:
		h.Set(actor.TestHeader, who)
	}
}

// withoutMeta: 去掉不是请求字段的键(NowKey、ActorKey)的副本(请求体里不能有它们)。
func withoutMeta(req map[string]any) map[string]any {
	out := make(map[string]any, len(req))
	for k, v := range req {
		if k != NowKey && k != ActorKey && k != SeedKey {
			out[k] = v
		}
	}
	return out
}

// postTest: 运行库的测试入口(server.TestPaths;访问级别 = 运营)。
func postTest(rawURL string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequest(http.MethodPost, rawURL, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(actor.TestOperatorHeader, testOperatorID)
	if t := os.Getenv("API_TOKEN"); t != "" {
		r.Header.Set("Authorization", "Bearer "+t)
	}
	return http.DefaultClient.Do(r)
}

// ---------------------------------------------------------------------------
// 差分测试(查询)的登录者
// ---------------------------------------------------------------------------

// nobodyActor: 数据里没有的登录者(结果 = 空;没有写过的人)。
const nobodyActor = "factory-nobody"

// withActor: 用到 登录者 的查询(固定条件 列 = 登录者): 请求没有登录者时补上一个。按请求的内容确定地选
// (参考求值器和发出的请求用同一个): 数据里那些列的值(自己的行)或者 nobodyActor(没有写过的人)。
func (e *diffEnv) withActor(ps core.Params) core.Params {
	if len(e.actorCols) == 0 {
		return ps
	}
	if _, ok := ps[core.ActorParam]; ok {
		return ps
	}
	cands := e.actorCands()
	keys := make([]string, 0, len(ps))
	for k := range ps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnv.New32a()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s;", k, core.Canonical(ps[k]))
	}
	out := core.Params{core.ActorParam: cands[int(h.Sum32()%uint32(len(cands)))]}
	for k, v := range ps {
		out[k] = v
	}
	return out
}

// actorCands: 数据里和登录者比较的列的值(不为空、不超过登录者的最大长度;排序)+ nobodyActor。
func (e *diffEnv) actorCands() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range e.rows {
		for _, c := range e.actorCols {
			s, ok := r[c].(string)
			if ok && s != "" && len(s) <= actor.MaxLen && strings.TrimSpace(s) == s && !hasControl(s) && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return append(out, nobodyActor)
}

// hasControl: 有请求头里不能写的控制字符。
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// ---------------------------------------------------------------------------
// 自动用例: 访问级别(没登录 → 401、级别不够 → 403)和冒充
// ---------------------------------------------------------------------------

// accessResults: 一个 API 的访问级别的自动用例。级别的检查在路由之前(请求体不解析),所以请求体用 {}。
//   - 登录者 / 运营: 没登录 → 401
//   - 登录者: 以运营调用 → 403(级别不是包含关系);运营: 以登录者调用 → 403
//   - 用到 登录者 的 API: 请求里没有绑定登录者的字段(客户端没有办法指定别人)
func accessResults(rawURL string, api *ir.API, plan *ir.Plan) []Result {
	res := func(name string, ok bool, detail string) Result {
		return Result{Spec: api.ID, Suite: "auto:访问", Case: name, Passed: ok, Detail: detail}
	}
	var out []Result
	check := func(name, who string, want int) {
		ok, d := expectStatus(rawURL, who, want)
		out = append(out, res(name, ok, d))
	}
	switch api.Access {
	case "signed_in":
		check("没登录 → 401", AnonymousActor, 401)
		check("运营调用登录者的 API → 403", OperatorActor, 403)
	case "operator":
		check("没登录 → 401", AnonymousActor, 401)
		check("登录者调用运营的 API → 403", DefaultActor, 403)
	}
	if cols := actorColumns(api, plan); len(cols) > 0 {
		var bad []string
		for _, c := range cols {
			if api.Request.Field(c) != nil {
				bad = append(bad, c)
			}
		}
		ok, detail := len(bad) == 0, "请求里没有 "+strings.Join(cols, ", ")+"(只从登录者取)"
		if !ok {
			detail = "请求里有绑定登录者的字段 " + strings.Join(bad, ", ") + ": 客户端可以冒充别人"
		}
		out = append(out, res("冒充别人: 请求里没有登录者的字段", ok, detail))
	}
	return out
}

// impersonation: 用到 登录者 的查询: 在人写的用例的请求里加上绑定登录者的列(值 = 别人)→ 结果和不加时一样(多余的字段被忽略)。
func impersonation(rawURL string, api *ir.API, c spec.Case) []Result {
	cols := actorColumns(api, nil)
	if len(cols) == 0 || api.Pipeline == nil || c.Actor == "" || c.Expect.Code != "" || len(c.Steps) > 0 {
		return nil
	}
	req := map[string]any{}
	for k, v := range c.Request {
		req[k] = v
	}
	for _, col := range cols {
		if _, ok := req[col]; !ok {
			req[col] = c.Actor + "-someone-else"
		}
	}
	body := func(r map[string]any) (int, string) {
		code, text, err := postJSON(rawURL, c.Actor, withoutMeta(r), c.Now)
		if err != nil {
			return 0, err.Error()
		}
		return code, text
	}
	c0, t0 := body(c.Request)
	c1, t1 := body(req)
	ok := c0 == c1 && t0 == t1 && c0 == 200
	detail := fmt.Sprintf("加上 %s = 别人: %d %s", strings.Join(cols, ", "), c1, clip(t1))
	if !ok {
		detail = fmt.Sprintf("加上 %s = 别人后结果变了: 不加 %d %s / 加 %d %s", strings.Join(cols, ", "), c0, clip(t0), c1, clip(t1))
	}
	return []Result{{Spec: api.ID, Suite: "auto:访问", Case: "冒充别人: 请求里多写 " + strings.Join(cols, ", ") + " 无效(" + c.Name + ")", Passed: ok, Detail: detail}}
}

// testEntryResults: 运行库的测试入口(server.TestPaths)只有运营能调: 没登录 → 401,登录者 → 403。
func testEntryResults(baseURL string) []Result {
	var out []Result
	for _, p := range server.TestPaths() {
		u := strings.TrimRight(baseURL, "/") + p
		ok, d := expectStatus(u, AnonymousActor, 401)
		out = append(out, Result{Spec: "runtime", Suite: "auto:访问", Case: "测试入口 " + p + " 没登录 → 401", Passed: ok, Detail: d})
		ok, d = expectStatus(u, DefaultActor, 403)
		out = append(out, Result{Spec: "runtime", Suite: "auto:访问", Case: "测试入口 " + p + " 登录者 → 403", Passed: ok, Detail: d})
	}
	return out
}

// actorColumns: 和登录者绑定的列(查询: 列 = 登录者 的条件;命令: 键 / 值 = 登录者),排序去重。
// 成对的表(plan.Pairs)的两列不算: (登录者, 输入.x) 和 (输入.x, 登录者) 是双向的关系的两行,不是冒充。
func actorColumns(api *ir.API, plan *ir.Plan) []string {
	seen := map[string]bool{}
	if api.Pipeline != nil {
		var walk func(x *core.Expr)
		walk = func(x *core.Expr) {
			if x == nil {
				return
			}
			if x.Op == "cmp" && len(x.Args) == 2 {
				a, b := x.Args[0], x.Args[1]
				if a.Op == "actor" {
					a, b = b, a
				}
				if a.Op == "col" && b.Op == "actor" {
					seen[a.Name] = true
				}
			}
			for _, y := range x.Args {
				walk(y)
			}
		}
		for _, st := range api.Pipeline.Steps {
			walk(st.Pred)
		}
	}
	if api.Command != nil {
		for _, op := range command.OpsOf(api.Command) {
			var pr *ir.Pair
			if plan != nil {
				pr = plan.PairOf(op.Table)
			}
			for _, v := range append(append([]ir.CommandVal{}, op.Key...), op.Values...) {
				if pr != nil && (v.Column == pr.A || v.Column == pr.B) {
					continue
				}
				if v.Expr != nil && v.Expr.Op == "actor" {
					seen[v.Column] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// expectStatus: 以 who 调用(请求体 {})→ HTTP 状态码要是 want。
func expectStatus(rawURL, who string, want int) (bool, string) {
	code, text, err := postJSON(rawURL, who, map[string]any{}, "")
	if err != nil {
		return false, err.Error()
	}
	if code != want {
		return false, fmt.Sprintf("want HTTP %d, got %d %s", want, code, clip(text))
	}
	return true, fmt.Sprintf("HTTP %d %s", code, clip(text))
}

// postJSON: 以 who 发一个 Connect 的 JSON 请求。返回 HTTP 状态码和响应体。
func postJSON(rawURL, who string, body map[string]any, now string) (int, string, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, "", err
	}
	r, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(b))
	if err != nil {
		return 0, "", err
	}
	r.Header.Set("Content-Type", "application/json")
	if now != "" {
		r.Header.Set(NowHeader, now)
	}
	setCaller(r.Header, rawURL, map[string]any{ActorKey: who})
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(text), nil
}

func clip(s string) string {
	if len(s) > 160 {
		return s[:160] + "…"
	}
	return s
}
