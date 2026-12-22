import SwiftUI
import WebKit
import UIKit
import Foundation

struct CaptchaTask: Identifiable {
    let id = UUID()
    let taskID: String
    let pageURL: URL
    let script: String
}

final class CaptchaController: NSObject, ObservableObject, WKNavigationDelegate, WKUIDelegate {
    @Published var status = "正在加载验证页面…"

    let task: CaptchaTask
    let apiKey: String
    private let onFinish: (Bool) -> Void
    var webView: WKWebView!

    private var pollTimer: Timer?
    private var injected = false
    private var submitting = false
    private var finished = false

    init(task: CaptchaTask, apiKey: String, onFinish: @escaping (Bool) -> Void) {
        self.task = task
        self.apiKey = apiKey
        self.onFinish = onFinish
        super.init()
        let cfg = WKWebViewConfiguration()
        cfg.defaultWebpagePreferences.allowsContentJavaScript = true
        cfg.processPool = GatewayModel.processPool
        cfg.dataDetectorTypes = []
        webView = WKWebView(frame: .zero, configuration: cfg)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.allowsLinkPreview = false
        webView.allowsBackForwardNavigationGestures = false
    }

    deinit {
        pollTimer?.invalidate()
    }

    func start() {
        injected = false
        submitting = false
        status = "正在加载验证页面…"
        webView.load(URLRequest(url: task.pageURL, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    func stop() {
        pollTimer?.invalidate()
        pollTimer = nil
    }

    private func loadPage() {
        injected = false
        submitting = false
        status = "正在加载验证页面…"
        webView.load(URLRequest(url: task.pageURL, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    private func startPolling() {
        pollTimer?.invalidate()
        pollTimer = Timer.scheduledTimer(withTimeInterval: 0.4, repeats: true) { [weak self] _ in
            self?.poll()
        }
    }

    private func poll() {
        guard !finished, !submitting else { return }
        let js = """
        (() => {
            const done = window.__done === true;
            let slider = false;
            try {
                const el = document.getElementById('aliyunCaptcha-sliding-slider') || document.querySelector('.aliyunCaptcha-sliding-slider');
                if (el) { const r = el.getBoundingClientRect(); slider = r.width > 0 && r.height > 0; }
            } catch (e) {}
            const calls = window.__calls || 0;
            const err = done ? '' : String(window.__err || '');
            let notice = '';
            if (!done) {
                if (err) notice = '页面提示：' + err;
                else if (slider) notice = '滑块已弹出：请按住滑块手柄拖到最右边';
                else if (calls === 0) notice = '点右下角橙色「点此开始安全验证」按钮弹出滑块';
                else if (Date.now() - (window.__lastClickAt || 0) < 4000) notice = '正在弹出验证码…';
                else notice = '验证未完成：再点一次右下角橙色按钮重试';
            }
            return {done: done, notice: notice, param: done ? String(window.__param || '') : ''};
        })()
        """
        webView.evaluateJavaScript(js) { [weak self] result, _ in
            guard let self, !self.finished, !self.submitting else { return }
            guard let dict = result as? [String: Any] else { return }
            if let notice = dict["notice"] as? String, !notice.isEmpty {
                self.status = notice
            }
            if (dict["done"] as? Bool) == true,
               let param = dict["param"] as? String, !param.isEmpty {
                self.submit(param)
            }
        }
    }

    private func submit(_ param: String) {
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/submit")
        if !apiKey.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: apiKey)] }
        guard let url = comps?.url else { return }
        submitting = true
        pollTimer?.invalidate()
        pollTimer = nil
        status = "验证通过，正在提交并领取积分…"
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: ["id": task.taskID, "param": param])
        req.timeoutInterval = 15
        URLSession.shared.dataTask(with: req) { [weak self] _, resp, err in
            DispatchQueue.main.async {
                guard let self, !self.finished else { return }
                let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
                if err == nil, code == 200 {
                    self.status = "验证通过，积分领取中…"
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.8) { [weak self] in
                        self?.finish(true)
                    }
                } else {
                    self.submitting = false
                    self.status = "提交失败，正在重试…"
                    DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) { [weak self] in
                        self?.loadPage()
                    }
                }
            }
        }.resume()
    }

    func cancel() {
        guard !finished else { return }
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/cancel")
        if !apiKey.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: apiKey)] }
        if let url = comps?.url {
            var req = URLRequest(url: url)
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONSerialization.data(withJSONObject: ["id": task.taskID])
            URLSession.shared.dataTask(with: req).resume()
        }
        finish(false)
    }

    private func finish(_ ok: Bool) {
        guard !finished else { return }
        finished = true
        pollTimer?.invalidate()
        pollTimer = nil
        DispatchQueue.main.async { [weak self] in
            self?.onFinish(ok)
        }
    }

    // MARK: WKNavigationDelegate

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        guard !injected else { return }
        injected = true
        webView.evaluateJavaScript(task.script) { [weak self] _, error in
            guard let self else { return }
            if let error {
                self.status = "验证码脚本注入失败：\(error.localizedDescription)"
                return
            }
            self.status = "点右下角橙色「点此开始安全验证」按钮，然后按住滑块拖到最右边"
            self.startPolling()
        }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }
        status = "页面加载失败：\(error.localizedDescription)"
        DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { [weak self] in
            guard let self, !self.finished, !self.injected else { return }
            self.loadPage()
        }
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        decisionHandler(.allow)
    }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = navigationAction.request.url { webView.load(URLRequest(url: url)) }
        return nil
    }
}

struct CaptchaView: View {
    @StateObject private var controller: CaptchaController

    init(task: CaptchaTask, apiKey: String, onFinish: @escaping (Bool) -> Void) {
        _controller = StateObject(wrappedValue: CaptchaController(task: task, apiKey: apiKey, onFinish: onFinish))
    }

    var body: some View {
        VStack(spacing: 0) {
            ZStack {
                Text("Raccoon 安全验证")
                    .font(.headline)
                HStack {
                    Button("取消") { controller.cancel() }
                    Spacer()
                }
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 10)
            .background(Color(.secondarySystemBackground))
            Text(controller.status)
                .font(.system(size: 12))
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 14)
                .padding(.vertical, 6)
            WebView(webView: controller.webView)
        }
        .onAppear { controller.start() }
        .onDisappear { controller.stop() }
    }
}
