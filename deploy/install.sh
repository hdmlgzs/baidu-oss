#!/usr/bin/env bash
#
# 构建并安装 baidu-oss 到 ECS。
#
# 用法：
#   ./deploy/install.sh root@1.2.3.4          # 交叉编译后 scp 到远端并安装
#   ./deploy/install.sh --local               # 在本机安装（适合直接在 ECS 上跑）
#   ./deploy/install.sh --arch arm64 root@ip  # 指定目标架构
#
# 安装内容：
#   /usr/local/bin/baidu-oss                  二进制
#   /etc/baidu-oss/config.yaml                配置（已存在则不覆盖）
#   /etc/systemd/system/baidu-oss-sync.*      systemd 服务与定时器（可选，--systemd）
#
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

BIN_NAME="baidu-oss"
INSTALL_BIN="/usr/local/bin/${BIN_NAME}"
CONFIG_DIR="/etc/${BIN_NAME}"
CONFIG_FILE="${CONFIG_DIR}/config.yaml"

TARGET=""
ARCH="amd64"
WITH_SYSTEMD=0
DRY_RUN=0

usage() {
  # 只提取文件开头的注释块作为帮助文本，不依赖具体行号
  sed -n '2,/^[^#]/{ /^#/p; }' "$0" | sed 's/^#[[:space:]]\{0,1\}//'
  exit "${1:-0}"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --local)      TARGET="local"; shift ;;
    --arch)       ARCH="${2:?--arch 需要一个值}"; shift 2 ;;
    --systemd)    WITH_SYSTEMD=1; shift ;;
    --dry-run)    DRY_RUN=1; shift ;;
    -h|--help)    usage 0 ;;
    -*)           echo "未知选项: $1" >&2; usage 1 ;;
    *)            TARGET="$1"; shift ;;
  esac
done

if [[ -z "$TARGET" ]]; then
  echo "错误：请指定目标，例如 ./deploy/install.sh root@1.2.3.4  或  --local" >&2
  usage 1
fi

log()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[!]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[x]\033[0m %s\n' "$*" >&2; exit 1; }

run() {
  if [[ "$DRY_RUN" == 1 ]]; then
    echo "  (dry-run) $*"
  else
    "$@"
  fi
}

# 在本机安装 systemd 单元。
install_systemd_local() {
  command -v systemctl >/dev/null 2>&1 || { warn "本机没有 systemd，跳过"; return 0; }

  local unit_dir="/etc/systemd/system"
  log "安装 systemd 单元到 ${unit_dir}"
  run install -m 0644 "deploy/${BIN_NAME}-sync.service" "${unit_dir}/${BIN_NAME}-sync.service"
  run install -m 0644 "deploy/${BIN_NAME}-sync.timer"   "${unit_dir}/${BIN_NAME}-sync.timer"
  run mkdir -p /var/lib/${BIN_NAME}
  run systemctl daemon-reload
  run systemctl enable "${BIN_NAME}-sync.timer"

  warn "单元文件里的路径是占位符（CHANGE_ME），必须先编辑："
  warn "  ${unit_dir}/${BIN_NAME}-sync.service"
  warn "改好后再启动：systemctl start ${BIN_NAME}-sync.timer"
}

# ---------------------------------------------------------------------------
# 1. 确定目标架构并交叉编译
# ---------------------------------------------------------------------------
if [[ "$TARGET" == "local" ]]; then
  case "$(uname -s)" in
    Linux)  GOOS=linux ;;
    Darwin) GOOS=darwin ;;
    *)      die "不支持的本机系统: $(uname -s)" ;;
  esac
  GOARCH="$(uname -m)"
  case "$GOARCH" in
    x86_64)  GOARCH=amd64 ;;
    aarch64|arm64) GOARCH=arm64 ;;
  esac
  log "本机安装：${GOOS}/${GOARCH}"
else
  GOOS=linux
  GOARCH="$ARCH"
  log "交叉编译：${GOOS}/${GOARCH} → ${TARGET}"
fi

ARTIFACT="dist/${BIN_NAME}-${GOOS}-${GOARCH}"
mkdir -p dist

log "构建 ${ARTIFACT}"
if [[ "$DRY_RUN" == 1 ]]; then
  echo "  (dry-run) CGO_ENABLED=0 GOOS=${GOOS} GOARCH=${GOARCH} make build"
else
  # 复用 Makefile 里的 hermetic 缓存设置
  CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
    make -s HERMETIC="${HERMETIC:-1}" \
      LDFLAGS="-s -w -X github.com/hdmlgzs/baidu-oss/internal/cli.Version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)" \
      build >/dev/null
  # make build 产出 bin/baidu-oss（本机架构），交叉编译需要直接调 go build
  if [[ "$GOOS" != "$(go env GOOS)" || "$GOARCH" != "$(go env GOARCH)" ]]; then
    CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
      GOPATH="${GOPATH:-$REPO_ROOT/.gopath}" \
      GOMODCACHE="${GOMODCACHE:-$REPO_ROOT/.gopath/pkg/mod}" \
      GOCACHE="${GOCACHE:-$REPO_ROOT/.gopath/cache}" \
      go build -trimpath -ldflags "-s -w" -o "$ARTIFACT" .
  else
    cp bin/${BIN_NAME} "$ARTIFACT"
  fi
fi

[[ "$DRY_RUN" == 1 || -f "$ARTIFACT" ]] || die "构建产物不存在: $ARTIFACT"

# ---------------------------------------------------------------------------
# 2. 安装
# ---------------------------------------------------------------------------
if [[ "$TARGET" == "local" ]]; then
  [[ "$(id -u)" == 0 ]] || warn "非 root 用户，写入 /usr/local/bin 可能失败（可用 sudo 重跑）"

  log "安装二进制到 ${INSTALL_BIN}"
  run install -m 0755 "$ARTIFACT" "$INSTALL_BIN"

  log "准备配置目录 ${CONFIG_DIR}"
  run mkdir -p "$CONFIG_DIR"
  if [[ -f "$CONFIG_FILE" ]]; then
    warn "${CONFIG_FILE} 已存在，保留原文件不覆盖"
  else
    log "写入配置模板 ${CONFIG_FILE}"
    run install -m 0600 config.example.yaml "$CONFIG_FILE"
    warn "请编辑 ${CONFIG_FILE} 填入 AppKey/SecretKey 与 OSS 凭证"
  fi

  if [[ "$WITH_SYSTEMD" == 1 ]]; then
    install_systemd_local
  fi
else
  log "上传二进制到 ${TARGET}"
  run scp -q "$ARTIFACT" "${TARGET}:/tmp/${BIN_NAME}.new"

  REMOTE_SCRIPT="
    set -e
    install -m 0755 /tmp/${BIN_NAME}.new ${INSTALL_BIN}
    rm -f /tmp/${BIN_NAME}.new
    mkdir -p ${CONFIG_DIR}
    if [ ! -f ${CONFIG_FILE} ]; then
      echo 'NEED_CONFIG'
    fi
    ${BIN_NAME} version | head -1
  "
  log "在远端安装"
  if [[ "$DRY_RUN" == 1 ]]; then
    echo "  (dry-run) ssh ${TARGET} '${REMOTE_SCRIPT}'"
    NEED_CONFIG=1
  else
    OUT="$(ssh -o BatchMode=yes "$TARGET" "$REMOTE_SCRIPT")" || die "远端安装失败"
    echo "$OUT" | sed 's/^/    /'
    NEED_CONFIG=0
    echo "$OUT" | grep -q NEED_CONFIG && NEED_CONFIG=1
  fi

  if [[ "${NEED_CONFIG:-0}" == 1 ]]; then
    log "上传配置模板"
    run scp -q config.example.yaml "${TARGET}:${CONFIG_FILE}"
    run ssh -o BatchMode=yes "$TARGET" "chmod 600 ${CONFIG_FILE}"
    warn "请编辑 ${TARGET}:${CONFIG_FILE} 填入凭证"
  else
    warn "远端已存在 ${CONFIG_FILE}，未覆盖"
  fi

  if [[ "$WITH_SYSTEMD" == 1 ]]; then
    log "上传 systemd 单元"
    run scp -q deploy/${BIN_NAME}-sync.service deploy/${BIN_NAME}-sync.timer "${TARGET}:/etc/systemd/system/"
    run ssh -o BatchMode=yes "$TARGET" "systemctl daemon-reload && systemctl enable ${BIN_NAME}-sync.timer"
    warn "定时器已启用但尚未启动。确认配置无误后执行："
    warn "  ssh ${TARGET} 'systemctl start ${BIN_NAME}-sync.timer'"
  fi
fi

# ---------------------------------------------------------------------------
# 3. 收尾提示
# ---------------------------------------------------------------------------
cat <<EOF

✓ 安装完成

下一步：
  1. 编辑配置      ${CONFIG_FILE}
  2. 授权网盘      ${BIN_NAME} auth login --config ${CONFIG_FILE}
  3. 体检          ${BIN_NAME} doctor --config ${CONFIG_FILE}
  4. 干跑验证      ${BIN_NAME} cp -r /apps/<应用名>/ oss://<bucket>/backup/ \\
                     --config ${CONFIG_FILE} --dry-run

⚠️  授权前请确认：应用未过审时只能访问 /apps/<应用名>/ 目录，且限 10 次/小时。
EOF
