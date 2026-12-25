#!/bin/bash
################################################################################
# 从本目录（crush-ui/frontend）构建前端，并把产物同步到 crush-ui/web/。
#
# 【唯一权威前端源码位置】crush-ui/frontend/
# 不要再引用 src/claudecode-webui —— 那是历史来源，现已归档不再使用。
#
# 用法：./build.sh
################################################################################
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WEB="$HERE/../web"
PATH=/home/deepin/.local/nodejs_v24/bin:$PATH
export PATH

# 依赖检查
[ -f "$HERE/package.json" ] || { echo "缺少 package.json" >&2; exit 1; }
if [ ! -x "$HERE/node_modules/.bin/vite" ]; then
    echo "前端依赖未安装：请在本目录执行 npm install（或 pnpm install）" >&2
    exit 1
fi

echo "==> 类型检查"
(cd "$HERE" && "$HERE/node_modules/.bin/tsc" --noEmit)

echo "==> 构建"
# 版本号取我们自己排的 tag（ccrush 仓库最新 tag），与 /api/info 的关于页版本一致。
VERSION="$(git -C "$HERE/.." describe --tags --abbrev=0 2>/dev/null || echo "v0.1.32")"
(cd "$HERE" && CCWEB_VERSION="$VERSION" "$HERE/node_modules/.bin/vite" build)

echo "==> 同步 dist → web"
rm -rf "$WEB"/*
cp -r "$HERE/dist"/* "$WEB"/
ENTRY="$(grep -o 'assets/index-[A-Za-z0-9_-]*\.js' "$WEB/index.html" | head -1)"
echo "完成：前端入口 $ENTRY"
