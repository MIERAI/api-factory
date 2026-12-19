package aggexec

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
)

func errorInfo(reason, domain string) (*connect.ErrorDetail, error) {
	return connect.NewErrorDetail(&errdetails.ErrorInfo{Reason: reason, Domain: domain})
}

// ---------------------------------------------------------------------------
// 规则的版本(操作记录;§6.4)
// ---------------------------------------------------------------------------

var (
	rvMu    sync.Mutex
	rvCache = map[string]string{}
)

// RulesVersion: 规则包所在模块的版本。项目外的包 = go.mod 里的模块版本(例: v1.4.2);项目里的包 = 主模块的版本
// (go build 记下的 vcs.revision,没有时 "(devel)")。重放只在同一个版本的段落里做(§6.4)。
func RulesVersion(pkg string) string {
	rvMu.Lock()
	defer rvMu.Unlock()
	if v, ok := rvCache[pkg]; ok {
		return v
	}
	v := rulesVersion(pkg)
	rvCache[pkg] = v
	return v
}

func rulesVersion(pkg string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	best, ver := "", ""
	for _, m := range bi.Deps {
		if (pkg == m.Path || strings.HasPrefix(pkg, m.Path+"/")) && len(m.Path) > len(best) {
			best, ver = m.Path, m.Version
			if m.Replace != nil {
				ver = m.Replace.Version
				if ver == "" {
					ver = "replace:" + m.Replace.Path
				}
			}
		}
	}
	if best != "" {
		return ver
	}
	v := bi.Main.Version
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			v += "+" + s.Value
		}
	}
	return v
}

// ---------------------------------------------------------------------------
// 指标(§8): 每个 API 的结果和耗时、纯函数的耗时、状态的大小、REQUEST_ID_REUSED / STATE_TOO_LARGE / INTERNAL 的次数
// ---------------------------------------------------------------------------

var (
	mMu      sync.Mutex
	mResults = map[[2]string]uint64{} // {api, result}
	mFn      = map[string]*hist{}     // api: 纯函数的耗时(秒)
	mSize    = map[string]*hist{}     // aggregate: 新状态的大小(字节)
	mPanics  uint64
)

var (
	durBuckets  = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1}
	sizeBuckets = []float64{256, 1024, 4096, 16384, 65536, 262144, 1048576}
)

type hist struct {
	bounds []float64
	counts []uint64
	sum    float64
	n      uint64
}

func (h *hist) add(v float64) {
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += v
	h.n++
}

func histOf(m map[string]*hist, k string, bounds []float64) *hist {
	h := m[k]
	if h == nil {
		h = &hist{bounds: bounds, counts: make([]uint64, len(bounds))}
		m[k] = h
	}
	return h
}

// resultOf: 指标的结果标签: ok / replayed / 原因码(FAILED_PRECONDITION)/ 错误码的小写。
func resultOf(out *Outcome, err error) string {
	if err == nil {
		if out != nil && out.Replayed {
			return "replayed"
		}
		return "ok"
	}
	if e, ok := err.(*Error); ok {
		switch {
		case e.Reason == ReasonRequestIDReused || e.Reason == ReasonStateTooLarge:
			return e.Reason
		case e.Reason != "":
			return "rejected"
		}
		return e.Code.String()
	}
	return "error"
}

func observeCommand(api string, out *Outcome, err error, _ time.Duration) {
	mMu.Lock()
	defer mMu.Unlock()
	mResults[[2]string{api, resultOf(out, err)}]++
}

func observeFn(api string, d time.Duration) {
	mMu.Lock()
	defer mMu.Unlock()
	histOf(mFn, api, durBuckets).add(d.Seconds())
}

func observeSize(agg string, n int) {
	mMu.Lock()
	defer mMu.Unlock()
	histOf(mSize, agg, sizeBuckets).add(float64(n))
}

func countPanic() {
	mMu.Lock()
	defer mMu.Unlock()
	mPanics++
}

// WriteMetrics: Prometheus 的文本格式(server 的 /metrics)。
//
//	factory_agg_requests_total{api,result}   result = ok / replayed / rejected / REQUEST_ID_REUSED / STATE_TOO_LARGE / internal / not_found …
//	factory_agg_rule_seconds{api}             纯函数的耗时(锁住的时间的大部分;超过预算 → §11.5 的「锁外先算」)
//	factory_agg_state_bytes{aggregate}        新状态的大小(超过上限的一半时提醒拆聚合)
//	factory_agg_rule_panics_total             规则 panic(告警)
func WriteMetrics(w io.Writer) {
	mMu.Lock()
	defer mMu.Unlock()
	if len(mResults) == 0 && len(mFn) == 0 && len(mSize) == 0 && mPanics == 0 {
		return
	}
	fmt.Fprintln(w, "# HELP factory_agg_requests_total Aggregate commands and views by API and result.")
	fmt.Fprintln(w, "# TYPE factory_agg_requests_total counter")
	keys := make([][2]string, 0, len(mResults))
	for k := range mResults {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"\x00"+keys[i][1] < keys[j][0]+"\x00"+keys[j][1] })
	for _, k := range keys {
		fmt.Fprintf(w, "factory_agg_requests_total{api=%q,result=%q} %d\n", k[0], k[1], mResults[k])
	}
	writeHist(w, "factory_agg_rule_seconds", "Time spent in the aggregate rule (under the row lock).", "api", mFn)
	writeHist(w, "factory_agg_state_bytes", "Size of the new aggregate state (JSON bytes).", "aggregate", mSize)
	fmt.Fprintln(w, "# HELP factory_agg_rule_panics_total Aggregate rules, views and migrations that panicked (alert).")
	fmt.Fprintln(w, "# TYPE factory_agg_rule_panics_total counter")
	fmt.Fprintf(w, "factory_agg_rule_panics_total %d\n", mPanics)
}

func writeHist(w io.Writer, name, help, label string, m map[string]*hist) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		h := m[k]
		var cum uint64
		for i, b := range h.bounds {
			cum += h.counts[i]
			fmt.Fprintf(w, "%s_bucket{%s=%q,le=%q} %d\n", name, label, k, fmt.Sprint(b), cum)
		}
		fmt.Fprintf(w, "%s_bucket{%s=%q,le=\"+Inf\"} %d\n", name, label, k, h.n)
		fmt.Fprintf(w, "%s_sum{%s=%q} %g\n%s_count{%s=%q} %d\n", name, label, k, h.sum, name, label, k, h.n)
	}
}

// ---------------------------------------------------------------------------
// 清理(§3.3 / §6.4 的保留期,⚖️ A4: 请求编号 7 天,操作记录 90 天)
// ---------------------------------------------------------------------------

const (
	RequestRetention = 7 * 24 * time.Hour
	OpRetention      = 90 * 24 * time.Hour
	cleanupBatch     = 1000
	cleanupEvery     = 10 * time.Minute
)

// DB: 清理用的连接(*pgxpool.Pool)。
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Cleanup: 删掉过了保留期的请求编号和操作记录,每批 ≤ 1000 行(不长时间持有锁)。返回删掉的行数。
// 多个副本同时跑也没关系(删的是同一批过期的行,后来的删 0 行)。
func Cleanup(ctx context.Context, db DB, now time.Time) (int64, error) {
	var total int64
	for _, t := range []struct {
		table string
		keep  time.Duration
	}{{"factory_agg_requests", RequestRetention}, {"factory_agg_ops", OpRetention}} {
		for {
			tag, err := db.Exec(ctx, "DELETE FROM "+t.table+" WHERE ctid = ANY(ARRAY(SELECT ctid FROM "+t.table+" WHERE created_at < $1 LIMIT $2))",
				now.Add(-t.keep), cleanupBatch)
			if err != nil {
				return total, err
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < cleanupBatch {
				break
			}
		}
	}
	return total, nil
}

// RunCleanup: 后台任务(server.Deps.Workers): 每 10 分钟清理一次。
func RunCleanup(ctx context.Context, db DB) error {
	t := time.NewTicker(cleanupEvery)
	defer t.Stop()
	for {
		if n, err := Cleanup(ctx, db, time.Now()); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("aggregate cleanup", "err", err)
		} else if n > 0 {
			slog.Info("aggregate cleanup", "deleted", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
