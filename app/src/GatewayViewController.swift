import UIKit
import WebKit
import Foundation
import Darwin

final class GatewayViewController: UIViewController, WKNavigationDelegate, WKUIDelegate {
    /// 供 CaptchaViewController 拼本地网关接口 URL（与 apiKey() 同源）。
    static var sharedAPIKey = ""

    // MARK: - Views

    private let wbWebView = GatewayViewController.makeWebView()
    private let xhxWebView = GatewayViewController.makeWebView()
    private let progress = UIProgressView(progressViewStyle: .bar)
    private let statusLabel = UILabel()
    private let statusDot = UIView()
    private let tabControl = UISegmentedControl(items: ["WorkBuddy", "Raccoon"])
    private let keepSwitch = UISwitch()
    private let reloadButton = UIButton(type: .system)
    private var progressObs: [NSKeyValueObservation] = []

    // MARK: - State

    private var wbReady = false
    private var xhxReady = false
    private var wbLoaded = false
    private var xhxLoaded = false
    private var polling = false
    private var failed = false
    private var pollCount = 0
    private var wbRetry = 0
    private var xhxRetry = 0
    private var dialogOpen = false
    private var started = false
    private var keepAliveStarted = false
    private var docsDir = ""
    private var configPath = ""
    private var apiKeyCache: String?
    private var captchaTimer: Timer?
    private var captchaVC: CaptchaViewController?
    private var captchaChecking = false
    private var activeTab: GatewayTab {
        get { GatewayTab(rawValue: tabControl.selectedSegmentIndex) ?? .workbuddy }
        set { tabControl.selectedSegmentIndex = newValue.rawValue }
    }

    private var activeWebView: WKWebView {
        activeTab == .workbuddy ? wbWebView : xhxWebView
    }

    private static func makeWebView() -> WKWebView {
        let cfg = WKWebViewConfiguration()
        cfg.defaultWebpagePreferences.allowsContentJavaScript = true
        cfg.allowsInlineMediaPlayback = true
        cfg.preferences.javaScriptCanOpenWindowsAutomatically = true
        let wv = WKWebView(frame: .zero, configuration: cfg)
        wv.isOpaque = true
        wv.backgroundColor = Gateway.accent
        wv.scrollView.backgroundColor = Gateway.accent
        return wv
    }

    // MARK: - Lifecycle

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .systemBackground
        view.tintColor = Gateway.accent
        buildUI()
        prepareStorage()
        NotificationCenter.default.addObserver(self, selector: #selector(onForeground),
                                               name: UIApplication.willEnterForegroundNotification, object: nil)
        NotificationCenter.default.addObserver(self, selector: #selector(onBackground),
                                               name: UIApplication.didEnterBackgroundNotification, object: nil)
        bootGateway()
    }

    override func viewDidAppear(_ animated: Bool) {
        super.viewDidAppear(animated)
        // 首帧渲染后再启动音频保活，避免阻塞启动。
        if !keepAliveStarted {
            keepAliveStarted = true
            setupKeepAlive()
        }
    }

    private func buildUI() {
        let header = UIView()
        header.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(header)

        statusDot.translatesAutoresizingMaskIntoConstraints = false
        statusDot.layer.cornerRadius = 5
        statusDot.backgroundColor = .systemOrange
        header.addSubview(statusDot)

        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        statusLabel.font = .monospacedSystemFont(ofSize: 12, weight: .semibold)
        statusLabel.textColor = .label
        statusLabel.text = "网关启动中…"
        statusLabel.lineBreakMode = .byTruncatingTail
        statusLabel.isUserInteractionEnabled = true
        statusLabel.addGestureRecognizer(UITapGestureRecognizer(target: self, action: #selector(onStatusTap)))
        header.addSubview(statusLabel)

        reloadButton.translatesAutoresizingMaskIntoConstraints = false
        reloadButton.setImage(UIImage(systemName: "arrow.clockwise"), for: .normal)
        reloadButton.addTarget(self, action: #selector(onReload), for: .touchUpInside)
        header.addSubview(reloadButton)

        tabControl.translatesAutoresizingMaskIntoConstraints = false
        tabControl.selectedSegmentIndex = 0
        tabControl.selectedSegmentTintColor = Gateway.accent
        tabControl.setTitleTextAttributes([.foregroundColor: UIColor.white], for: .selected)
        tabControl.addTarget(self, action: #selector(onTabChange), for: .valueChanged)
        header.addSubview(tabControl)

        let kl = UILabel()
        kl.translatesAutoresizingMaskIntoConstraints = false
        kl.text = "音频保活"
        kl.font = .systemFont(ofSize: 12, weight: .medium)
        kl.textColor = .secondaryLabel
        header.addSubview(kl)

        keepSwitch.translatesAutoresizingMaskIntoConstraints = false
        keepSwitch.transform = CGAffineTransform(scaleX: 0.78, y: 0.78)
        keepSwitch.onTintColor = Gateway.accent
        let defaults = UserDefaults.standard
        keepSwitch.isOn = defaults.object(forKey: Gateway.keepAlivePref) == nil
            ? true : defaults.bool(forKey: Gateway.keepAlivePref)
        keepSwitch.addTarget(self, action: #selector(onKeepToggle), for: .valueChanged)
        header.addSubview(keepSwitch)

        progress.translatesAutoresizingMaskIntoConstraints = false
        progress.progressTintColor = Gateway.accent
        view.addSubview(progress)

        let line = UIView()
        line.translatesAutoresizingMaskIntoConstraints = false
        line.backgroundColor = .separator
        view.addSubview(line)

        let g = view.safeAreaLayoutGuide
        var constraints: [NSLayoutConstraint] = [
            header.topAnchor.constraint(equalTo: g.topAnchor),
            header.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            header.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            header.heightAnchor.constraint(equalToConstant: 80),

            statusDot.leadingAnchor.constraint(equalTo: header.leadingAnchor, constant: 12),
            statusDot.topAnchor.constraint(equalTo: header.topAnchor, constant: 17),
            statusDot.widthAnchor.constraint(equalToConstant: 10),
            statusDot.heightAnchor.constraint(equalToConstant: 10),

            statusLabel.leadingAnchor.constraint(equalTo: statusDot.trailingAnchor, constant: 7),
            statusLabel.centerYAnchor.constraint(equalTo: statusDot.centerYAnchor),
            statusLabel.trailingAnchor.constraint(lessThanOrEqualTo: reloadButton.leadingAnchor, constant: -8),

            reloadButton.trailingAnchor.constraint(equalTo: header.trailingAnchor, constant: -10),
            reloadButton.centerYAnchor.constraint(equalTo: statusDot.centerYAnchor),
            reloadButton.widthAnchor.constraint(equalToConstant: 32),
            reloadButton.heightAnchor.constraint(equalToConstant: 32),

            tabControl.leadingAnchor.constraint(equalTo: header.leadingAnchor, constant: 12),
            tabControl.bottomAnchor.constraint(equalTo: header.bottomAnchor, constant: -8),
            tabControl.widthAnchor.constraint(equalToConstant: 170),

            keepSwitch.trailingAnchor.constraint(equalTo: header.trailingAnchor, constant: -10),
            keepSwitch.centerYAnchor.constraint(equalTo: tabControl.centerYAnchor),
            kl.trailingAnchor.constraint(equalTo: keepSwitch.leadingAnchor, constant: -2),
            kl.centerYAnchor.constraint(equalTo: tabControl.centerYAnchor),

            progress.topAnchor.constraint(equalTo: header.bottomAnchor),
            progress.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            progress.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            progress.heightAnchor.constraint(equalToConstant: 2),

            line.topAnchor.constraint(equalTo: header.bottomAnchor),
            line.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            line.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            line.heightAnchor.constraint(equalToConstant: 0.5),
        ]

        for (i, wv) in [wbWebView, xhxWebView].enumerated() {
            wv.translatesAutoresizingMaskIntoConstraints = false
            wv.navigationDelegate = self
            wv.uiDelegate = self
            wv.allowsBackForwardNavigationGestures = true
            wv.isHidden = i != 0
            view.addSubview(wv)
            constraints += [
                wv.topAnchor.constraint(equalTo: progress.bottomAnchor),
                wv.leadingAnchor.constraint(equalTo: view.leadingAnchor),
                wv.trailingAnchor.constraint(equalTo: view.trailingAnchor),
                wv.bottomAnchor.constraint(equalTo: view.bottomAnchor),
            ]
            let obs = wv.observe(\.estimatedProgress, options: [.new]) { [weak self] view, _ in
                guard let self, view === self.activeWebView else { return }
                let p = Float(view.estimatedProgress)
                if Thread.isMainThread {
                    self.progress.setProgress(p, animated: false)
                    self.progress.isHidden = p >= 1
                } else {
                    DispatchQueue.main.async {
                        self.progress.setProgress(p, animated: false)
                        self.progress.isHidden = p >= 1
                    }
                }
            }
            progressObs.append(obs)
        }
        NSLayoutConstraint.activate(constraints)
    }

    // MARK: - Storage & key

    private func prepareStorage() {
        let fm = FileManager.default
        docsDir = fm.urls(for: .documentDirectory, in: .userDomainMask).first!.path
        for sub in ["auths", "data", "xhx/auths", "xhx/data"] {
            try? fm.createDirectory(atPath: docsDir + "/" + sub, withIntermediateDirectories: true)
        }
        configPath = docsDir + "/config.json"
        // Go 网关里的相对路径（auths、./data、./xhx）都以 Documents 为根。
        chdir(docsDir)
    }

    private func apiKey() -> String {
        if let k = apiKeyCache { return k }
        var key = ""
        if let d = FileManager.default.contents(atPath: configPath),
           let o = (try? JSONSerialization.jsonObject(with: d)) as? [String: Any],
           let k = o["api_key"] as? String {
            key = k
        }
        apiKeyCache = key
        GatewayViewController.sharedAPIKey = key
        return key
    }

    private func injectAPIKey() {
        // WorkBuddy 面板存 localStorage['wb2api.key']，Raccoon 面板存 localStorage['xhx_key']；
        // 两个 WebView 各自注入，启动前自动填好，免去手输。
        let data = (try? JSONSerialization.data(withJSONObject: [apiKey()])) ?? Data("[\"\"]".utf8)
        var literal = String(data: data, encoding: .utf8) ?? "[\"\"]"
        literal.removeFirst()
        literal.removeLast()
        let js = "(function(){try{var k=\(literal);if(k){localStorage.setItem('wb2api.key',k);localStorage.setItem('xhx_key',k);}else{localStorage.removeItem('wb2api.key');localStorage.removeItem('xhx_key');}}catch(e){}})();"
        let script = WKUserScript(source: js, injectionTime: .atDocumentStart, forMainFrameOnly: true)
        for wv in [wbWebView, xhxWebView] {
            let uc = wv.configuration.userContentController
            uc.removeAllUserScripts()
            uc.addUserScript(script)
        }
    }

    // MARK: - Keep alive

    private func setupKeepAlive() {
        AudioKeepAlive.shared.onStateChange = { [weak self] _, message in
            guard let self, !message.isEmpty else { return }
            DispatchQueue.main.async {
                if !self.wbReady && !self.xhxReady && !self.polling {
                    self.setStatus(message, color: .systemOrange)
                }
            }
        }
        if keepSwitch.isOn { _ = AudioKeepAlive.shared.start() }
    }

    // MARK: - Gateway lifecycle

    private func setStatus(_ text: String, color: UIColor) {
        statusLabel.text = text
        statusDot.backgroundColor = color
    }

    private func refreshStatus() {
        if failed {
            if wbReady && xhxReady {
                failed = false
            } else {
                setStatus(wbReady ? "Raccoon 未就绪（点此重试）" : "网关启动超时（点此重试）", color: .systemRed)
                return
            }
        }
        if wbReady && xhxReady {
            setStatus("统一网关运行中 · :\(Gateway.gatewayPort)", color: .systemGreen)
        } else if wbReady {
            setStatus("WorkBuddy 就绪 · Raccoon 启动中…", color: .systemOrange)
        } else if xhxReady {
            setStatus("Raccoon 就绪 · WorkBuddy 启动中…", color: .systemOrange)
        } else {
            setStatus("网关启动中…", color: .systemOrange)
        }
    }

    private func bootGateway() {
        guard !started else { return }
        started = true
        setStatus("网关启动中…", color: .systemOrange)
        let cfg = configPath
        DispatchQueue.global(qos: .userInitiated).async {
            // 阻塞直到网关退出（正常情况下常驻整个 App 生命周期）。
            cfg.withCString { _ = WbStart(UnsafeMutablePointer(mutating: $0)) }
        }
        startPolling()
    }

    private func probe(_ urlString: String, requireOK: Bool = false, done: @escaping (Bool) -> Void) {
        let sc = URLSessionConfiguration.ephemeral
        sc.timeoutIntervalForRequest = 2
        sc.requestCachePolicy = .reloadIgnoringLocalCacheData
        let session = URLSession(configuration: sc)
        guard let url = URL(string: urlString) else { done(false); return }
        let req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalAndRemoteCacheData, timeoutInterval: 2)
        session.dataTask(with: req) { _, resp, err in
            if requireOK {
                let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
                done(err == nil && status == 200)
            } else {
                // WorkBuddy 的 /healthz 在无可用账号时会返回 503，收到任何 HTTP 响应都算监听成功。
                done(err == nil && resp != nil)
            }
            session.finishTasksAndInvalidate()
        }.resume()
    }

    private func startPolling() {
        if polling { return }
        polling = true
        failed = false
        pollCount = 0
        pollGateways()
    }

    /// 统一网关（:7890）依次探测 WorkBuddy（/healthz）与 Raccoon（/xhx/healthz），谁先就绪谁先可用。
    private func pollGateways() {
        pollCount += 1
        pollStep(workbuddy: true) { [weak self] in
            self?.pollStep(workbuddy: false) { [weak self] in
                self?.completePollCycle()
            }
        }
    }

    private func pollStep(workbuddy: Bool, _ done: @escaping () -> Void) {
        if workbuddy {
            if wbReady { done(); return }
            probe(Gateway.workbuddyBase + "/healthz") { [weak self] ok in
                DispatchQueue.main.async {
                    guard let self else { return }
                    if ok && !self.wbReady {
                        self.wbReady = true
                        self.apiKeyCache = nil
                        self.injectAPIKey()
                        self.failed = false
                        self.refreshStatus()
                        if !self.wbLoaded { self.loadTab(.workbuddy) }
                        if self.xhxReady && !self.xhxLoaded { self.loadTab(.xhx) }
                    }
                    done()
                }
            }
        } else {
            if xhxReady { done(); return }
            probe(Gateway.xhxBase + "/healthz", requireOK: true) { [weak self] ok in
                DispatchQueue.main.async {
                    guard let self else { return }
                    if ok && !self.xhxReady {
                        self.xhxReady = true
                        self.failed = false
                        self.refreshStatus()
                        if !self.xhxLoaded { self.loadTab(.xhx) }
                        if self.wbReady && !self.wbLoaded { self.loadTab(.workbuddy) }
                        self.startCaptchaWatcher()
                    }
                    done()
                }
            }
        }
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

    // MARK: - Navigation

    private func webView(for tab: GatewayTab) -> WKWebView {
        tab == .workbuddy ? wbWebView : xhxWebView
    }

    private func tabURL(_ tab: GatewayTab) -> URL? {
        // 统一面板壳（/panel/）以嵌入模式显示对应子面板；key 同时交给壳写入 localStorage。
        var comps = URLComponents(string: Gateway.workbuddyBase + "/panel/")
        var items = [
            URLQueryItem(name: "embed", value: "1"),
            URLQueryItem(name: "tab", value: tab == .workbuddy ? "wb" : "xhx"),
        ]
        let k = apiKey()
        if !k.isEmpty { items.append(URLQueryItem(name: "key", value: k)) }
        comps?.queryItems = items
        return comps?.url
    }

    private func loadTab(_ tab: GatewayTab) {
        let ready = tab == .workbuddy ? wbReady : xhxReady
        let wv = webView(for: tab)
        guard ready, let url = tabURL(tab) else { return }
        wv.stopLoading()
        if tab == .workbuddy { wbRetry = 0; wbLoaded = true } else { xhxRetry = 0; xhxLoaded = true }
        wv.load(URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    private func reloadActiveTab() {
        let tab = activeTab
        let ready = tab == .workbuddy ? wbReady : xhxReady
        guard ready else {
            startPolling()
            return
        }
        let wv = webView(for: tab)
        if let u = wv.url, Gateway.isLoopback(u.host) {
            wv.reload()
        } else {
            loadTab(tab)
        }
    }

    // MARK: - Raccoon 安全验证（App 辅助过阿里云滑块）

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
        guard xhxReady, captchaVC == nil, !captchaChecking,
              UIApplication.shared.applicationState == .active else { return }
        captchaChecking = true
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/pending")
        let k = apiKey()
        if !k.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: k)] }
        guard let url = comps?.url else { captchaChecking = false; return }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 2)
        req.timeoutInterval = 2
        URLSession.shared.dataTask(with: req) { [weak self] data, _, _ in
            var task: CaptchaViewController.Task?
            if let data,
               let o = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
               (o["pending"] as? Bool) == true,
               let id = o["id"] as? String,
               let page = o["page_url"] as? String,
               let script = o["script"] as? String,
               let pageURL = URL(string: page) {
                task = CaptchaViewController.Task(id: id, script: script, pageURL: pageURL)
            }
            DispatchQueue.main.async {
                guard let self else { return }
                self.captchaChecking = false
                guard let task, self.captchaVC == nil, UIApplication.shared.applicationState == .active else { return }
                let vc = CaptchaViewController(task: task)
                vc.modalPresentationStyle = .fullScreen
                vc.onFinish = { [weak self] _ in
                    self?.captchaVC = nil
                }
                self.captchaVC = vc
                self.present(vc, animated: true)
            }
        }.resume()
    }

    // MARK: - Actions

    @objc private func onForeground() {
        if !(wbReady && xhxReady) { startPolling() } else { startCaptchaWatcher() }
    }

    @objc private func onBackground() {
        stopCaptchaWatcher()
    }

    @objc private func onStatusTap() {
        if wbReady && xhxReady { reloadActiveTab() } else { startPolling() }
    }

    @objc private func onReload() { reloadActiveTab() }

    @objc private func onTabChange() {
        let tab = activeTab
        wbWebView.isHidden = tab != .workbuddy
        xhxWebView.isHidden = tab != .xhx
        let ready = tab == .workbuddy ? wbReady : xhxReady
        let loaded = tab == .workbuddy ? wbLoaded : xhxLoaded
        if ready {
            if !loaded { loadTab(tab) }
        } else {
            startPolling()
        }
    }

    @objc private func onKeepToggle() {
        let on = keepSwitch.isOn
        UserDefaults.standard.set(on, forKey: Gateway.keepAlivePref)
        AudioKeepAlive.shared.setEnabled(on)
        setStatus(on ? "音频保活已开启" : "音频保活已关闭", color: on ? .systemGreen : .systemOrange)
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.6) { [weak self] in
            self?.refreshStatus()
        }
    }

    /// 允许在面板 iframe 内加载的子框架域名：本机回环与阿里云验证码控件。
    private static func isAllowedSubframe(_ host: String?) -> Bool {
        guard let h = host?.lowercased() else { return false }
        if Gateway.isLoopback(host) { return true }
        return h.hasSuffix("alicdn.com") || h.hasSuffix("aliyuncs.com") ||
            h.hasSuffix("captcha-open.aliyun.com") || h.hasSuffix("captcha-open.alibaba.com")
    }

    // MARK: - WKNavigationDelegate

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        if webView === wbWebView { wbRetry = 0 } else if webView === xhxWebView { xhxRetry = 0 }
        if webView === activeWebView { progress.isHidden = true }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        let isWB = webView === wbWebView
        let tab: GatewayTab = isWB ? .workbuddy : .xhx
        let ready = isWB ? wbReady : xhxReady
        if webView === activeWebView { progress.isHidden = true }
        let ns = error as NSError
        // 主动 stopLoading / 被新导航替换：不是错误。
        if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }
        guard ready else { return }
        let retries = isWB ? wbRetry : xhxRetry
        if retries >= 6 { return }
        if isWB { wbRetry += 1 } else { xhxRetry += 1 }
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.5 + 0.3 * Double(retries + 1)) { [weak self] in
            self?.loadTab(tab)
        }
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        if webView === activeWebView { progress.isHidden = true }
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let url = navigationAction.request.url, let scheme = url.scheme?.lowercased() else {
            decisionHandler(.allow); return
        }
        let target = navigationAction.targetFrame

        switch scheme {
        case "http", "https":
            // 子框架（统一面板壳里的 iframe）：同源/回环放行，外链交给 Safari，
            // 避免 iframe 被导航到外部站点。
            if let f = target, !f.isMainFrame {
                // 面板内的阿里云验证码 iframe 等受信任子框架放行，其余外链交给 Safari。
                if Self.isAllowedSubframe(url.host) {
                    decisionHandler(.allow)
                } else {
                    UIApplication.shared.open(url)
                    decisionHandler(.cancel)
                }
                return
            }
            // targetFrame == nil：新窗口，放行后由 WKUIDelegate.createWebViewWith 统一处理。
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
            // 其它自定义 scheme（mailto:、tel:、第三方 App 等）交给系统。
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
            // Raccoon 授权页等外链交给 Safari：授权完成会回调 127.0.0.1 本地网关，面板轮询自动入池。
            UIApplication.shared.open(url)
        }
        return nil
    }

    // JS 弹窗：面板的 window.confirm/alert/prompt 在 WKWebView 里需要这些代理。
    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
        if dialogOpen { completionHandler(); return }
        dialogOpen = true
        let a = UIAlertController(title: message, message: nil, preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "好", style: .default) { [weak self] _ in
            self?.dialogOpen = false
            completionHandler()
        })
        present(a, animated: true)
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        if dialogOpen { completionHandler(false); return }
        dialogOpen = true
        let a = UIAlertController(title: message, message: nil, preferredStyle: .alert)
        a.addAction(UIAlertAction(title: "取消", style: .cancel) { [weak self] _ in
            self?.dialogOpen = false
            completionHandler(false)
        })
        a.addAction(UIAlertAction(title: "确定", style: .destructive) { [weak self] _ in
            self?.dialogOpen = false
            completionHandler(true)
        })
        present(a, animated: true)
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo,
                 completionHandler: @escaping (String?) -> Void) {
        if dialogOpen { completionHandler(nil); return }
        dialogOpen = true
        let a = UIAlertController(title: prompt, message: nil, preferredStyle: .alert)
        a.addTextField { $0.text = defaultText }
        a.addAction(UIAlertAction(title: "取消", style: .cancel) { [weak self] _ in
            self?.dialogOpen = false
            completionHandler(nil)
        })
        a.addAction(UIAlertAction(title: "确定", style: .default) { [weak self] _ in
            self?.dialogOpen = false
            completionHandler(a.textFields?.first?.text)
        })
        present(a, animated: true)
    }
}
