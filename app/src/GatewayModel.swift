import SwiftUI
import WebKit
import UIKit
import Foundation
import Combine

struct JSDialog: Identifiable {
    enum Kind { case alert, confirm, prompt }
    let id = UUID()
    let kind: Kind
    let message: String
    let defaultText: String?
    let onAlert: () -> Void
    let onConfirm: (Bool) -> Void
    let onPrompt: (String?) -> Void
}

final class GatewayModel: NSObject, ObservableObject, WKNavigationDelegate, WKUIDelegate {
    @Published var selectedTab: GatewayTab = .workbuddy
    @Published var wbReady = false
    @Published var xhxReady = false
    @Published var statusText = "网关启动中…"
    @Published var statusColor: Color = .orange
    @Published var keepAlive: Bool
    @Published var dialog: JSDialog?
    @Published var captchaTask: CaptchaTask?

    var wbWebView: WKWebView!
    var xhxWebView: WKWebView!

    private var docsDir = ""
    private var configPath = ""
    private var apiKeyCache: String?
    private var wbLoaded = false
    private var xhxLoaded = false
    private var polling = false
    private var failed = false
    private var pollCount = 0
    private var wbRetry = 0
    private var xhxRetry = 0
    private var captchaTimer: Timer?
    private var captchaChecking = false
    private var keepAliveStarted = false
    static let processPool = WKProcessPool()
    private lazy var probeSession: URLSession = {
        let sc = URLSessionConfiguration.ephemeral
        sc.timeoutIntervalForRequest = 2
        sc.requestCachePolicy = .reloadIgnoringLocalCacheData
        return URLSession(configuration: sc)
    }()

    override init() {
        let d = UserDefaults.standard
        keepAlive = d.object(forKey: Gateway.keepAlivePref) == nil ? true : d.bool(forKey: Gateway.keepAlivePref)
        super.init()
        prepareStorage()
        wbWebView = makeWebView()
        xhxWebView = makeWebView()
        NotificationCenter.default.addObserver(self, selector: #selector(onMemoryWarning),
                                               name: UIApplication.didReceiveMemoryWarningNotification, object: nil)
        AudioKeepAlive.shared.onStateChange = { [weak self] _, message in
            guard let self, !message.isEmpty else { return }
            DispatchQueue.main.async {
                if !self.wbReady && !self.xhxReady && !self.polling {
                    self.statusText = message
                    self.statusColor = .orange
                }
            }
        }
        bootGateway()
    }

    private func makeWebView() -> WKWebView {
        let cfg = WKWebViewConfiguration()
        cfg.defaultWebpagePreferences.allowsContentJavaScript = true
        cfg.allowsInlineMediaPlayback = true
        cfg.preferences.javaScriptCanOpenWindowsAutomatically = true
        cfg.processPool = Self.processPool
        cfg.dataDetectorTypes = []
        let wv = WKWebView(frame: .zero, configuration: cfg)
        wv.isOpaque = true
        wv.backgroundColor = Gateway.panelBackgroundUIColor
        wv.scrollView.backgroundColor = Gateway.panelBackgroundUIColor
        wv.navigationDelegate = self
        wv.uiDelegate = self
        wv.allowsLinkPreview = false
        wv.allowsBackForwardNavigationGestures = false
        return wv
    }

    private func prepareStorage() {
        let fm = FileManager.default
        docsDir = fm.urls(for: .documentDirectory, in: .userDomainMask).first!.path
        for sub in ["auths", "data", "xhx/auths", "xhx/data"] {
            try? fm.createDirectory(atPath: docsDir + "/" + sub, withIntermediateDirectories: true)
        }
        configPath = docsDir + "/config.json"
        chdir(docsDir)
    }

    func apiKey() -> String {
        if let k = apiKeyCache { return k }
        var key = ""
        if let d = FileManager.default.contents(atPath: configPath),
           let o = (try? JSONSerialization.jsonObject(with: d)) as? [String: Any],
           let k = o["api_key"] as? String {
            key = k
        }
        apiKeyCache = key
        return key
    }

    // MARK: - Gateway lifecycle

    private func bootGateway() {
        let cfg = configPath
        DispatchQueue.global(qos: .userInitiated).async {
            cfg.withCString { _ = WbStart(UnsafeMutablePointer(mutating: $0)) }
        }
        startPolling()
    }

    private func probe(_ urlString: String, requireOK: Bool, done: @escaping (Bool) -> Void) {
        guard let url = URL(string: urlString) else { done(false); return }
        let req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalAndRemoteCacheData, timeoutInterval: 2)
        probeSession.dataTask(with: req) { _, resp, err in
            if requireOK {
                let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
                done(err == nil && status == 200)
            } else {
                done(err == nil && resp != nil)
            }
        }.resume()
    }

    private func startPolling() {
        if polling { return }
        polling = true
        failed = false
        pollCount = 0
        pollGateways()
    }

    private func pollGateways() {
        pollCount += 1
        let group = DispatchGroup()
        if !wbReady {
            group.enter()
            probe(Gateway.workbuddyBase + "/healthz", requireOK: false) { [weak self] ok in
                DispatchQueue.main.async {
                    guard let self else { group.leave(); return }
                    if ok && !self.wbReady { self.onWBReady() }
                    group.leave()
                }
            }
        }
        if !xhxReady {
            group.enter()
            probe(Gateway.xhxBase + "/healthz", requireOK: true) { [weak self] ok in
                DispatchQueue.main.async {
                    guard let self else { group.leave(); return }
                    if ok && !self.xhxReady { self.onXhxReady() }
                    group.leave()
                }
            }
        }
        group.notify(queue: .main) { [weak self] in self?.completePollCycle() }
    }

    private func onWBReady() {
        wbReady = true
        apiKeyCache = nil
        failed = false
        refreshStatus()
        if selectedTab == .workbuddy && !wbLoaded { loadTab(.workbuddy) }
        preloadOtherIfReady()
    }

    private func onXhxReady() {
        xhxReady = true
        failed = false
        refreshStatus()
        if selectedTab == .xhx && !xhxLoaded { loadTab(.xhx) }
        preloadOtherIfReady()
        startCaptchaWatcher()
    }

    /// 两个网关都就绪后，预加载非当前标签页：切换标签零等待、零闪屏。
    private func preloadOtherIfReady() {
        guard wbReady && xhxReady else { return }
        if selectedTab == .workbuddy && !xhxLoaded { loadTab(.xhx) }
        if selectedTab == .xhx && !wbLoaded { loadTab(.workbuddy) }
    }

    private func completePollCycle() {
        if wbReady && xhxReady {
            polling = false
            pollCount = 0
            refreshStatus()
            return
        }
        if pollCount < 240 {
            let delay = pollCount <= 20 ? 0.15 : 0.5
            DispatchQueue.main.asyncAfter(deadline: .now() + delay) { [weak self] in self?.pollGateways() }
        } else {
            polling = false
            onPollTimeout()
        }
    }

    private func onPollTimeout() {
        failed = true
        refreshStatus()
        if wbReady && !wbLoaded { loadTab(.workbuddy) }
        if xhxReady && !xhxLoaded { loadTab(.xhx) }
    }

    private func refreshStatus() {
        if failed && !(wbReady && xhxReady) {
            statusText = wbReady ? "Raccoon 未就绪（点此重试）" : "网关启动超时（点此重试）"
            statusColor = .red
            return
        }
        if wbReady && xhxReady {
            statusText = "网关运行中 · 127.0.0.1:\(Gateway.gatewayPort)"
            statusColor = .green
        } else if wbReady {
            statusText = "WorkBuddy 就绪 · Raccoon 启动中…"
            statusColor = .orange
        } else if xhxReady {
            statusText = "Raccoon 就绪 · WorkBuddy 启动中…"
            statusColor = .orange
        } else {
            statusText = "网关启动中…"
            statusColor = .orange
        }
    }

    // MARK: - Tabs

    private func tabURL(_ tab: GatewayTab) -> URL? {
        var comps = URLComponents(string: Gateway.workbuddyBase + "/panel/")
        var items = [
            URLQueryItem(name: "embed", value: "1"),
            URLQueryItem(name: "tab", value: tab.tabParam),
        ]
        let k = apiKey()
        if !k.isEmpty { items.append(URLQueryItem(name: "key", value: k)) }
        comps?.queryItems = items
        return comps?.url
    }

    private func loadTab(_ tab: GatewayTab) {
        let ready = tab == .workbuddy ? wbReady : xhxReady
        let wv: WKWebView = tab == .workbuddy ? wbWebView! : xhxWebView!
        guard ready, let url = tabURL(tab) else { return }
        wv.stopLoading()
        if tab == .workbuddy { wbRetry = 0; wbLoaded = true } else { xhxRetry = 0; xhxLoaded = true }
        wv.load(URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    func onTabChange(_ tab: GatewayTab) {
        let ready = tab == .workbuddy ? wbReady : xhxReady
        let loaded = tab == .workbuddy ? wbLoaded : xhxLoaded
        if ready {
            if !loaded { loadTab(tab) }
        } else {
            startPolling()
        }
    }

    /// 仅在系统内存告警时卸载后台标签页；平时两个页面常驻，切换零重载零闪屏。
    @objc private func onMemoryWarning() {
        let other: GatewayTab = selectedTab == .workbuddy ? .xhx : .workbuddy
        unloadTab(other)
    }

    private func unloadTab(_ tab: GatewayTab) {
        let loaded = tab == .workbuddy ? wbLoaded : xhxLoaded
        guard loaded else { return }
        let wv: WKWebView = tab == .workbuddy ? wbWebView! : xhxWebView!
        wv.stopLoading()
        wv.loadHTMLString("", baseURL: nil)
        if tab == .workbuddy { wbLoaded = false } else { xhxLoaded = false }
    }

    func onReload() {
        if !(wbReady && xhxReady) {
            startPolling()
            return
        }
        let tab = selectedTab
        let ready = tab == .workbuddy ? wbReady : xhxReady
        guard ready else { startPolling(); return }
        let wv: WKWebView = tab == .workbuddy ? wbWebView! : xhxWebView!
        if let u = wv.url, Gateway.isLoopback(u.host) {
            wv.reload()
        } else {
            loadTab(tab)
        }
    }

    func onStatusTap() {
        if wbReady && xhxReady { onReload() } else { startPolling() }
    }

    // MARK: - Keep alive / scene

    func onAppear() {
        if !keepAliveStarted {
            keepAliveStarted = true
            if keepAlive { _ = AudioKeepAlive.shared.start() }
        }
    }

    func setKeepAlive(_ on: Bool) {
        keepAlive = on
        UserDefaults.standard.set(on, forKey: Gateway.keepAlivePref)
        AudioKeepAlive.shared.setEnabled(on)
    }

    func handleScenePhase(_ phase: ScenePhase) {
        switch phase {
        case .active:
            if !(wbReady && xhxReady) { startPolling() } else { startCaptchaWatcher() }
        case .background:
            stopCaptchaWatcher()
        default:
            break
        }
    }

    // MARK: - Captcha watcher

    private func startCaptchaWatcher() {
        guard captchaTimer == nil, xhxReady else { return }
        captchaTimer = Timer.scheduledTimer(withTimeInterval: 2.0, repeats: true) { [weak self] _ in
            self?.checkPendingCaptcha()
        }
        checkPendingCaptcha()
    }

    private func stopCaptchaWatcher() {
        captchaTimer?.invalidate()
        captchaTimer = nil
    }

    private func checkPendingCaptcha() {
        guard xhxReady, captchaTask == nil, !captchaChecking,
              UIApplication.shared.applicationState == .active else { return }
        captchaChecking = true
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/pending")
        let k = apiKey()
        if !k.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: k)] }
        guard let url = comps?.url else { captchaChecking = false; return }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 2)
        req.timeoutInterval = 2
        URLSession.shared.dataTask(with: req) { [weak self] data, _, _ in
            var task: CaptchaTask?
            if let data,
               let o = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
               (o["pending"] as? Bool) == true,
               let id = o["id"] as? String,
               let page = o["page_url"] as? String,
               let script = o["script"] as? String,
               let pageURL = URL(string: page) {
                task = CaptchaTask(taskID: id, pageURL: pageURL, script: script)
            }
            DispatchQueue.main.async {
                guard let self else { return }
                self.captchaChecking = false
                if let task, self.captchaTask == nil, UIApplication.shared.applicationState == .active {
                    self.captchaTask = task
                }
            }
        }.resume()
    }

    // MARK: - JS dialog

    var dialogTitle: String {
        guard let d = dialog else { return "" }
        switch d.kind {
        case .alert: return "提示"
        case .confirm: return "确认"
        case .prompt: return "输入"
        }
    }

    func resolveDialog(_ value: String?) {
        guard let d = dialog else { return }
        dialog = nil
        switch d.kind {
        case .alert: d.onAlert()
        case .confirm: d.onConfirm(value != nil)
        case .prompt: d.onPrompt(value)
        }
    }

    // MARK: - WKNavigationDelegate

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        if webView === wbWebView { wbRetry = 0 } else if webView === xhxWebView { xhxRetry = 0 }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        let isWB = webView === wbWebView
        let tab: GatewayTab = isWB ? .workbuddy : .xhx
        let ready = isWB ? wbReady : xhxReady
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }
        guard ready else { return }
        let retries = isWB ? wbRetry : xhxRetry
        if retries >= 6 { return }
        if isWB { wbRetry += 1 } else { xhxRetry += 1 }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.5 + 0.3 * Double(retries + 1)) { [weak self] in
            self?.loadTab(tab)
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let url = navigationAction.request.url, let scheme = url.scheme?.lowercased() else {
            decisionHandler(.allow); return
        }
        let target = navigationAction.targetFrame
        switch scheme {
        case "http", "https":
            if let f = target, !f.isMainFrame {
                if Gateway.isAllowedSubframe(url.host) {
                    decisionHandler(.allow)
                } else {
                    UIApplication.shared.open(url)
                    decisionHandler(.cancel)
                }
                return
            }
            if target == nil { decisionHandler(.allow); return }
            if Gateway.isLoopback(url.host) {
                decisionHandler(.allow); return
            }
            UIApplication.shared.open(url)
            decisionHandler(.cancel)
        case "about", "blob", "data":
            decisionHandler(.allow)
        case "javascript", "file":
            decisionHandler(.cancel)
        default:
            decisionHandler(.cancel)
            if UIApplication.shared.canOpenURL(url) { UIApplication.shared.open(url) }
        }
    }

    // MARK: - WKUIDelegate

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        guard let url = navigationAction.request.url, let scheme = url.scheme?.lowercased() else { return nil }
        if Gateway.isLoopback(url.host) {
            webView.load(URLRequest(url: url))
        } else if scheme == "http" || scheme == "https" {
            UIApplication.shared.open(url)
        }
        return nil
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
        if dialog != nil { completionHandler(); return }
        dialog = JSDialog(kind: .alert, message: message, defaultText: nil,
                          onAlert: completionHandler, onConfirm: { _ in }, onPrompt: { _ in })
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        if dialog != nil { completionHandler(false); return }
        dialog = JSDialog(kind: .confirm, message: message, defaultText: nil,
                          onAlert: {}, onConfirm: completionHandler, onPrompt: { _ in })
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo,
                 completionHandler: @escaping (String?) -> Void) {
        if dialog != nil { completionHandler(nil); return }
        dialog = JSDialog(kind: .prompt, message: prompt, defaultText: defaultText,
                          onAlert: {}, onConfirm: { _ in }, onPrompt: completionHandler)
    }
}
