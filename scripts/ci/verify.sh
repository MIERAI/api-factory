#!/usr/bin/env bash
# 阶段 3: 生成物的 PR。生成物是不是最新的 → 编译 / 单元测试 → 验收(3 个种子)→ 变异余量。全部通过才能合并。
# (CI 上变异余量分成 scripts/ci/margin.sh 的几个并行 job: 一个 job 50 分钟的上限)
source "$(dirname "$0")/lib.sh"
md "## $(t 验证)" "" "| $(t 步骤) | $(t 时间) |" "|---|---|"
stage "$(t "① 式样书闸门")" make --no-print-directory check
uptodate() {
  make --no-print-directory prepare >/dev/null
  if ! git diff --quiet || [[ -n $(git ls-files --others --exclude-standard) ]]; then
    echo "✗ $(t "生成物不是最新的(式样书和生成的代码不一致): 重新运行 make design prepare 再提交")"
    git status --short | head -20
    return 1
  fi
}
stage "$(t "② 生成物是最新的")" uptodate
stage "$(t "②' 迁移(编号递增 / Up+Down / 只追加 / 和 db/schema 无漂移)")" scripts/ci/migrations-check.sh
# 元件认证 + 认证的变异: CI 上是另外的 job(verify.yml 的 core,自己的 Postgres 服务);本地模拟不设 SKIP_CORE 时在这里跑
if [[ -z ${SKIP_CORE:-} ]]; then
  stage "$(t "②'' 元件认证 + 认证的变异(make core)")" make --no-print-directory core
fi
# 验收: CI 上是另外的并行 job(scripts/ci/accept.sh,每个种子一个);本地模拟(sim.sh)不设 SKIP_ACCEPT 时在这里跑 3 个种子
if [[ -n ${SKIP_ACCEPT:-} ]]; then
  stage "$(t "③ 编译 + 单元测试(验收按种子分成并行 job)")" make --no-print-directory build test
else
  stage "$(t "③ 编译 + 单元测试 + 验收(3 个种子)")" bash -c "make --no-print-directory accept SEEDS=',s1,s2' 2>&1 | grep -v '^ok\|no test files' | tee .factory/accept.txt; exit \${PIPESTATUS[0]}"
fi
# 变异余量: CI 上是另外的并行 job(scripts/ci/margin.sh,按变异分片);本地模拟(sim.sh)不设 SKIP_MARGIN 时在这里跑全部
if [[ -z ${SKIP_MARGIN:-} ]]; then
  stage "$(t "④ 变异余量(margin)")" bash -c "make --no-print-directory margin 2>&1 | tee .factory/margin.txt; exit \${PIPESTATUS[0]}"
fi
stage "$(t "⑤ 其他项目(examples/: 设计 → 生成物最新 → 编译 → 验收)")" bash -c "scripts/projects.sh 2>&1 | tee .factory/projects.txt; exit \${PIPESTATUS[0]}"
md "" '```' "$(grep -E '✓|✗|seed=' .factory/accept.txt .factory/margin.txt .factory/projects.txt 2>/dev/null | sed 's/^.factory\///' | tail -12)" '```'
