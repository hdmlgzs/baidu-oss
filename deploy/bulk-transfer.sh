#!/bin/bash
# bulk-transfer.sh —— 按优先级逐目录搬运百度网盘到指定 OSS bucket。
#
# 设计要点：
#   1. 以"字节预算"为准（0 表示不限）—— 单个目录体积不可预知
#   2. 每轮从账本重新计算已传字节，所以随时中断、重跑都会接着来
#   3. 账本按 bucket 隔离，换桶不会误判"已传过"
#   4. 单个目录失败不中断整体，失败原因留在日志里
#
# 用法:
#   ./bulk-transfer.sh --bucket your-bucket-name [--budget 1TB] [--dry-run]
#
set -uo pipefail

CONFIG="${BAIDU_OSS_CONFIG:-/etc/baidu-oss/config.yaml}"
LEDGER="/var/lib/baidu-oss/state/ledger.jsonl"
BUCKET="${BUCKET:-your-bucket-name}"
DEST_PREFIX="${DEST_PREFIX:-baidu}"
LOG="${LOG:-/var/log/baidu-oss-bulk.log}"
BUDGET="0"
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bucket)      BUCKET="$2"; shift 2 ;;
    --budget)      BUDGET="$2"; shift 2 ;;
    --dest-prefix) DEST_PREFIX="$2"; shift 2 ;;
    --log)         LOG="$2"; shift 2 ;;
    --dry-run)     DRY_RUN=1; shift ;;
    -h|--help)     sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 1 ;;
  esac
done

log() { printf '%s %s\n' "$(date '+%F %T')" "$*" | tee -a "$LOG"; }

to_bytes() {
  python3 - "$1" <<'PY'
import sys, re
s = sys.argv[1].strip().upper().replace("IB","").replace("B","")
m = re.fullmatch(r"([0-9.]+)\s*([KMGT]?)", s)
if not m: print(0); raise SystemExit
n = float(m.group(1)); u = m.group(2)
print(int(n*{"":1,"K":1024,"M":1024**2,"G":1024**3,"T":1024**4}[u]))
PY
}

# 只统计**本 bucket** 下已完成字节（账本按 bucket 隔离）
ledger_bytes() {
  python3 - "$LEDGER" "$BUCKET" "$DEST_PREFIX/" <<'PY'
import json, os, sys
path, bucket, prefix = sys.argv[1], sys.argv[2], sys.argv[3]
last = {}
if os.path.exists(path):
    for line in open(path, encoding="utf-8"):
        try: d = json.loads(line)
        except Exception: continue
        if d.get("bucket") == bucket and d.get("object_key","").startswith(prefix):
            last[d["object_key"]] = d.get("size", 0)
print(sum(last.values()))
PY
}

BUDGET_BYTES=$(to_bytes "$BUDGET")
[[ -z "$BUDGET_BYTES" ]] && BUDGET_BYTES=0

# 排除规则：视频类文件一律跳过
EXCLUDES=("*.mp4" "*.flv" "*.ts" "*.avi" "*.mkv" "*.mov" "*.wmv" "*.rmvb"
          "*.m4v" "*.mpg" "*.mpeg" "*.f4v" "*.rm" "*.3gp" "*.webm")

# ⚠️ 改成你自己网盘里的顶层目录名（用 `baidu-oss ls /` 查看）。
# 建议顺序：小而重要的目录在前，巨型扁平目录垫底 —— 预算用尽时
# 先保住高价值内容；中断重跑时账本会自动跳过已完成目录。
DIRS=(
  "文档资料"
  "项目归档"
  "照片"
  "apps"
  "来自：手机备份"
)

log "════ 批量搬运开始 ════"
log "目标 bucket: $BUCKET  前缀: $DEST_PREFIX/  预算: ${BUDGET:-不限} ($BUDGET_BYTES 字节)"
log "配置: $CONFIG  dry-run: $DRY_RUN"
log "排除视频: ${EXCLUDES[*]}"

start_bytes=$(ledger_bytes)
log "该 bucket 账本已有 $(python3 -c "print(f'{$start_bytes/1024**3:.2f} GB')")"

for dir in "${DIRS[@]}"; do
  done_bytes=$(ledger_bytes)
  if [[ "$BUDGET_BYTES" -gt 0 ]]; then
    remaining=$((BUDGET_BYTES - done_bytes))
    if [[ "$remaining" -le 0 ]]; then
      log "✓ 已达到预算上限（$done_bytes 字节），停止"; break
    fi
  else
    remaining=0
  fi

  log "── 开始: /$dir"
  # 显式传 --bucket：工具要求目标桶与配置一致，这样即使配置被改也不会写错桶
  args=(cp -r "/$dir" "oss://$BUCKET/$DEST_PREFIX/$dir/" --bucket "$BUCKET" --config "$CONFIG" --no-progress)
  # 排除视频：单个体积大（4 小时课程可达数 GB）、传输慢，且与图纸/文本资料用途不同
  for pat in "${EXCLUDES[@]}"; do args+=(--exclude "$pat"); done
  [[ "$BUDGET_BYTES" -gt 0 ]] && args+=(--budget "$remaining")
  [[ "$DRY_RUN" == 1 ]] && args+=(--dry-run)

  if baidu-oss "${args[@]}" >>"$LOG" 2>&1; then
    log "   完成: /$dir"
  else
    rc=$?
    log "   ⚠ 失败(退出码 $rc): /$dir —— 继续下一个"
  fi
done

final=$(ledger_bytes)
log "════ 结束 ════"
log "本 bucket 累计 $(python3 -c "print(f'{$final/1024**4:.3f} TB / {$final/1024**3:.1f} GB')")"
log "如需继续，重跑本脚本即可（账本会接着搬）"
