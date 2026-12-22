#!/bin/sh
# Build RaccoonBuddy.ipa on macOS (Xcode command line tools only).
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

SDK="$(xcrun --sdk iphoneos --show-sdk-path)"
CLANG="$(xcrun --sdk iphoneos --find clang)"
SWIFTC="$(xcrun --sdk iphoneos --find swiftc)"
APP_VERSION="${APP_VERSION:-1.29.0}"

mkdir -p app/lib app/build

echo "==> Go iOS c-archive"
(
  cd repo
  CC="$CLANG -target arm64-apple-ios27.0 -isysroot $SDK" \
  GOOS=ios GOARCH=arm64 CGO_ENABLED=1 \
  go build -tags iosgw -buildmode=c-archive -trimpath \
    -ldflags="-s -w -buildid= -X main.appVersion=$APP_VERSION" \
    -o ../app/lib/libwb2api.a ./cmd/server
)

echo "==> Assets.car"
rm -rf app/assets_out
mkdir -p app/assets_out
xcrun actool app/Assets.xcassets \
  --compile app/assets_out --platform iphoneos \
  --minimum-deployment-target 27.0 --app-icon AppIcon \
  --output-partial-info-plist /tmp/raccoon_icon_partial.plist >/dev/null

echo "==> Swift app"
APP="app/build/Payload/RaccoonBuddy.app"
rm -rf app/build
mkdir -p "$APP"
"$SWIFTC" -target arm64-apple-ios27.0 -sdk "$SDK" -Osize -whole-module-optimization \
  -module-name RaccoonBuddy \
  app/src/*.swift \
  -L app/lib -lwb2api \
  -framework UIKit -framework Foundation -framework WebKit \
  -framework AVFoundation \
  -lresolv -Xlinker -dead_strip -Xlinker -x -Xlinker -S \
  -o "$APP/RaccoonBuddy"

cp app/Info.plist "$APP/Info.plist"
cp app/assets_out/Assets.car "$APP/Assets.car"
codesign --force --sign - "$APP"

echo "==> IPA"
cd app/build
rm -f RaccoonBuddy.ipa
zip -qry -9 RaccoonBuddy.ipa Payload
ls -lh RaccoonBuddy.ipa
