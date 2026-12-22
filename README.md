# RaccoonBuddy 源码包

iOS 应用 + 内嵌 Go 网关源码。

## 目录

- `app/`：Swift 源码（`src/*.swift`）、`Assets.xcassets`（图标/启动页）、`project.yaml`、`app/README.md`
- `repo/`：Go 网关源码
  - `cmd/server`：WorkBuddy 网关 + iOS 导出（`iosgw.go`）+ Raccoon侧车（`xhxsidecar.go`）+ 统一路由/API（`unified.go`）+ 统一面板壳（`panelshell.go`）+ App 验证码桥（`xhxcaptcha.go`）
  - `internal/` 等：WorkBuddy 网关源码，来自 [jin66god/workbuddy2api-panel](https://github.com/jin66god/workbuddy2api-panel)（持续更新的 Go 项目，v1.29.0）
  - `xhx2api/`：Raccoon网关，来自 [xingluoyuankong/xhx2api](https://github.com/xingluoyuankong/xhx2api)（持续更新的 Go 项目，v0.1.102；module github.com/rsfree/xhx2api），`gateway/` 为 iOS 嵌入适配包
- `tools/`：`mk.py`（iOS 打包脚本，支持 libs/ldflags）、`make_icon.py`（图标生成）、`actool_bin`（编译 Assets.car 的开源 actool）
- `build-all.sh`：一键重建脚本（路径默认 `/var/minis/workspace`，按需修改 ROOT）

两网关已合并为单网关进程，统一监听 `127.0.0.1:7890`：统一面板 `/panel/`（内嵌 WorkBuddy `/wb/panel/` 与Raccoon `/xhx/panel/`），统一 API `/v1`（按 `model` 前缀 `xhx/` 路由到Raccoon，其余走 WorkBuddy）。

## 构建依赖

- iPhoneOS27.1 SDK（`~/.ios-sdk/iPhoneOS27.1.sdk`）、Swift 6.4 工具链、clang/lld、Go 1.27+
- 构建：`sh build-all.sh` → `app/build/RaccoonBuddy.ipa`（ad-hoc 签名，需自行重签安装）
