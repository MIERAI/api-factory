package server

import (
	"fmt"
	"strings"

	"github.com/MIERAI/api-factory/runtime/actor"
	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/clock"
	"github.com/MIERAI/api-factory/runtime/outbox"
	"github.com/MIERAI/api-factory/runtime/txn"
)

// 生产保护: FACTORY_ENV=production 时,任何测试开关打开着 = 不启动(测试用的请求头在生产会让调用方
// 自选身份、固定时间、让写入失败、决定随机码)。
// EnvironmentEnv: 这个进程跑在哪个环境(production / staging / development / test;空 = 不说)。
const EnvironmentEnv = "FACTORY_ENV"

// Production: EnvironmentEnv 的生产值。
const Production = "production"

// environments: EnvironmentEnv 认的值(写错 = 不启动: 拼错的 "prod" 不能悄悄地跳过保护)。
var environments = []string{Production, "staging", "development", "test"}

// testSwitches: 生产不能打开的测试开关(EnvTest 里改变行为的那些;INSTANCE_ID 只是回显,不算)。
var testSwitches = []string{actor.TestEnv, clock.TestClockEnv, txn.TestFaultsEnv, aggexec.TestSeedEnv, outbox.RelayCrashEnv}

// switchOn: 开关的值算不算打开(空 / "0" / "false" / "off" = 关;别的都算开: "true"、"yes" 也拦住)。
func switchOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "off":
		return false
	}
	return true
}

// checkProduction: FACTORY_ENV 的值不认识 → 错误;是 production 且有测试开关打开着 → 错误(列出全部开关的名字,不带值)。
func checkProduction(getenv func(string) string) error {
	env := strings.TrimSpace(getenv(EnvironmentEnv))
	if env == "" {
		return nil
	}
	known := false
	for _, e := range environments {
		known = known || env == e
	}
	if !known {
		return fmt.Errorf("%s: unknown environment (want one of %s)", EnvironmentEnv, strings.Join(environments, " / "))
	}
	if env != Production {
		return nil
	}
	var on []string
	for _, name := range testSwitches {
		if switchOn(getenv(name)) {
			on = append(on, name)
		}
	}
	if len(on) > 0 {
		return fmt.Errorf("%s=%s: test switches must be off, but these are on: %s", EnvironmentEnv, Production, strings.Join(on, ", "))
	}
	return nil
}
