# 升级说明: 运行库入口的加固

对象: 从 v0.7.0(或者它之后的伪版本)升级运行库的项目。变更的清单在 [CHANGELOG.md](../../CHANGELOG.md);这里是每一项的细节。

请求到处理器之前经过的几层(`runtime/server/entry.go`):

```
请求体的上限 → AUTH_MODE 的那一层 → 认证 + 访问级别 → 路由 → Connect 的拦截器 → 处理器
```

## 1. 拒绝登录的原因码

以前: 认证器只能返回 `actor.ErrUnauthenticated`,客户端收到的永远是 `missing or invalid credentials`,分不清
「凭证作废了(可以删掉本机的凭证)」和别的拒绝。

现在认证器可以带一个原因码:

```go
func (a *myAuth) Authenticate(ctx context.Context, r *http.Request) (actor.Principal, error) {
	tok := bearer(r)
	if tok == "" {
		return actor.Principal{Level: actor.Public}, nil // 没有凭证 = 匿名(不是错误)
	}
	if !wellFormed(tok) {
		return actor.Principal{}, actor.Reject(actor.ReasonCredentialsMalformed)
	}
	sess, err := a.lookup(ctx, digest(tok)) // 按整张凭证的摘要找
	switch {
	case err != nil:
		return actor.Principal{}, err // 认证服务出错 = 503(不是 401)
	case sess == nil:
		return actor.Principal{}, actor.Reject(actor.ReasonCredentialsInvalid) // 不存在: 不细分
	case sess.Revoked:
		return actor.Principal{}, actor.Reject(actor.ReasonCredentialsRevoked) // 找到了 = 对方拿得出完整的凭证
	case sess.Expired():
		return actor.Principal{}, actor.Reject(actor.ReasonCredentialsExpired)
	}
	return actor.Principal{ID: sess.UserID, Level: actor.SignedIn}, nil
}
```

客户端收到的(Connect 的 JSON;gRPC / gRPC-Web 是同样的错误码、消息和 `grpc-status-details-bin`):

```
HTTP/1.1 401 Unauthorized
WWW-Authenticate: Bearer realm="api"

{"code":"unauthenticated","message":"CREDENTIALS_REVOKED: missing or invalid credentials",
 "details":[{"type":"google.rpc.ErrorInfo","value":"…","debug":{"reason":"CREDENTIALS_REVOKED","domain":"factory.runtime"}}]}
```

和业务拒绝(组合命令、聚合命令)的形状一样: 用 Connect 的库的客户端读 `ErrorInfo.reason`;别的客户端取消息里第一个 `: ` 之前的部分。

| 原因码 | 含义 | 可以对谁说 |
|---|---|---|
| `CREDENTIALS_MISSING` | 没带凭证(运行库自己判断: 接口要登录而请求是匿名的;只进指标和日志,回答仍然是 `sign-in required`) | 谁都可以 |
| `CREDENTIALS_MALFORMED` | 凭证的格式不对 | 谁都可以(只看请求的形状) |
| `CREDENTIALS_INVALID` | 凭证不对: 不存在、验证不过。不细分 | 谁都可以 |
| `CREDENTIALS_REVOKED` | 凭证已作废 | **只对拿得出完整的、验证通过的凭证的人** |
| `CREDENTIALS_EXPIRED` | 凭证过期 | 同上 |
| `ACCOUNT_DELETED` | 账号已删除 | 同上 |

**不要让原因码变成探测手段。** 判断的标准: 对方已经证明自己持有过这张凭证了吗?

- 可以细分: 按**整张凭证**(密文的摘要、验证通过的签名)找到了记录,记录的状态是作废 / 过期 / 账号已删除。
  拿得出完整凭证的人本来就是(曾经的)持有者,知道它作废了不多泄露什么。
- 不可以细分,一律 `CREDENTIALS_INVALID`(或者不给原因码):
  - 凭证不存在、签名不对、摘要对不上;
  - 只凭凭证里的一部分(账号名、凭证的编号、前缀)就能查到记录的 —— 这时区分「不存在」和「已作废 / 账号已删除」
    等于让人枚举账号和凭证的编号;
  - 登录接口(用户名 + 密码)的失败 —— 那是业务接口,不经过认证器,同样不要区分「没有这个账号」和「密码不对」。
- 回答的用时也不要随原因变化太多(查不到时也做一次同样代价的比较)。

原因码的写法: 大写字母开头,大写字母、数字、下划线,最长 63(`google.rpc.ErrorInfo` 的约定)。可以用自己的原因码
(例 `DEVICE_UNLINKED`);写法不对的原因码不会回给客户端(当作没有原因码)。指标里不同的原因码最多记 32 个,再多的记成 `OTHER`,
所以原因码要是固定的几个,不要把变量拼进去。

**向后兼容**: 认证器不改 = 回答和以前逐字节一样(`{"code":"unauthenticated","message":"missing or invalid credentials"}`)。

## 2. 请求体的上限

以前没有上限: 一个匿名的 64 MB 请求会被整个读进内存(公开的接口不需要任何凭证)。

现在所有入口(生成的接口、手写的服务、测试入口)默认 **1 MiB**,两处一起挡:

1. HTTP 这一层,在认证之前: `Content-Length` 超过上限 → 不读请求体,直接回答;没有 `Content-Length`(分块)→ 读到上限为止。
2. Connect 的处理器,按接口: 每条消息的大小,**解压之后的也算**(压缩后几 KB、解压后几百 MB 的请求同样被拒绝)。

超过的回答: `resource_exhausted`(HTTP 429;gRPC 的 `grpc-status: 8`)。在 HTTP 这一层按 `Content-Length` 拒绝的,消息是
`REQUEST_TOO_LARGE: the request body is larger than 1048576 bytes` + `ErrorInfo`;在 Connect 的处理器里发现的(分块、解压之后),
消息是 Connect 的库自己的(`message size … is larger than configured max …`),错误码相同。客户端请按错误码判断。

配置:

| 怎么设 | 例 | 说明 |
|---|---|---|
| `MAX_REQUEST_BYTES` | `2097152` | 默认值(字节)。`0` = 不限制 |
| `MAX_REQUEST_BYTES_BY_PATH` | `/files.v1.FileService/Upload=8388608,/hand.v1.Stream/=0` | 按路径: 接口,或者以 `/` 结尾 = 这个前缀下面的全部(最长的优先) |
| `server.WithMaxRequestBytes(path, n)` | `server.Run(build, server.WithMaxRequestBytes("/files.v1.FileService/Upload", 8<<20))` | 写在 main 里的同一件事(环境变量优先) |

升级时要看的:

- 有没有请求体会超过 1 MiB 的接口(上传、批量导入)→ 只对它放宽,别的保持默认值。
- 手写的流式处理器(整个请求体是一条流): HTTP 这一层的上限算的是整条流 → 对它的路径设 `0` 或者够大的值。
  WebSocket(升级连接)不受影响。
- 手写的服务用 `Builder` 收到的 `opts` 构造 Connect 的处理器时,第 2 处(解压之后的大小)对它同样生效;不用 `opts` 的
  只有第 1 处。
- 前面的网关、负载均衡如果已经有上限,两边取小的那个生效。

## 3. 指标页

以前: `/metrics` 挂在对外的端口上,只有 `AUTH_MODE=token` 时要认证。`AUTH_MODE=none` + 注册认证器(现在推荐的做法)时
不带任何凭证就能看到全部接口名、调用次数、用时分布、热键占比、消息积压。

现在由 `METRICS_ON_API_PORT` 决定对外的端口(`PORT`)上的 `/metrics`:

| 值 | 行为 | 什么时候是默认 |
|---|---|---|
| `off` | 不挂(404) | 设置了 `METRICS_PORT` 时(工厂生成的镜像默认 `METRICS_PORT=9090`) |
| `auth` | `AUTH_MODE=token`: 要服务的令牌(和以前一样);`AUTH_MODE=none`: 要运营级别(认证器认出的运营) | 没有设置 `METRICS_PORT` 时 |
| `open` | 不认证(以前 `AUTH_MODE=none` 时的行为) | 从不 |

`METRICS_PORT`(内部端口,不认证,只给 Prometheus)不变。启动日志里有一行 `metrics`,写明对外的端口上是哪一种;
配置成谁都看不了时(要运营、又没有注册认证器)是一条 WARN。

升级时要看的 —— 你的 Prometheus 从哪里抓:

| 现在的做法 | 升级后 | 要改什么 |
|---|---|---|
| 从 `METRICS_PORT` 抓 | 不变 | 不用改 |
| 从 `PORT` 抓,`AUTH_MODE=token`,带服务的令牌,没有设置 `METRICS_PORT` | 不变 | 不用改 |
| 从 `PORT` 抓,同时设置了 `METRICS_PORT` | 404 | 改成抓 `METRICS_PORT`;或者 `METRICS_ON_API_PORT=auth` / `open` |
| 从 `PORT` 抓,`AUTH_MODE=none`,不带凭证 | 401 | 设置 `METRICS_PORT` 改从那里抓(推荐);或者抓取时带运营的凭证;或者 `METRICS_ON_API_PORT=open`(只在这个端口不对外、或者前面另有一层挡着时) |

## 4. 被拒绝的请求可见

以前: 入口拒绝的请求(401 / 403 / 503)不经过 Connect 的拦截器,指标和日志里都没有 —— 撞库、客户端的凭证大面积失效在服务器上看不见。

现在:

- 指标 `rpc_rejected_total{procedure,code,reason}`(和 `rpc_requests_total` 分开: 被拒绝的请求没有到处理器,不进后者,也不进用时的直方图)。

  | reason | code | 什么时候 |
  |---|---|---|
  | `CREDENTIALS_MISSING` | `unauthenticated` | 接口要登录,请求没带凭证;`AUTH_MODE=token` 时没带服务的令牌 |
  | `CREDENTIALS_INVALID` | `unauthenticated` | 认证器拒绝、没给原因码;`AUTH_MODE=token` 时令牌不对 |
  | 认证器的原因码 | `unauthenticated` | `actor.Reject(原因码)` |
  | `LEVEL_NOT_ALLOWED` | `permission_denied` | 级别不够 / 服务下面没有登记的接口 |
  | `AUTH_UNAVAILABLE` | `unavailable` | 认证器出错(另有一条 ERROR 日志带原因) |
  | `REQUEST_TOO_LARGE` | `resource_exhausted` | 请求体超过上限(HTTP 这一层;生成的接口在 Connect 的处理器里发现的也算) |
  | `RATE_LIMITED` | (调用方给) | 运行库自己没有限流;手写的服务自己限流时用 `metrics.Rejected` 报上来 |

  `procedure` = 登记过的接口;服务下面没有登记的路径归成 `<服务的前缀>*`,别的路径归成 `other`(调用方随便写路径不会让标签无限增加)。

- 日志 `request rejected`: `procedure`、`path`(不带查询参数,最长 120 字节)、`code`、`reason`。**不记**请求头、凭证、调用方。
  一秒最多 20 条,省掉的条数写在下一条的 `suppressed` 里;指标不抽样。

- 手写的服务自己拒绝请求时(自己的限流、自己的检查):

  ```go
  metrics.Rejected("/hand.v1.Realtime/Connect", connect.CodeResourceExhausted.String(), server.ReasonRateLimited)
  ```

告警的例子(拒绝率突增;按自己的流量调门槛):

```yaml
- alert: RejectedRequestsSpike
  expr: sum by (reason) (rate(rpc_rejected_total[5m])) > 1 and sum by (reason) (rate(rpc_rejected_total[5m])) > 5 * sum by (reason) (rate(rpc_rejected_total[1h] offset 1h))
  for: 5m
```

还没有做的: 被拒绝的请求没有追踪的跨度;运行库自己的限流和并发上限;读请求体的超时(慢慢发请求体仍然会占着一个连接,
但不再占内存: 最多读到上限)。
