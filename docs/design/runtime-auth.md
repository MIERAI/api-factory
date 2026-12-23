# 运行库的认证、访问级别和「登录者」

状态: 已实现 · 2026-12-20

## 1. 问题

- 运行库的认证只有 `AUTH_MODE=token / none`: 整个服务一个共享令牌,分不出「谁」在调用。
- 「只能看 / 改自己的」只能把 `actor_id` 写成普通输入,再在服务前面放一层改写请求体的网关,保证它是真的。
  改写请求体要解码再编码,只能支持 Connect unary 的 POST: GET、gRPC、压缩都只能拒绝。
- 没有按接口的访问级别: 哪个接口给用户、哪个给运营,只能写在设计稿外面的表里。
- 运行库的测试入口(聚合的单元测试、重放、消费、超时)只靠 `FACTORY_TEST_*` 开关保护,开着的环境里谁都能调。

## 2. 设计

### 2.1 运行库: 可插拔的认证器(`runtime/actor`、`runtime/server`)

```go
// actor
type Level int            // Public / SignedIn / Operator
type Principal struct {   // 认证的结果
    ID    string          // 登录者的标识(运营可以为空)
    Level Level
}
type Authenticator interface {
    Authenticate(ctx context.Context, r *http.Request) (Principal, error)
}
func From(ctx context.Context) string            // 生成的代码取登录者
func PrincipalFrom(ctx context.Context) Principal

// server
func Run(build Builder, opts ...Option) error
func WithAuthenticator(a actor.Authenticator) Option
func TestPaths() []string                         // 运行库的全部测试入口
```

- 项目在 `main` 里注册认证器(`server.Run(build, server.WithAuthenticator(myAuth))`)。工厂不内置任何令牌的格式。
- 认证器的约定: 没有凭证 = `Principal{Level: Public}`(匿名,公开的接口照常);凭证不对 = `actor.ErrUnauthenticated`(401);
  别的错误(认证服务连不上 …)= 503,写日志(不当作「没有登录」,免得故障被看成攻击)。
- 位置: 一个 HTTP 中间件,在路由之前(`AUTH_MODE` 的那一层之后)。只看请求头和路径,不读请求体 ——
  Connect 的 GET、gRPC、gRPC-Web、压缩都和 POST 一样。错误按请求的协议写(`connect.ErrorWriter`),401 带 `WWW-Authenticate`。
- 结果放进 ctx: `actor.From(ctx)` = 登录者。聚合的 `Env.Actor` 也是它。

- 拒绝的原因码(2026-12-23 加): 认证器返回 `actor.Reject(原因码)` = 401 + 原因码(消息以原因码开头 + `google.rpc.ErrorInfo`,
  和业务拒绝同一种形状)。预置 `CREDENTIALS_MALFORMED / INVALID / REVOKED / EXPIRED`、`ACCOUNT_DELETED`,也可以用自己的。
  只对拿得出完整的、验证通过的凭证的人区分作废 / 过期 / 账号已删除;不存在、验证不过一律 `CREDENTIALS_INVALID`
  (否则原因码就成了枚举账号的手段)。细节和例子: [升级说明](../upgrade/runtime-entry.md) §1。
- 被拒绝的请求(401 / 403 / 503)进指标 `rpc_rejected_total{procedure,code,reason}` 和日志(不记凭证);同一份说明的 §4。

### 2.2 访问级别(设计稿的 `访问`)

```yaml
访问: 登录者          # 公开 / 登录者 / 运营
```

- **必填**,没写 = 编译错误(默认拒绝)。消息处理 / 状态机没有调用方,不能写。
- 生成的代码按接口登记级别(`handler.Access`: 过程名 → 级别),wiring 交给运行库。手写的服务用 `Service.Level` 给整个服务一个级别。
  挂载的服务下面没有登记的接口 = 拒绝;一个服务既没有 `Access` 也没有 `Level` = 启动失败。
- 检查: 没有登录 → 401;级别不同 → 403。**不是包含关系**: 运营调用 `访问: 登录者` 的接口也是 403
  (运营不代替用户操作;需要时另写 `访问: 运营` 的接口,把对象写成输入)。
- 运行库的测试入口(`TestPaths()`: 聚合的单元测试 / 重放、消费、超时)一律要 运营。

### 2.3 「登录者」作为取值来源

| 哪里 | 写法 | 生成的代码 |
|---|---|---|
| 查询 | 数据来源的 `固定条件: owner_id = 登录者`(文本的列,`=` / `<>`) | SQL 参数 `factory_actor` ← `actor.From(ctx)` |
| 组合命令 | 操作的 `键` / `值` / `设置` / `条件`、`发出` 的值写 `登录者` | 开头取 `actor.From(ctx)`,空 → `unauthenticated` |
| 聚合命令 / 聚合读取 | `键: 登录者`(R7 已有) | `Env.Actor` / 键 = 登录者 |

- 请求(proto)里没有这个字段: 客户端没有东西可以伪造。
- 用到 `登录者` 的 API 必须 `访问: 登录者`(编译检查)。
- 核心代数加了一个元件 `actor()`(文本,不为空): 参考求值器从参数 `factory_actor` 取,SQL 是同名参数。元件认证覆盖 `=` / `<>`、大小写、
  `%` 这类字符;变异「SQL 不区分大小写」要被抓到。
- 还不支持: 新建 / 按键更新 的 `设置` 写 `登录者`(编译报错,请用组合命令)。

### 2.4 验收

- 测试环境(`FACTORY_TEST_ACTOR=1`)认两个请求头: `X-Factory-Actor: <标识>`(登录者)/ `X-Factory-Operator`(运营)。
  这时不调用注册的认证器 —— 验收不需要知道项目的令牌格式。生产不认(和 `X-Factory-Now` 一样,开着时启动日志有 WARN)。
- 人写的例子: `例子.登录者`(默认)/ 每个用例的 `登录者`。用到登录者的 API 每个用例都要有。没写的按级别: 公开 = 匿名,
  登录者 = 一个固定的测试用户,运营 = 运营。聚合的例子里的用户就是登录者(R7 的 `键: 登录者`)。
- 差分测试: 登录者是请求的一个维度。查询: 从数据里和登录者比较的列的值里选,另加一个「没有数据的人」;
  没有请求参数、只按登录者筛选的查询,覆盖条件不足时从 登录者 × 时间的探针 里补请求(随机的请求去重之后只剩一种);
  组合命令: 现有行的人 / 新的人,按键找行时约 1/4 换成别人(期待 找不到,别人的行不变);
  `键: 登录者` 的聚合: 表的参考里属于例子的登录者的值跟着请求的登录者换(r7-aggregates.md §7.2)。
- 自动用例(每个 API): 没有登录 → 401、级别不够 → 403(登录者的 API 用运营调用,运营的 API 用登录者调用);
  用到登录者的 API: 请求里没有绑定登录者的字段;查询: 在人写的例子的请求里多写那个列(值 = 别人),结果不变。
  每次验收另外检查每个测试入口: 没有登录 → 401、登录者 → 403。
- 压测(EXPLAIN): 登录者固定为一个人。

## 3. 迁移

### 3.1 已有的设计稿

每个 API 加一行 `访问:`(风险 的下面)。以前没有访问级别 = 谁都能调,所以和以前一样的是 `访问: 公开`。
手写的式样书(`spec.yaml`)加 `api.access: public`。消息处理 / 状态机不加。

AI 审查的指纹不计 `访问: 公开`(和 `access: public`)这一行: 补写不改变行为,不重新审查。改成 登录者 / 运营(或者从它们改回 公开)会重新审查。

### 3.2 以前用网关的请求头(`FACTORY_ACTOR_HEADER`)的项目

以前: 网关认证,把登录者写进一个请求头(`FACTORY_ACTOR_HEADER` = 头的名字),运行库原样相信它;
聚合的 `键: 登录者` 从这里取。

现在有两条路:

1. **不改部署**: `FACTORY_ACTOR_HEADER` 照旧。运行库把它当作一个认证器(`actor.GatewayHeader`): 头有值 = 登录者,没有 = 匿名。
   要做的只是给用到登录者的 API 写 `访问: 登录者`(不写就编译失败)。网关仍然必须总是设置或删掉这个头(客户端不能直接连服务)。
2. **换成认证器**(推荐): 在 `main` 里 `server.Run(build, server.WithAuthenticator(a))`,`a` 验证令牌(签名、期限 …)
   给出 `Principal`。然后删掉 `FACTORY_ACTOR_HEADER`(两个都设置 = 启动失败)和网关里认证 / 改写请求体的部分。

以前把登录者写成普通输入(`actor_id`)、靠网关改写请求体的: 把条件 / 值改成 `登录者`、删掉那个输入
(proto 的字段号由 `proto.lock` 保留为 reserved),再删掉网关的改写 —— 之后 GET、gRPC、压缩都能用了。

### 3.3 不兼容的地方

- 设计稿没有 `访问` = 编译错误;手写的式样书没有 `api.access` = 检查失败。
- `server.Service` 多了 `Access` / `Level`: 手写的服务(自己构造 `server.Service` 的)要给一个级别,否则启动失败。
- `actor.NewInterceptor` 删掉了(认证在中间件里做)。
- 测试的登录者请求头从 `X-Test-Actor`(经 `FACTORY_ACTOR_HEADER`)改成 `FACTORY_TEST_ACTOR=1` + `X-Factory-Actor`。
- `AUTH_MODE=none` 且没有认证器: 只有 `访问: 公开` 的接口回答(别的都是 401)。
- 运行库的测试入口要 运营(验收执行器已经带上)。

## 4. 和提案的差异

- 认证器的参数是整个 `*http.Request`(不只是请求头: 将来可以看客户端证书 / 来源地址);结果只有标识和级别(没有任意的角色列表和属性)。
- 认证在路由之前的 HTTP 中间件里做,不在 Connect 的拦截器里: 测试入口、手写的非 Connect 处理器也经过同一道检查。
- 级别的名字是 公开 / 登录者 / 运营(不用业务的词);级别不是包含关系。
- 不加 `AUTH_MODE=plugin`: 注册了认证器就用它;`AUTH_MODE` 仍然是外面那一层(服务对服务的共享令牌 / 平台认证)。
- 测试的登录者有自己的开关 `FACTORY_TEST_ACTOR`(不借用 `FACTORY_TEST_FAULTS`)。
- 查询里 `登录者` 写在 `固定条件`(不是 `筛选`: 筛选的值来自请求)。
- 没有给 `actor_id` 的旧写法留过渡期: 工厂以前没有这种写法(那是项目自己的输入),没有东西要兼容。
