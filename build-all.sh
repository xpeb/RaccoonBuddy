#!/bin/sh
# 一键重建（Swift + iPhoneOS27.1 SDK）：Go 网关 → iOS c-archive → 图标 Assets.car → Swift App(IPA)
set -e
ROOT=/var/minis/workspace
SDK=/root/.ios-sdk/iPhoneOS27.1.sdk
export GOPATH=/root/go GOCACHE=/root/.cache/go-build GOPROXY=https://goproxy.cn,direct GOFLAGS=-mod=mod
cd "$ROOT/repo"
CC="clang -target arm64-apple-ios17.0 -isysroot $SDK" GOOS=ios GOARCH=arm64 CGO_ENABLED=1 \
  go build -tags iosgw -buildmode=c-archive -ldflags="-s -w -X main.appVersion=2026.12.22.0400" \
  -o "$ROOT/app/lib/libwb2api.a" ./cmd/server
# 图标资源目录 → Assets.car（含浅色/深色外观，系统自动适配）
cd "$ROOT/app"
rm -rf assets_out && mkdir -p assets_out
"$ROOT/tools/actool_bin" Assets.xcassets --compile assets_out --platform iphoneos \
  --minimum-deployment-target 17.0 --app-icon AppIcon \
  --output-partial-info-plist /tmp/raccoon_icon_partial.plist >/dev/null
cd "$ROOT"
python3 tools/mk.py app
echo "IPA: $ROOT/app/build/RaccoonBuddy.ipa"
