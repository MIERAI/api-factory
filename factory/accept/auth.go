package accept

// 验收的调用方(docs/design/runtime-auth.md): 被测服务器在 FACTORY_TEST_ACTOR=1 时认请求头 X-Factory-Actor(登录者)/
// X-Factory-Operator(运营),注册的认证器不调用 —— 验收不需要知道项目的令牌格式。
//
// 请求(map)里的 ActorKey 不是请求字段,是这个请求的调用方: 登录者的标识,或者 AnonymousActor / OperatorActor。
// 没写 = 按 API 的访问级别的默认(公开 = 匿名,登录者 = DefaultActor,运营 = 运营)。测试入口一律以运营调用。

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"

	"github.com/MIERAI/api-factory/runtime/actor"

	"apifactory/factory/ir"
)

// ActorKey: 请求(map)里的这个键 = 调用方(不进请求体)。人写的用例的 登录者、差分测试选的登录者都放这里。
const ActorKey = "$actor"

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
		if k != NowKey && k != ActorKey {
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
