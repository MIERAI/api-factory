#!/usr/bin/env bash
# 流水线的兜底(ci-health.yml): 连续失败 / 一直排队 / 太久没有成功 → 开(或更新)一个标签 ci-health 的问题单;恢复后自动关闭。
#   DRY_RUN=1: 只打印发现的问题,不动问题单(本地: GH_REPO=owner/repo DRY_RUN=1 .github/scripts/ci-health.sh)
set -euo pipefail
QUEUE_HOURS=2
problems=()

# check <工作流文件> <算"坏"的结论(jq 数组)> <连续几次> <多少天没有成功就报(0 = 不看)> [gh run list 的参数…]
check() {
  local wf=$1 bad=$2 n=$3 days=$4; shift 4
  local runs found
  runs=$(gh run list --workflow "$wf" --limit 50 --json status,conclusion,createdAt,url "$@")
  found=$(jq -r --argjson bad "$bad" --argjson n "$n" --argjson days "$days" --argjson q "$QUEUE_HOURS" --arg wf "$wf" '
    def age: now - (.createdAt | fromdateiso8601);
    ([.[] | select((.status == "queued" or .status == "pending" or .status == "waiting") and age > $q * 3600)] | first) as $stuck
    | ([.[] | select(.status == "completed" and .conclusion != "skipped")]) as $done
    | ($done[0:$n]) as $last
    | ([$done[] | select(.conclusion == "success")] | first) as $ok
    | (if $stuck then "- `\($wf)`: 排队超过 \($q) 小时: \($stuck.url)" else empty end),
      (if ($last | length) == $n and ($last | all(.conclusion as $c | $bad | index($c)))
       then "- `\($wf)`: 最近 \($n) 次都没有成功(\($last[0].conclusion)): \($last[0].url)" else empty end),
      (if $days > 0 and ($done | length) > 0 and ($ok == null or ($ok | age) > $days * 86400)
       then "- `\($wf)`: 超过 \($days) 天没有成功过: \($done[0].url)" else empty end)
  ' <<<"$runs")
  [[ -z $found ]] || problems+=("$found")
}

all='["failure","cancelled","timed_out","startup_failure"]'
check release.yml        "$all" 3 0  --branch main
check runtime.yml        "$all" 3 0  --branch main
check generate.yml       "$all" 3 0
# spec-pr 的 failure = 审查有要回答的问题(正常),只看没跑成的
check spec-pr.yml        '["cancelled","timed_out","startup_failure"]' 3 0
check margin-monthly.yml "$all" 1 35

body=$( ((${#problems[@]})) && printf '%s\n' "${problems[@]}" || true)
echo "${body:-✓ 流水线正常}"
[[ -z ${DRY_RUN:-} ]] || exit 0

n=$(gh issue list --state open --label ci-health --json number --jq '.[0].number // empty')
if [[ -z $body ]]; then
  [[ -z $n ]] || gh issue close "$n" --comment "流水线恢复正常: $RUN_URL"
elif [[ -z $n ]]; then
  gh label create ci-health --color B60205 --description "流水线连续失败或长时间没有成功" 2>/dev/null || true
  gh issue create --title "流水线没有在正常运行" --label ci-health --assignee "${GH_REPO%%/*}" --body "$body"
else
  # 内容没变就不动(不每天刷一条通知)
  old=$(gh issue view "$n" --json body --jq .body | tr -d '\r')
  if [[ $old != "$body" ]]; then
    gh issue edit "$n" --body "$body"
    gh issue comment "$n" --body "$body"
  fi
fi
