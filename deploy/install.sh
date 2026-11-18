#!/usr/bin/env bash
# Flapp Web 一键安装脚本（Linux VPS）
# 用法: sudo bash install.sh [WEB_PORT]
set -euo pipefail

WEB_PORT="${1:-8080}"
PREFIX="/opt/flapp"
MIHOMO_VER="v1.19.34"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) M="amd64" ;;
  aarch64|arm64) M="arm64" ;;
  *) echo "不支持的架构: $ARCH"; exit 1 ;;
esac

echo "==> 安装目录: $PREFIX  (Web 端口 $WEB_PORT, 架构 $M)"
mkdir -p "$PREFIX/bin" "$PREFIX/data/core" "$PREFIX/data/logs"

# 1) 安装主程序
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [ -f "$SRC_DIR/flapp-web-linux-$M" ]; then
  install -m 0755 "$SRC_DIR/flapp-web-linux-$M" "$PREFIX/bin/flapp-web"
elif [ -f "$SRC_DIR/flapp-web" ]; then
  install -m 0755 "$SRC_DIR/flapp-web" "$PREFIX/bin/flapp-web"
else
  echo "!! 未找到 flapp-web 二进制，请把 flapp-web-linux-$M 放在本脚本同目录"; exit 1
fi

# 2) 安装 mihomo 内核
if [ ! -x "$PREFIX/data/core/mihomo" ]; then
  echo "==> 下载 mihomo $MIHOMO_VER"
  TMP="$(mktemp -d)"
  URLS=(
    "https://github.com/MetaCubeX/mihomo/releases/download/$MIHOMO_VER/mihomo-linux-$M-$MIHOMO_VER.gz"
    "https://ghproxy.net/https://github.com/MetaCubeX/mihomo/releases/download/$MIHOMO_VER/mihomo-linux-$M-$MIHOMO_VER.gz"
    "https://gh-proxy.com/https://github.com/MetaCubeX/mihomo/releases/download/$MIHOMO_VER/mihomo-linux-$M-$MIHOMO_VER.gz"
  )
  OK=0
  for u in "${URLS[@]}"; do
    if curl -fL --retry 2 --connect-timeout 15 -o "$TMP/m.gz" "$u"; then OK=1; break; fi
    echo "   下载失败，换源重试…"
  done
  [ "$OK" = "1" ] || { echo "!! mihomo 下载失败，请手动放到 $PREFIX/data/core/mihomo"; exit 1; }
  gunzip -c "$TMP/m.gz" > "$PREFIX/data/core/mihomo"
  chmod 0755 "$PREFIX/data/core/mihomo"
  rm -rf "$TMP"
fi
"$PREFIX/data/core/mihomo" -v | head -n 1

# 3) 生成管理密码
ADMIN_PASS="${FLAPP_ADMIN_PASS:-$(head -c 9 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 12)}"

# 4) systemd
cat > /etc/systemd/system/flapp-web.service <<EOF
[Unit]
Description=Flapp Web - 机场订阅代理网关
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=$PREFIX
Environment=FLAPP_AUTOSTART=1
ExecStart=$PREFIX/bin/flapp-web -addr 0.0.0.0:$WEB_PORT -data $PREFIX/data
Restart=always
RestartSec=3
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable flapp-web >/dev/null 2>&1 || true

# 首次设置密码（仅在配置不存在时生效）
FRESH=0
if [ ! -f "$PREFIX/data/config.json" ]; then
  FRESH=1
  "$PREFIX/bin/flapp-web" -data "$PREFIX/data" -admin-pass "$ADMIN_PASS" -set-only >/dev/null 2>&1 || true
fi
systemctl restart flapp-web
sleep 2
systemctl is-active --quiet flapp-web && echo "==> flapp-web 运行中" || echo "!! flapp-web 启动失败，请查看 journalctl -u flapp-web -n 50"

IP="$(curl -s --max-time 5 https://api.ipify.org || echo '<VPS_IP>')"
if [ "$FRESH" = "1" ]; then PWLINE="密  码  : $ADMIN_PASS"; else PWLINE="密  码  : 沿用已有配置（忘记可删 $PREFIX/data/config.json 后重装）"; fi

cat <<EOF

================ Flapp Web 安装完成 ================
访问地址: http://$IP:$WEB_PORT
用户名  : admin
$PWLINE

后续步骤:
  1. 用浏览器打开上面的地址
  2. 「概览」填面板地址/邮箱/密码 → 登录并获取订阅
  3. 「链式代理」选择入口(可多个)与出口 → 保存并应用
  4. 「代理入口」设置端口与账号密码 → 本地用该代理上网

常用命令:
  systemctl status flapp-web
  journalctl -u flapp-web -f
  tail -f $PREFIX/data/logs/core.log
===================================================
EOF

