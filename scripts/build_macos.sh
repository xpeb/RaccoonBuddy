#!/bin/sh
# Build RaccoonBuddy.ipa on macOS (Xcode command line tools only).
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

SDK="$(xcrun --sdk iphoneos --show-sdk-path)"
CLANG="$(xcrun --sdk iphoneos --find clang)"
SWIFTC="$(xcrun --sdk iphoneos --find swiftc)"
APP_VERSION="${APP_VERSION:-2026.12.22.0400}"

mkdir -p app/lib app/build

echo "==> Go iOS c-archive"
(
  cd repo
  CC="$CLANG -target arm64-apple-ios17.0 -isysroot $SDK" \
  GOOS=ios GOARCH=arm64 CGO_ENABLED=1 \
  go build -tags iosgw -buildmode=c-archive \
    -ldflags="-s -w -X main.appVersion=$APP_VERSION" \
    -o ../app/lib/libwb2api.a ./cmd/server
)

echo "==> Assets.car"
rm -rf app/assets_out
mkdir -p app/assets_out
xcrun actool app/Assets.xcassets \
  --compile app/assets_out --platform iphoneos \
  --minimum-deployment-target 17.0 --app-icon AppIcon \
  --output-partial-info-plist /tmp/raccoon_icon_partial.plist >/dev/null

echo "==> Swift app"
APP="app/build/Payload/RaccoonBuddy.app"
rm -rf app/build
mkdir -p "$APP"
"$SWIFTC" -target arm64-apple-ios17.0 -sdk "$SDK" -O \
  -module-name RaccoonBuddy \
  app/src/main.swift \
  app/src/Support.swift \
  app/src/GatewayViewController.swift \
  app/src/CaptchaViewController.swift \
  app/src/AudioKeepAlive.swift \
  -L app/lib -lwb2api \
  -framework UIKit -framework Foundation -framework WebKit \
  -framework AVFoundation -framework AudioToolbox \
  -framework Security -framework CoreGraphics \
  -lresolv -Xlinker -dead_strip \
  -o "$APP/RaccoonBuddy"

cp app/Info.plist "$APP/Info.plist"
cp app/assets_out/Assets.car "$APP/Assets.car"
codesign --force --sign - "$APP"

echo "==> IPA"
cd app/build
rm -f RaccoonBuddy.ipa
zip -qry RaccoonBuddy.ipa Payload
ls -lh RaccoonBuddy.ipa
