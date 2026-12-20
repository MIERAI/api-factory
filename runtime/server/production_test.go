package server

import (
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// 生产标记 + 任何测试开关 = 不启动,错误列出打开着的全部开关(不带值)。
func TestCheckProduction(t *testing.T) {
	t.Parallel()
	all := map[string]string{EnvironmentEnv: "production"}
	for _, n := range testSwitches {
		all[n] = "1"
	}
	err := checkProduction(envOf(all))
	if err == nil {
		t.Fatal("全部开关打开: 应该拒绝")
	}
	for _, n := range testSwitches {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("错误里没有 %s: %v", n, err)
		}
	}
	for _, n := range testSwitches { // 每个开关单独打开也拦住
		if err := checkProduction(envOf(map[string]string{EnvironmentEnv: "production", n: "true"})); err == nil || !strings.Contains(err.Error(), n) {
			t.Errorf("%s=true: %v", n, err)
		}
	}
	ok := []map[string]string{
		{EnvironmentEnv: "production"},
		{EnvironmentEnv: "production", "FACTORY_TEST_ACTOR": "0", "FACTORY_TEST_CLOCK": "false", "FACTORY_TEST_SEED": "off", "INSTANCE_ID": "a"},
		{EnvironmentEnv: "staging", "FACTORY_TEST_ACTOR": "1"},
		{"FACTORY_TEST_ACTOR": "1"}, // 没有生产标记: 和以前一样
	}
	for _, m := range ok {
		if err := checkProduction(envOf(m)); err != nil {
			t.Errorf("%v: %v", m, err)
		}
	}
	for _, bad := range []string{"prod", "Production", "live"} { // 拼错 = 不启动(不能悄悄地跳过保护)
		if err := checkProduction(envOf(map[string]string{EnvironmentEnv: bad})); err == nil {
			t.Errorf("%s: 应该拒绝", bad)
		}
	}
}

// 列的开关覆盖环境变量表里全部改变行为的测试开关(以后加了新开关,忘了加进保护 = 这个测试失败)。
func TestProductionCoversTestSwitches(t *testing.T) {
	t.Parallel()
	for _, e := range Env {
		if e.When != EnvTest || e.Name == "INSTANCE_ID" {
			continue
		}
		found := false
		for _, n := range testSwitches {
			found = found || n == e.Name
		}
		if !found {
			t.Errorf("测试开关 %s 不在生产保护的列表里", e.Name)
		}
	}
}
