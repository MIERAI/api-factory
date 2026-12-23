// Package server 是运行时模板的启动部分。所有生成出来的服务共用,AI 不可修改。
//
// 提供: 配置读取 / DB 连接池 / 入口(entry.go: 请求体的上限、认证和访问级别、被拒绝的请求的计数和日志)/ 拦截器链([追踪→]日志→错误清洗→超时→请求开始的时刻→校验) / livez・readyz・healthz /
// 优雅停机 / 分布式追踪(OTEL_* 环境变量,见 tracing 包;没设置 = 关闭)
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/anomaly"
	"github.com/MIERAI/api-factory/runtime/apierr"
	"github.com/MIERAI/api-factory/runtime/broker"
	"github.com/MIERAI/api-factory/runtime/clock"
	"github.com/MIERAI/api-factory/runtime/message"
	"github.com/MIERAI/api-factory/runtime/metrics"
	"github.com/MIERAI/api-factory/runtime/paging"
	"github.com/MIERAI/api-factory/runtime/secret"
	"github.com/MIERAI/api-factory/runtime/shard"
	"github.com/MIERAI/api-factory/runtime/tracing"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// Service 是一个已挂载的 Connect 服务。访问级别(默认拒绝: 两个都没有 = 启动失败;测试入口 TestPaths 不用写):
//
//	Access: 接口(/包.服务/方法)→ 级别(生成的服务: 设计稿的 访问)。服务下面不在这里的接口 = 拒绝
//	Level:  整个服务一个级别(手写的服务)
type Service struct {
	Path    string
	Handler http.Handler
	Access  map[string]actor.Level
	Level   actor.Level
}

// Deps 是平台提供给 handler 的依赖。
type Deps struct {
	Shards *shard.Router // 分库的连接路由(没有配置时 = 主库)
	Pool   *pgxpool.Pool
	Pager  *paging.Pager
	// AMQP: 到 RabbitMQ 的连接(AMQP_URL;没有设置时 = nil)。outbox 的中继、消费循环用(R4)
	AMQP *broker.Conn
	// Workers: 和服务器同生命周期的后台任务(outbox 的中继、消费循环、R5 的超时扫描)。Builder 里登记
	Workers *Workers
}

// Builder 由生成的 wiring 代码实现,负责把 handler 挂到服务上。
type Builder func(deps Deps, opts ...connect.HandlerOption) []Service

type config struct {
	port            string
	databaseURL     string
	requestTimeout  time.Duration
	shutdownTimeout time.Duration
}

func loadConfig() (config, error) {
	c := config{
		port:           envOr("PORT", "8080"),
		databaseURL:    os.Getenv("DATABASE_URL"),
		requestTimeout: 3 * time.Second,
		// 停机时等 HTTP 请求 / 后台任务各自的上限: 要 ≥ 消息处理器的事务超时(consume.Consumer.Timeout,默认 10s)
		shutdownTimeout: 15 * time.Second,
	}
	if c.databaseURL == "" {
		return c, errors.New("DATABASE_URL is required")
	}
	if v := os.Getenv("REQUEST_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("REQUEST_TIMEOUT_MS: %w", err)
		}
		c.requestTimeout = time.Duration(ms) * time.Millisecond
	}
	if v := os.Getenv("SHUTDOWN_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("SHUTDOWN_TIMEOUT_MS: %w", err)
		}
		c.shutdownTimeout = time.Duration(ms) * time.Millisecond
	}
	return c, nil
}

// Run 启动服务,直到收到 SIGINT/SIGTERM。
//
// 子命令 probe(`/server probe`): 请求本进程 PORT 上的 /readyz,200 → 退出码 0,其他 → 1。distroless 镜像里没有
// shell / curl,生成的 Dockerfile 用它写 HEALTHCHECK(docker / compose 用;k8s 直接探 /readyz)。
//
// 子命令 agg-replay(`/server agg-replay [--from N] [--any-rules] [--json] <聚合> <键>`): 用这个程序里的规则重放一份聚合的
// 操作记录(DATABASE_URL,只读),报告第一处不一致(aggexec.Replay)。
//
// 选项: WithAuthenticator(每个请求的认证器;docs/design/runtime-auth.md)、WithMaxRequestBytes(按路径放宽请求体的上限)。
func Run(build Builder, opts ...Option) {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		os.Exit(probe(os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "agg-replay" { // 聚合的重放(R7-3 §6.4): factory agg replay 调用
		os.Exit(aggReplay(os.Args[2:], os.Stdout, os.Stderr))
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// 运行时的后台任务(中继、消费循环、选主、超时扫描)没有传 Logger 时用 slog.Default(): 同一个进程的日志都是 JSON
	slog.SetDefault(log)
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if err := run(log, build, o); err != nil {
		log.Error("server exited", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, build Builder, o options) error {
	if err := checkProduction(os.Getenv); err != nil { // 生产标记 + 测试开关 = 不启动(production.go)
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	authn, err := loadAuth()
	if err != nil {
		return err
	}
	if os.Getenv(clock.TestClockEnv) == "1" {
		log.Warn("FACTORY_TEST_CLOCK=1: the request header " + clock.Header + " sets now() (test environments only)")
	}
	if txn.TestFaultsEnabled() {
		log.Warn(txn.TestFaultsEnv + "=1: the request header " + txn.FaultHeader + " makes writes fail (test environments only)")
	}
	if aggexec.TestSeedEnabled() {
		log.Warn(aggexec.TestSeedEnv + "=1: the request header " + aggexec.SeedHeader + " sets the random seed of aggregate commands and of generated codes; signing keys are test keys derived from their names (test environments only)")
	}
	if err := secret.CheckRequired(); err != nil { // 组合命令的 签名摘要 用到的密钥(名字由生成的代码登记;错误只带名字)
		return err
	}
	authenticator, err := pickAuthenticator(o)
	if err != nil {
		return err
	}
	limits, err := loadBodyLimits(os.Getenv, o) // 请求体的上限(limits.go)
	if err != nil {
		return err
	}
	metricsOn, err := loadMetricsMode(os.Getenv) // 指标页在对外的端口上怎么办(entry.go)
	if err != nil {
		return err
	}
	if h := actor.Header(); h != "" && o.authn == nil {
		log.Warn(actor.HeaderEnv + ": the request header " + h + " is the signed-in user; the gateway in front must set or strip it (clients must not reach the service directly)")
	}
	testActor := actor.TestEnabled()
	if testActor {
		log.Warn(actor.TestEnv + "=1: the request headers " + actor.TestHeader + " / " + actor.TestOperatorHeader + " choose the caller (test environments only)")
	}
	if authn.mode == "none" && authenticator == nil {
		log.Warn("AUTH_MODE=none: the server does not authenticate (the platform must, e.g. Cloud Run IAM); only 公开 (public) APIs answer")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 追踪(OTEL_* 环境变量;没有 endpoint = 关闭)。停机时把缓冲里的 span 发完,最多 2s(收集端连不上也不拖住停机)
	shutdownTracing, err := tracing.Setup(ctx, tracing.Config{ServiceName: envOr("SERVICE_NAME", "api-factory-service"), Version: os.Getenv("APP_VERSION"), Log: log})
	if err != nil {
		return err
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()

	poolCfg, err := pgxpool.ParseConfig(cfg.databaseURL)
	if err != nil {
		return fmt.Errorf("db config: %w", err)
	}
	// 匿名预编译语句: Postgres 每次都用实际参数值做执行计划。
	// 生成的查询大量使用 "(@x IS NULL OR col = @x)" 形式的可选条件和 keyset 游标,
	// 命名预编译语句在执行若干次后可能切换成通用计划,游标就不再是索引条件(深页退化成 OFFSET)。
	// 一次往返,PgBouncer 事务模式下也可用。
	poolCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	if tracing.Enabled() {
		poolCfg.ConnConfig.Tracer = tracing.PGX{} // 每条 SQL 一个子 span(只在请求 / 事务 / 消息的 span 下面)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("db pool: %w", err)
	}
	defer pool.Close()
	// 分库: 和主库同样的连接设置
	rules, err := shard.Parse(os.Getenv("FACTORY_SHARDS"))
	if err != nil {
		return err
	}
	shards := shard.New(rules, pool, func(ctx context.Context, url string) (*pgxpool.Pool, error) {
		c, err := pgxpool.ParseConfig(url)
		if err != nil {
			return nil, err
		}
		c.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
		if tracing.Enabled() {
			c.ConnConfig.Tracer = tracing.PGX{}
		}
		return pgxpool.NewWithConfig(ctx, c)
	})
	defer shards.Close()

	interceptors := []connect.Interceptor{
		newLoggingInterceptor(log),
		apierr.NewSanitizeInterceptor(log),
		newTimeoutInterceptor(cfg.requestTimeout),
		clock.NewInterceptor(),        // 查询里的 now(): 请求开始的时刻(FACTORY_TEST_CLOCK=1 时由请求头 X-Factory-Now 固定)
		message.NewTraceInterceptor(), // 请求头 traceparent → 写操作发出的消息(R4;追踪打开时由 span 代替)
		txn.NewInterceptor(),          // 写操作的故障注入: 只在 FACTORY_TEST_FAULTS=1 时认请求头 X-Factory-Fail-After
		aggexec.NewSeedInterceptor(),  // 聚合命令的随机种子: 只在 FACTORY_TEST_SEED=1 时认请求头 X-Factory-Seed
		validate.NewInterceptor(),
	}
	if tracing.Enabled() { // 最外层: 日志(带 trace_id)、超时、校验、处理都在 server span 里
		interceptors = append([]connect.Interceptor{tracing.NewInterceptor()}, interceptors...)
	}
	// 每个接口的消息大小的上限(解压之后的也算)和拦截器一起交给处理器
	opts := connect.WithHandlerOptions(connect.WithInterceptors(interceptors...), limits.handlerOption())

	mux := http.NewServeMux()
	if os.Getenv("PAGE_TOKEN_KEY") == "" {
		log.Warn("PAGE_TOKEN_KEY not set: using a random key (page tokens break across restarts/instances)")
	}
	deps := Deps{Pool: pool, Pager: paging.New([]byte(os.Getenv("PAGE_TOKEN_KEY"))), Shards: shards, Workers: &Workers{}}
	if u := os.Getenv("AMQP_URL"); u != "" {
		deps.AMQP = broker.New(u, envOr("SERVICE_NAME", "api-factory-service"))
		defer deps.AMQP.Close()
	}
	services := build(deps, opts)
	for _, s := range services {
		mux.Handle(s.Path, s.Handler)
		log.Info("service mounted", "path", s.Path)
	}
	writeMetrics := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		anomaly.WriteMetrics(w)
		metrics.Write(w)
		metrics.WriteRejected(w)
		metrics.WriteMessaging(w)
		metrics.WriteMachines(w)
		aggexec.WriteMetrics(w)
	}
	// 入口(路由之前): 请求体的上限 → AUTH_MODE → 认证 + 访问级别;对外的端口上的指标页按 METRICS_ON_API_PORT(entry.go)
	handler, err := newEntry(entryConfig{mux: mux, services: services, auth: authn, authn: authenticator, test: testActor,
		limits: limits, metrics: metricsOn, writeMetrics: writeMetrics, log: log})
	if err != nil {
		return err
	}
	log.Info("request body limit", "default_bytes", limits.def, "by_path", limits.describe())
	logMetricsExposure(log, metricsOn, os.Getenv("METRICS_PORT"), authn.mode, o.authn != nil || testActor)
	// METRICS_PORT: 指标的内部端口(不认证,不对外暴露;Prometheus 从这里抓)
	if p := os.Getenv("METRICS_PORT"); p != "" {
		mm := http.NewServeMux()
		mm.HandleFunc("/metrics", writeMetrics)
		ms := &http.Server{Addr: ":" + p, Handler: mm, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: idleTimeout}
		go func() {
			log.Info("metrics listening", "port", p)
			if err := ms.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server", "err", err)
			}
		}()
		defer ms.Close()
	}
	// 探针(依赖不进 liveness / readiness): 数据库挂了,重启进程或把所有 pod 摘出 Service 都修不好它,只会让用户
	// 拿到连接被拒绝、让 pod 内的 SLI 什么都数不到。进程照常接请求,对数据库失败快速返回 unavailable(计入 SLO)。
	//   /livez  进程能回答 → liveness
	//   /readyz 准备好接流量(停机开始后 503,先被摘出 Service)→ readiness
	//   /healthz 深度检查(数据库能 ping 通): 外部探针 SLO、部署后的 smoke test
	var stopping atomic.Bool
	addProbes(mux, &stopping, deps.Workers.Pending)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		pingCtx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := pool.Ping(pingCtx); err != nil {
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-App-Version", envOr("APP_VERSION", "dev")) // 部署后确认是哪个版本在服务
		// INSTANCE_ID(测试用): 回答健康检查的是不是这个进程(并行测试时端口可能被别的服务器占着)
		_, _ = w.Write([]byte("ok " + os.Getenv("INSTANCE_ID")))
	})

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // gRPC 需要 h2c
	srv := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       idleTimeout,
	}

	errCh := make(chan error, 1+len(deps.Workers.list))
	go func() {
		log.Info("listening", "port", cfg.port)
		errCh <- srv.ListenAndServe()
	}()
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	waitWorkers := deps.Workers.start(workerCtx, log, errCh)

	select {
	case err := <-errCh:
		stopping.Store(true)
		stopWorkers()
		waitWorkers(cfg.shutdownTimeout)
		return err
	case <-ctx.Done():
		stopping.Store(true)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
		defer cancel()
		err := srv.Shutdown(shutdownCtx)
		// 后台任务在 HTTP 之后停: 消费循环做完正在处理的消息(上限 = 消息的事务超时),中继做完这一批
		stopWorkers()
		waitWorkers(cfg.shutdownTimeout)
		return err
	}
}

// idleTimeout: 空闲的保持连接多久之后关掉(以前没有上限: 不发请求的连接一直占着)。
const idleTimeout = 120 * time.Second

// logMetricsExposure: 启动日志里说明指标页挂在哪里、谁能看。canOperator = 有办法认出运营(注册了认证器 / 测试环境)。
func logMetricsExposure(log *slog.Logger, m metricsMode, metricsPort, authMode string, canOperator bool) {
	switch {
	case m == metricsOpen && authMode == "none":
		log.Warn(MetricsOnAPIPortEnv+"=open: /metrics on the API port answers without authentication (keep the port private, or use METRICS_PORT)", "metrics_port", metricsPort)
	case m == metricsAuth && authMode == "none" && !canOperator:
		log.Warn("/metrics on the API port needs an operator and no authenticator is registered: nobody can read it. Set METRICS_PORT (an internal port for Prometheus), or " + MetricsOnAPIPortEnv + "=open for the old behaviour")
	default:
		who := map[metricsMode]string{metricsOff: "not served", metricsOpen: "the service token", metricsAuth: "operators only"}[m]
		if m == metricsAuth && authMode == "token" {
			who = "the service token"
		}
		log.Info("metrics", "api_port", m.String(), "api_port_access", who, "metrics_port", metricsPort)
	}
}

// addProbes: /livez 和 /readyz,都不碰数据库(见 Run 里的说明)。pending = 还没满足的"准备好了"的条件
// (Workers.Ready: 拓扑声明好了、消费循环订阅了;没有 AMQP_URL 时没有条件)。
func addProbes(mux *http.ServeMux, stopping *atomic.Bool, pending func() []string) {
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if stopping.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		if p := pending(); len(p) > 0 {
			http.Error(w, "not ready: "+strings.Join(p, ", "), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
}

// probe: GET http://127.0.0.1:$PORT/readyz(上限 2s)。返回退出码。
func probe(stderr io.Writer) int {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + envOr("PORT", "8080") + "/readyz")
	if err != nil {
		fmt.Fprintln(stderr, "probe:", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "probe: /readyz %d %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		return 1
	}
	return 0
}

func newLoggingInterceptor(log *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			start := time.Now()
			markHandled(ctx) // 入口: 这个请求到了处理器(没到的 = 被拒绝的,在入口计数)
			res, err := next(ctx, req)
			code := "ok"
			if err != nil {
				code = connect.CodeOf(err).String()
			}
			metrics.Observe(req.Spec().Procedure, code, time.Since(start))
			if tracing.Enabled() { // trace_id: Grafana 从日志跳到 Tempo 的 trace
				if id := tracing.TraceID(ctx); id != "" {
					log.InfoContext(ctx, "rpc", "procedure", req.Spec().Procedure, "code", code,
						"duration_ms", time.Since(start).Milliseconds(), "trace_id", id)
					return res, err
				}
			}
			log.InfoContext(ctx, "rpc",
				"procedure", req.Spec().Procedure,
				"code", code,
				"duration_ms", time.Since(start).Milliseconds(),
			)
			return res, err
		}
	}
}

func newTimeoutInterceptor(d time.Duration) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			return next(ctx, req)
		}
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
