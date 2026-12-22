# RaccoonBuddy · iOS 本地 AI 网关

SwiftUI + WKWebView 的 iOS 应用（纯 Swift，Xcode 27 / iOS 27 SDK）：同一进程内嵌统一网关（WorkBuddy + Raccoon），WKWebView 展示统一面板/子面板，循环近静音音频让 App 后台保活。主题色深蓝 `#003366`。

| 标签页 | 服务 | 统一端口 | 面板 |
|---|---|---|---|
| **WorkBuddy** | [jin66god/workbuddy2api-panel](https://github.com/jin66god/workbuddy2api-panel)（Go，`repo/cmd/server`） | 127.0.0.1:7890 | 统一面板 `/panel/`（子面板 `/wb/panel/`） |
| **Raccoon** | [xingluoyuankong/xhx2api](https://github.com/xingluoyuankong/xhx2api) 多账号网关（`repo/xhx2api`，同进程）：OpenAI / Anthropic / Responses / 生图 + 账号池 + 签到 + 面板 | 127.0.0.1:7890 | 统一面板 `/panel/`（子面板 `/xhx/panel/`） |

两网关合并为**单网关进程、单端口 7890、统一面板、统一 API**：

- 面板：浏览器访问 `http://127.0.0.1:7890/panel/`，顶栏切换 WorkBuddy / Raccoon（内嵌两个子面板）；App 原生标签页以 `?embed=1&tab=wb|xhx` 嵌入模式加载同一面板壳。
- API：统一入口 `http://127.0.0.1:7890/v1`，共用 `config.json` 的 `api_key`。`/v1/models` 聚合两边模型——WorkBuddy 保持原名，Raccoon模型统一加 `xhx/` 前缀；请求按 `model` 前缀路由（`xhx/...` → Raccoon，其余 → WorkBuddy），也可用请求头 `X-Backend: wb|xhx` 或 `?backend=xhx` 强制指定。
- 子网关直连路径仍保留：`/wb/v1/...`（WorkBuddy）、`/xhx/v1/...`（Raccoon）；均只监听回环地址。

## 源码结构

- `src/RaccoonBuddyApp.swift`：SwiftUI `@main` App 入口
- `src/Support.swift`：端口/地址常量、主题色、`WbStart` 声明
- `src/GatewayModel.swift`：网关启动/探测、WebView 管理、验证码桥与 JS 弹窗
- `src/ContentView.swift`：SwiftUI 顶栏与双 WebView 容器
- `src/CaptchaView.swift`：SwiftUI 安全验证页
- `src/WebView.swift`：`WKWebView` 的 SwiftUI 封装
- `src/GatewayViewController.swift`：顶栏（状态 + 手动刷新 + 标签切换 + 音频保活开关）、两个常驻 WKWebView（切标签不重载）、网关就绪探测、JS 弹窗代理、日志诊断、Raccoon验证码轮询
- `src/CaptchaViewController.swift`：Raccoon签到滑块验证（WKWebView 打开官方工作台 + 注入验证码脚本）
- `src/AudioKeepAlive.swift`：AVAudioSession `.playback + mixWithOthers` 循环 -63 dB 音频保活
- `Assets.xcassets/AppIcon.appiconset`：单张图标（单张 1024，actool 编译为 `Assets.car`）
- `lib/libwb2api.a`：Go 两个网关的 iOS c-archive

## 数据目录（Documents，Files 可见）

`config.json`、`auths/`、`data/state.json`；`xhx/config.json`、`xhx/auths/`、`xhx/data/`（Raccoon）。

## 主要流程

- **就绪探测**：依次探测统一网关 `:7890` 的 `/healthz`（WorkBuddy，收到任何 HTTP 响应即视为就绪）与 `/xhx/healthz`（Raccoon，要求返回 200）；未就绪期间标签页保持深蓝背景。
- **Raccoon登录**：面板「网页登录」→ 浏览器环回授权（Safari 登录后回调 `http://127.0.0.1:7890/auth/callback`）或扫码/授权码。
- **Raccoon签到**：每日积分需要阿里云验证码。iOS 无法启动无头 Chrome，改由 App 过验证：调度器挂起 → App 轮询 `/xhx/captcha/pending`（统一网关 `:7890`，api_key 鉴权）→ 弹验证页 → `POST /xhx/captcha/submit`。
- **图标**：与 RaccoonBuddy2.ipa 一致的亮蓝 `#2563EB` 底 + 白色Raccoon头图标，源图 `tools/logo_1024.png`，`tools/make_icon.py` 生成 App 图标与启动页 Logo。

## 构建

```sh
sh /var/minis/workspace/build-all.sh   # Go ios c-archive → Assets.car → Swift App → ad-hoc IPA
```

产物 `app/build/RaccoonBuddy.ipa`（bundle id `com.minis.raccoonbuddy`，最低 iOS 17.0，ad-hoc 签名需自行重签）。

## 故障排查

旧版Raccoon配置（无 `auth_dir` 字段）启动时会自动清理并重建；启动超时或未就绪时顶部状态栏会提示，可点击顶部状态文字重试。

## build 18：启动/加载提速与体积优化

- 体积：`iosgw` 构建通过 build tag 排除 iOS 上无法使用的无头 Chrome 功能（`internal/authbrowser`、`internal/remotebrowser`、`internal/captcha` 自动拖滑块实现），仅保留接口占位；链接加 `-Wl,-x -Wl,-dead_strip`。Go 静态库 29.0MB→23.1MB，App 二进制 23.8MB→17.3MB，IPA 8.4MB→6.7MB。
- 启动：首次探测间隔 0.15s（前 20 次，之后 0.5s）；音频保活延后到首帧渲染后（viewDidAppear）再启动。
- 加载：网关就绪后同时预加载两个标签面板（隐藏的 WebView），切标签立即显示。

## build 19：更换为持续更新的 GitHub 网关项目

- WorkBuddy：由 misakano7545/workbuddy2api-panel 旧快照更换为 [jin66god/workbuddy2api-panel](https://github.com/jin66god/workbuddy2api-panel) v1.29.0（Go，持续更新），保留 iOS 导出（`iosgw.go`）、端口改写、Raccoon侧车与验证码桥（build 20 起统一端口 7890）。
- Raccoon：由已失效的 rsfree/xhx2api 更换为 [xingluoyuankong/xhx2api](https://github.com/xingluoyuankong/xhx2api) v0.1.102（Go，持续更新），新增 `gateway/` 嵌入适配包（`Run` / `WriteDefault` / 验证码钩子），并保留 iOS 无头浏览器占位（`*_iosgw.go`）。

## build 20：两网关合并为单网关 · 统一端口 7890

- Raccoon网关不再监听独立端口：`xhx2api/gateway` 新增 `SetMountHandler`，由统一网关路由器挂载到 `/xhx/` 前缀下（去掉前缀后交给Raccoon handler），站内重定向自动补 `/xhx`。
- 统一端口 `127.0.0.1:7890`：WorkBuddy 在根路径，Raccoon走 `/xhx/`（`/xhx/panel/`、`/xhx/v1/...`、`/xhx/healthz`），验证码桥 `/xhx/captcha/*` 仍由主网关处理（build 21 起 WorkBuddy 也移到 `/wb/`，根路径 `/panel/` 变为统一面板壳）。
- Raccoon面板资源改为前缀自适应（`PANEL_BASE` + 相对路径），浏览器授权回调基址固定为 `http://127.0.0.1:7890`（回调路径 `/auth/callback`）。
- Swift 端：`Gateway.gatewayPort = 7890`，两个标签页分别加载 `/panel/` 与 `/xhx/panel/`。

## build 21：统一面板与统一 API

- 统一面板：新增 `cmd/server/panelshell.go`，`/panel/` 为标签页壳，内嵌 `/wb/panel/` 与 `/xhx/panel/`；WorkBuddy 子网关也挂载到 `/wb/` 前缀，其面板改为 `PANEL_BASE` 自适应路径。App 两个原生标签页以 `?embed=1&tab=wb|xhx` 加载同一面板。
- 统一 API：新增 `cmd/server/unified.go`，`/v1` 按 `model` 前缀路由（`xhx/` → Raccoon并剥前缀，其余 → WorkBuddy），`/v1/models` 聚合两边模型并为Raccoon模型加 `xhx/` 前缀；支持 `X-Backend` / `?backend=` 强制指定。
- 保留 `/wb/v1`、`/xhx/v1` 直连路径与 `/xhx/captcha/*` 验证码桥；根路径 `/auth/callback` 交给Raccoon处理浏览器授权回调（上游只认这个路径形状）。

## build 22：移动端布局与 App 图标修复

- WorkBuddy 移动端：`mobile.css` 在 ≤760px 下把 `.shell` 从桌面两列 grid 改为块级布局（`.main` 占满宽度）并禁止横向溢出，修复面板在手机/统一面板 iframe 内整体错位、左右被裁切。
- App 图标：`AppIcon.appiconset/Contents.json` 补上 `"platform": "ios"`，`actool --app-icon AppIcon` 才会把 AppIcon 编译进 `Assets.car`（此前只编进了 LaunchLogo/LaunchBG，桌面显示默认空白图标）。

## build 23：移动端限流提示修复、Raccoon 改名、统一配色与品牌精简

- 移动端账号卡：状态列 `display:contents`，限流/冷却提示 `.rate-limits` 独占整行并允许换行，修复右侧提示被裁切。
- 小浣熊统一改名 Raccoon（App 标签/状态、统一面板壳、Raccoon 面板标题与授权文案）。
- 统一配色：WorkBuddy / Raccoon 面板统一为 RaccoonBuddy 蓝（深色 `#60a5fa` / 实心 `#2563eb`，浅色 `#2563eb`）与同一套石墨中性色；App 主题色改为 `#2563EB`，统一面板壳同步配色。
- 去掉两个面板侧栏顶部的品牌块（WorkBuddy2API / Raccoon 网关 logo 标题区）。
- WorkBuddy 侧栏底部版本行改为 `v1.29.0`（去掉「本地内存」），构建注入版本号改为 `1.29.0`。


## build 24：全量代码审查与清理

- 移除两个面板侧栏品牌块后残留的 `.brand` CSS、`navSub`/`navRedis` 死代码引用。
- 补齐 `tools/profile.py`（`mk.py` p12 签名路径依赖，之前缺失）。
- SDK 路径从缺失的 iPhoneOS27.1 更新为 iPhoneOS26.5；精简未使用的 Security/CoreGraphics/AudioToolbox framework 配置。
- 统一版本号与构建脚本，移除无效/过期配置。

## 版本 1.0（build 1）：SwiftUI 重写

- App 全部改用纯 Swift + SwiftUI：`@main App`、`ContentView`、`GatewayModel`、`CaptchaView`、`WebView`（UIViewRepresentable）。
- 构建工具链固定 Xcode 27 + iOS 27 SDK，部署目标 iOS 27.0。
- 版本号 1.0、构建号 1。

## 深度优化（1.0）

- Swift：并行探测双网关、复用 URLSession、共享 WKProcessPool、懒加载页面、后台标签 45 秒后卸载、隐藏 WebView 移出视图树。
- Go：iOS 下 `debug.SetGCPercent(50)` + 384MB 软内存上限，降低网关常驻内存。
- 移动端：两面板统一 2 列统计卡、顶栏图标按钮最小 32pt 触控高度、横向溢出兜底。
