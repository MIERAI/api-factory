package server

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/MIERAI/api-factory/runtime/aggexec"
)

// aggReplay: 子命令 agg-replay(`/server agg-replay [--from N] [--any-rules] [--json] <聚合> <键>`)。
// 连 DATABASE_URL(只读事务),用这个程序里的规则重放一份聚合的操作记录(aggexec.Replay)。
// 退出码: 0 = 一致;1 = 不一致(第一处写在输出里);2 = 用法 / 连接 / 记录的错误。factory agg replay 编译项目的服务器后调用它。
func aggReplay(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agg-replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.Int64("from", 0, "从这个版本或者更早的最近一份快照开始(0 = 最近的快照;1 = 从头)")
	anyRules := fs.Bool("any-rules", false, "规则的版本和记录的不同也继续(换规则之前的回归)")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "usage: agg-replay [--from N] [--any-rules] [--json] <aggregate> <key>")
		return 2
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		fmt.Fprintln(stderr, "agg-replay: DATABASE_URL is required")
		return 2
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		fmt.Fprintln(stderr, "agg-replay:", err)
		return 2
	}
	defer conn.Close(ctx)
	rep, err := aggexec.Replay(ctx, conn, fs.Arg(0), fs.Arg(1), aggexec.ReplayOptions{From: *from, AnyRules: *anyRules})
	if err != nil {
		fmt.Fprintln(stderr, "agg-replay:", err)
		return 2
	}
	if *asJSON {
		_ = json.NewEncoder(stdout).Encode(rep)
	} else {
		writeReplay(stdout, rep)
	}
	if !rep.OK() {
		return 1
	}
	return 0
}

func writeReplay(w io.Writer, r *aggexec.ReplayReport) {
	fmt.Fprintf(w, "%s %s: start version %d, records up to %d, replayed %d\n", r.Aggregate, r.Key, r.Start, r.Last, r.Replayed)
	if r.Stopped != 0 {
		fmt.Fprintf(w, "  stopped at version %d: %s\n", r.Stopped, r.StopReason)
	}
	if m := r.Mismatch; m != nil {
		fmt.Fprintf(w, "✗ first mismatch at version %d (%s, request %s): %s\n  recorded %s\n  replayed %s\n", m.Version, m.API, m.RequestID, m.What, m.Want, m.Got)
	}
	if r.Table != "" {
		fmt.Fprintf(w, "✗ table (version %d): %s\n", r.TableVersion, r.Table)
	}
	if r.OK() {
		fmt.Fprintln(w, "✓ consistent")
	}
}
