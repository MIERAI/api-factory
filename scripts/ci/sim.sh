#!/usr/bin/env bash
# 本地模拟整条流水线(GitHub 用本地的 bare 仓库代替;各阶段跑的是 CI 里同样的脚本):
#   式样书的 PR → 合并 → 生成物的 PR(机器人)→ 验证 → 合并 → 部署(本地的 Cloud Run 模拟)→ 部署后的验收
#   usage: scripts/ci/sim.sh [design 文件](默认 scripts/ci/sim/GetDailySales.yaml → design/sales/)
#   REVIEW=skip(默认): 不调用 AI 审查;REVIEW=on: 调用(要 claude)
set -euo pipefail
ROOT=$(git rev-parse --show-toplevel)
source "$ROOT/scripts/ci/i18n.sh"
NEW=${1:-$ROOT/scripts/ci/sim/GetDailySales.yaml}
DEST=${DEST:-design/sales/$(basename "$NEW")}
SIM=${SIM_DIR:-$ROOT/.factory/sim}
export REVIEW=${REVIEW:-skip}
rm -rf "$SIM"; mkdir -p "$SIM"
export CI_SUMMARY=$SIM/summary.md
: > "$CI_SUMMARY"
git clone -q --bare "$ROOT" "$SIM/origin.git"                 # "GitHub"
git clone -q "$SIM/origin.git" "$SIM/work"
cd "$SIM/work"
git config user.name sim; git config user.email sim@localhost
T0=$(date +%s)
lap() { local total; total=$(printf "$(t "累计 %ds")" $(( $(date +%s) - T0 ))); echo; echo "■ $1 ($total)"; echo "| **$1** | $total |" >> "$CI_SUMMARY"; }

# 1. 式样书的 PR
git checkout -q -b spec/$(basename "$NEW" .yaml)
cp "$NEW" "$DEST"; git add "$DEST"; git commit -q -m "式样书: $(basename "$NEW" .yaml)"
BASE=main scripts/ci/spec-review.sh
lap "$(t "式样书的 PR: 检查通过")"

# 2. 合并(人 review 式样书之后)
before=$(git rev-parse main)
git checkout -q main; git merge -q --no-ff -m "Merge spec/$(basename "$NEW" .yaml)" spec/$(basename "$NEW" .yaml); git push -q origin main
M0=$(date +%s)

# 3. 生成物的 PR(机器人)
BASE=$before scripts/ci/generate.sh
branch=$(cat .factory/gen-branch)
git push -q origin "$branch"
cp .factory/pr-body.md "$SIM/pr-body.md"
lap "$(printf "$(t "生成物的 PR: %s")" "$branch")"

# 4. 验证(CI)
scripts/ci/verify.sh
lap "$(t "生成物的 PR: 验证通过")"

# 5. 合并(管理者 review 之后)
git checkout -q main; git merge -q --no-ff -m "Merge $branch" "$branch"; git push -q origin main

# 6. 部署
TARGET=local scripts/ci/deploy.sh
lap "$(t 部署完成)"
echo
printf "✓ $(t "式样书合并 → 新版本在服务: %ds(不含人 review 的时间)")\n" $(( $(date +%s) - M0 ))
printf "  $(t "PR 说明: %s   各阶段: %s")\n" "$SIM/pr-body.md" "$CI_SUMMARY"
printf "  $(t "服务中: %s")\n" "$(cat .factory/sim-current)"
