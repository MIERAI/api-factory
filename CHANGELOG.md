# 变更记录

每个版本三栏: 新增、行为变化、升级步骤。1.0 之前小版本可以有不兼容的改动,但一定写在「行为变化」里。
v0.7.0 和更早的版本没有补记(见各个合并请求)。

## 未发布(v0.7.0 之后)

### 计数标签(NTAG 424 DNA): 字节顺序改正、乱序

**新增**

- `计数标签: { …, 乱序: 32 }`: 很多人先后碰同一个标签、请求到达的顺序不一样时,晚到的也认;同一次碰只认一次。
  样例 `design/venues/TapVenue.yaml`,说明 docs/design/g7-code-verify.md §3.3。平台表 `factory_code_windows`(写了 `乱序` 才有)。
- 聚合命令的 `参考` 最多 6 个(以前 4 个)。
- 一览的验收: `关联` 的列是(不能为空的)外键时,不再要求覆盖「找不到时」。
- 组合命令的验收: `检查` / `更新` 的键是外键的列、或者前面按同一个键读过时,不再要求覆盖「不存在」(造不出来);`验证` 的码和 `摘要(输入.x)` 的原文从同一行取(凭票确认这类命令)。
- `验证.标签`(标签的 UID)、路径可以以 `名字.` 结尾(`/v/t.`)、运行库 `verify.TagKeyFor`(标签的别的用途的密钥)。

**行为变化**

- **计数标签的 URL 里的计数器改成高字节在前**(以前当成低字节在前,和真的标签不一样: 真的标签的码会被拒绝)。
  计数器 = 回文的码(例 `000000`)不受影响。`verify.SUN.Issue` 造出来的 URL 也跟着变。

**升级步骤**

- 没有用 计数标签: 不用做什么。用了: 测试里写死的 `ctr=` / `cmac=` 重新算;`factory_code_counters` 里以前(用测试的码)存的值清掉。
- 用 `乱序`: 运行库升到有它的版本,并把 `db/schema/zz_factory_code_windows.sql` 放进迁移。

### 命令里的 今天

**新增**

- 请求的组合命令的 值 / 键 / 设置 / 条件 可以写 `今天`: 请求开始的时刻在领域的 `时区` 里的日期(写进 / 比较 `date` 的列)。
  和 `现在` 来自同一个时刻。用途: 每天的次数上限按 (谁, 日期) 一天一行,不用清零。样例: `design/runs/ClaimDailyRun.yaml`。
- 运行库的包 `runtime/localdate`(时区的数据编进二进制;只有用到 `今天` 的服务才引用它)。
- 组合命令的状态差分: 某种结果没有凑够 4 次时,再补几个请求(每个最多换 8 份随机状态)。条件不变;已经够的 API 不多发请求。
- 性能检查: 键里有 `今天` 的表,数据按每个 (键的其他列) 4 天造;别的表的数据不变。

**行为变化**

- 没有。没有写 `今天` 的 API 的生成物逐字节不变;验收的造数据和原来的请求也不变(只有以前会报覆盖不足的种子,后面多补几个请求)。

**升级步骤**

- 不用 `今天`: 不用做什么。用 `今天`: `github.com/MIERAI/api-factory/runtime` 要升到有 `localdate` 的版本。

### 运行库入口的加固

详细说明和例子: [docs/upgrade/runtime-entry.md](docs/upgrade/runtime-entry.md)。

**新增**

- 拒绝登录(401)可以带原因码: 认证器返回 `actor.Reject(原因码)`,运行库把它回给客户端 —— 消息以原因码开头 +
  `google.rpc.ErrorInfo`(domain `factory.runtime`),和业务拒绝同一种形状,Connect / gRPC / gRPC-Web 都一样。
  预置的原因码: `CREDENTIALS_MISSING`、`CREDENTIALS_MALFORMED`、`CREDENTIALS_INVALID`、`CREDENTIALS_REVOKED`、
  `CREDENTIALS_EXPIRED`、`ACCOUNT_DELETED`;认证器也可以用自己的。哪些原因适合对外见升级说明。
- 请求体的上限: 所有入口默认 1 MiB(`MAX_REQUEST_BYTES`),解压之后的大小也算;按接口或按服务放宽
  (`MAX_REQUEST_BYTES_BY_PATH`、`server.WithMaxRequestBytes`)。超过 = `resource_exhausted`(HTTP 429),原因码 `REQUEST_TOO_LARGE`。
- 被拒绝的请求可见: 指标 `rpc_rejected_total{procedure,code,reason}` 和日志 `request rejected`
  (认证失败、级别不够、认证器出错、请求过大;不记凭证和请求头;一秒最多 20 条日志,指标照常计数)。
  手写的服务自己拒绝请求(例: 自己的限流)时调用 `metrics.Rejected(接口, 错误码, 原因码)` 进同一个指标。
- `METRICS_ON_API_PORT`(`off` / `auth` / `open`): 指标页在对外的端口上怎么办。启动日志里说明指标页挂在哪里、谁能看。
- 空闲的保持连接 120 秒后关闭(以前没有上限)。

**行为变化**

- **请求体超过 1 MiB 的请求现在被拒绝**(以前没有上限)。
- **对外的端口(`PORT`)上的 `/metrics`**:
  - 设置了 `METRICS_PORT`(工厂生成的镜像默认 9090): 对外的端口不再有 `/metrics`(404)。
  - 没有设置 `METRICS_PORT`、`AUTH_MODE=none`: 要运营级别(以前谁都能看)。没有注册认证器 / 只用网关的请求头时没有人是运营,
    所以谁都看不了(启动日志有 WARN)。
  - `AUTH_MODE=token`: 不变(要服务的令牌)。
- 没有别的变化: 认证器不给原因码时,401 / 403 / 503 的回答和以前逐字节一样。

**升级步骤**

1. 有请求体会超过 1 MiB 的接口(上传、批量导入、手写的流式处理器)→ 对它放宽:
   `MAX_REQUEST_BYTES_BY_PATH=/包.服务/方法=8388608`,或者 main 里 `server.WithMaxRequestBytes("/包.服务/方法", 8<<20)`。
   全部维持原来的行为(不推荐): `MAX_REQUEST_BYTES=0`。
2. Prometheus 从对外的端口抓 `/metrics` 的 → 改成从 `METRICS_PORT` 抓(推荐);或者抓取时带运营的凭证;
   或者 `METRICS_ON_API_PORT=open` 维持原来的行为(只在这个端口不对外、或者前面另有一层挡着时)。
3. (可选)认证器里把 `actor.ErrUnauthenticated` 换成 `actor.Reject(原因码)`,客户端按原因码决定删不删本机的凭证。
4. (建议)给 `rpc_rejected_total` 加告警,例: `sum by (reason) (rate(rpc_rejected_total[5m]))` 突增。
