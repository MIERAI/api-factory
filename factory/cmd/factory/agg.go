package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// cmdAgg: 聚合(R7)的工具。
//
//	factory [--project DIR] agg replay [--db URL] [--from N] [--any-rules] [--json] <聚合> <键>
//
// replay(docs/design/r7-aggregates.md §6.4): 编译项目的服务器(规则就是项目现在的代码),用它的子命令 agg-replay
// 从操作记录(factory_agg_ops)的快照开始重放一份聚合: 逐条比较状态摘要、响应摘要、事件,报告第一处不一致;
// 最后和表里的状态比较。只读(只读事务)。
//
// 用途:
//   - 查问题: 「这份聚合是怎么变成现在这样的」—— 每一步都有输入、参考的值、种子、现在,重放到哪一步不一样就是哪一步
//   - 换规则之前的回归: 新的规则在旧的记录上重放(--any-rules: 记录里的规则版本和现在的不同也继续),
//     第一处不一致 = 新规则改变了结果的第一个请求
//   - 确定性的线上抽查: 同一个规则版本的记录重放必须一致;不一致 = 规则不确定(map 的遍历顺序、遗漏的随机来源)
//     或者有人不经过执行器改了表
//
// 退出码: 0 = 一致;1 = 不一致;2 = 用法 / 连接 / 记录的错误。
func cmdAgg(args []string) error {
	if len(args) == 0 || args[0] != "replay" {
		return errors.New("usage: factory agg replay [--db URL] [--from N] [--any-rules] [--json] <aggregate> <key>")
	}
	fs := flag.NewFlagSet("agg replay", flag.ExitOnError)
	db := fs.String("db", os.Getenv("DATABASE_URL"), "数据库(默认 DATABASE_URL)")
	from := fs.Int64("from", 0, "从这个版本或者更早的最近一份快照开始(0 = 最近的快照;1 = 从头)")
	anyRules := fs.Bool("any-rules", false, "规则的版本和记录的不同也继续(换规则之前的回归)")
	asJSON := fs.Bool("json", false, "输出 JSON")
	_ = fs.Parse(args[1:])
	if fs.NArg() != 2 {
		return errors.New("usage: factory agg replay [--db URL] [--from N] [--any-rules] [--json] <aggregate> <key>")
	}
	if *db == "" {
		return errors.New("agg replay: --db or DATABASE_URL is required")
	}
	if err := os.MkdirAll(".factory", 0o755); err != nil {
		return err
	}
	bin, err := filepath.Abs(filepath.Join(".factory", "agg-replay-server"))
	if err != nil {
		return err
	}
	build := exec.Command("go", "build", "-o", bin, "./cmd/server")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("agg replay: go build ./cmd/server: %w", err)
	}
	cargs := []string{"agg-replay", "--from", strconv.FormatInt(*from, 10)}
	if *anyRules {
		cargs = append(cargs, "--any-rules")
	}
	if *asJSON {
		cargs = append(cargs, "--json")
	}
	cmd := exec.Command(bin, append(cargs, fs.Arg(0), fs.Arg(1))...)
	cmd.Env = append(os.Environ(), "DATABASE_URL="+*db)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		os.Exit(ee.ExitCode()) // 1 = 不一致(输出已经写了);2 = 错误
	}
	return err
}
