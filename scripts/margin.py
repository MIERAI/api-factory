"""margin.sh 的解析: mutate.sh 的输出 → 每个变异被几个差分用例抓到。"""
import re
import sys

from i18n import T

seed, mn, expected = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
rows, skipped = [], []
for line in sys.stdin:
    if line.startswith("  ? "):  # 没执行的变异(替换式没命中 / 编译失败 / 执行器出错)
        skipped.append(line.strip())
    m = re.search(r"(抓到|漏掉) (.+?)\s+差分\s+(\d+)", line)
    if m:
        rows.append((int(m.group(3)), m.group(1), m.group(2).strip()))
counted = [r for r in rows if "[单元测试负责]" not in r[2]]
weak = [r for r in counted if r[0] < mn or r[1] == "漏掉"]
lo = min(counted, default=(0, "", "-"))
label = seed or T("(默认)")
msg = f"seed={label}: " + T("变异 {} 个,差分最少 {}({})").format(len(rows), lo[0], lo[2])
if weak:
    msg += "  ✗ " + T("不足 {}: {}").format(mn, [(r[0], r[2]) for r in weak])
if len(rows) != expected:
    msg += "  ✗ " + T("执行了 {} 个,定义了 {} 个: {}").format(len(rows), expected, skipped)
print(msg)
sys.exit(1 if weak or not rows or len(rows) != expected else 0)
