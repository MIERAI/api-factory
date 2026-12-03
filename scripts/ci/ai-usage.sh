#!/usr/bin/env bash
# claude -p --output-format json 的结果 → 一行: 实际用的模型、token、费用、时间(CI 的摘要 / PR 评论用)
#   scripts/ci/ai-usage.sh <ai.json>     读不了 → "(用量不明)"
source "$(dirname "$0")/i18n.sh"
fields=$(python3 -I - "$1" <<'PY' 2>/dev/null
import json, sys
d = json.load(open(sys.argv[1]))
mu = d.get("modelUsage") or {}
models = ", ".join(sorted(mu)) or "?"
tin = sum(v.get("inputTokens", 0) + v.get("cacheReadInputTokens", 0) + v.get("cacheCreationInputTokens", 0) for v in mu.values())
tout = sum(v.get("outputTokens", 0) for v in mu.values())
cost = d.get("total_cost_usd")
dur = (d.get("duration_ms") or 0) / 1000
print("\t".join([models, f"{tin:,}", f"{tout:,}", "" if cost is None else f"{cost:.3f}", f"{dur:.0f}", str(d.get("num_turns", "?"))]))
PY
) || { echo "$(t "(用量不明)")"; exit 0; }
IFS=$'\t' read -r models tin tout cost dur turns <<< "$fields"
if [[ -n $cost ]]; then cost=$(printf "$(t '$%s(按 API 价格换算;订阅时是额度)')" "$cost"); else cost=$(t 费用不明); fi
printf "$(t '模型 %s · 输入 %s / 输出 %s tokens · %s · %ss · %s 轮')\n" "$models" "$tin" "$tout" "$cost" "$dur" "$turns"
