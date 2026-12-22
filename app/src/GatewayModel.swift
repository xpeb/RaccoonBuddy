import SwiftUI
import WebKit
import UIKit
import Foundation

final class GatewayModel: NSObject, ObservableObject {
    @Published var selectedTab: GatewayTab = .workbuddy
    @Published var wbReady = false
    @Published var xhxReady = false
    @Published var statusText = "网关启动中…"
    @Published var statusColor: Color = .orange
    @Published var keepAlive: Bool
    @Published var captchaTask: CaptchaTask?
    @Published var refreshTick = 0

    private var docsDir = ""
    private var configPath = ""
    private var apiKeyCache: String?
    private var polling = false
    private var failed = false
    private var pollCount = 0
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
    }

    private func onXhxReady() {
        xhxReady = true
        failed = false
        refreshStatus()
        startCaptchaWatcher()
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

    func onTabChange(_ tab: GatewayTab) {
        if !(wbReady && xhxReady) { startPolling() }
    }

    func onStatusTap() {
        if wbReady && xhxReady {
            refreshTick += 1
        } else {
            startPolling()
        }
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

}
