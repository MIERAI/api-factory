#!/usr/bin/env bash
# 聚合的例子(纯函数)的结果摘要: 本仓库 + examples/ 里有聚合的项目,每个例子一行(测试名 + sha256),排序后写到 $1。
# 持续集成在 amd64 / arm64 上各跑一遍,两份必须相同(r7-aggregates.md §7.4 跨平台;verify.yml 的 agg-arch)。
# 不需要数据库: 只跑生成的例子测试(Test*Examples,testkit.RunAggExample)。
#   scripts/ci/agg-digest.sh <输出文件>
set -euo pipefail
out=${1:?usage: agg-digest.sh <out>}
root=$(git rev-parse --show-toplevel)
cd "$root"
case $out in /*) ;; *) out=$root/$out ;; esac
mkdir -p "$(dirname "$out")"
raw=$(mktemp); trap 'rm -f "$raw"' EXIT
: > "$out"
for dir in . examples/*/*; do
  [[ -f $dir/go.mod ]] || continue
  grep -rlq 'testkit.RunAggExample' --include='*_gen_test.go' "$dir/internal/handler" 2>/dev/null || continue
  : > "$raw"
  echo "━━ $dir"
  (cd "$dir" && FACTORY_AGG_DIGEST=$raw go test -count=1 -run 'Examples$' ./internal/handler/...) | grep -v 'no test files' || { echo "✗ $dir: 例子的测试失败"; exit 1; }
  n=$(wc -l < "$raw" | tr -d ' ')
  (( n > 0 )) || { echo "✗ $dir: 有聚合的例子测试,却一行摘要都没有(FACTORY_AGG_DIGEST 没生效?)"; exit 1; }
  sed "s|^|${dir#./}:|" "$raw" >> "$out"
  echo "   $n 个例子"
done
LC_ALL=C sort -o "$out" "$out"
total=$(wc -l < "$out" | tr -d ' ')
(( total > 0 )) || { echo "✗ 没找到聚合的例子"; exit 1; }
echo "✓ $total 个例子的摘要 → $out ($(go env GOOS)/$(go env GOARCH))"
