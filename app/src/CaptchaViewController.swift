import UIKit
import WebKit
import Foundation

/// Raccoon「每日积分」安全验证（阿里云验证码 2.0 滑块）的人工过验证页面。
/// iOS 不能启动无头 Chrome，改由 App 内 WKWebView 打开官方工作台并注入验证码脚本，
/// 用户拖一次滑块，拿到的 captchaVerifyParam 回传给本地网关继续自动领取。
final class CaptchaViewController: UIViewController, WKNavigationDelegate, WKUIDelegate {
    struct Task {
        let id: String
        let script: String
        let pageURL: URL
    }

    var onFinish: ((Bool) -> Void)?

    private let task: Task
    private let webView: WKWebView = {
        let cfg = WKWebViewConfiguration()
        cfg.defaultWebpagePreferences.allowsContentJavaScript = true
        return WKWebView(frame: .zero, configuration: cfg)
    }()
    private let titleLabel = UILabel()
    private let statusLabel = UILabel()
    private let closeButton = UIButton(type: .system)
    private let progress = UIProgressView(progressViewStyle: .bar)

    private var pollTimer: Timer?
    private var injected = false
    private var submitting = false
    private var finished = false

    init(task: Task) {
        self.task = task
        super.init(nibName: nil, bundle: nil)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .systemBackground
        buildUI()
        loadPage()
    }

    override func viewDidDisappear(_ animated: Bool) {
        super.viewDidDisappear(animated)
        pollTimer?.invalidate()
        pollTimer = nil
    }

    private func buildUI() {
        let header = UIView()
        header.translatesAutoresizingMaskIntoConstraints = false
        header.backgroundColor = .secondarySystemBackground
        view.addSubview(header)

        closeButton.translatesAutoresizingMaskIntoConstraints = false
        closeButton.setTitle("取消", for: .normal)
        closeButton.addTarget(self, action: #selector(onCancel), for: .touchUpInside)
        header.addSubview(closeButton)

        titleLabel.translatesAutoresizingMaskIntoConstraints = false
        titleLabel.text = "Raccoon 安全验证"
        titleLabel.font = .systemFont(ofSize: 16, weight: .semibold)
        titleLabel.textAlignment = .center
        header.addSubview(titleLabel)

        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        statusLabel.text = "正在加载验证页面…"
        statusLabel.font = .systemFont(ofSize: 12)
        statusLabel.textColor = .secondaryLabel
        statusLabel.numberOfLines = 2
        statusLabel.textAlignment = .center
        view.addSubview(statusLabel)

        progress.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(progress)

        webView.translatesAutoresizingMaskIntoConstraints = false
        webView.navigationDelegate = self
        webView.uiDelegate = self
        view.addSubview(webView)

        let g = view.safeAreaLayoutGuide
        NSLayoutConstraint.activate([
            header.topAnchor.constraint(equalTo: g.topAnchor),
            header.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            header.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            header.heightAnchor.constraint(equalToConstant: 48),

            closeButton.leadingAnchor.constraint(equalTo: header.leadingAnchor, constant: 8),
            closeButton.centerYAnchor.constraint(equalTo: header.centerYAnchor),
            closeButton.widthAnchor.constraint(greaterThanOrEqualToConstant: 56),

            titleLabel.centerXAnchor.constraint(equalTo: header.centerXAnchor),
            titleLabel.centerYAnchor.constraint(equalTo: header.centerYAnchor),

            statusLabel.topAnchor.constraint(equalTo: header.bottomAnchor, constant: 6),
            statusLabel.leadingAnchor.constraint(equalTo: view.leadingAnchor, constant: 14),
            statusLabel.trailingAnchor.constraint(equalTo: view.trailingAnchor, constant: -14),

            progress.topAnchor.constraint(equalTo: statusLabel.bottomAnchor, constant: 6),
            progress.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            progress.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            progress.heightAnchor.constraint(equalToConstant: 2),

            webView.topAnchor.constraint(equalTo: progress.bottomAnchor),
            webView.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            webView.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            webView.bottomAnchor.constraint(equalTo: view.bottomAnchor),
        ])
    }

    private func loadPage() {
        injected = false
        submitting = false
        statusLabel.text = "正在加载验证页面…"
        webView.load(URLRequest(url: task.pageURL, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30))
    }

    private func setStatus(_ text: String) {
        statusLabel.text = text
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
        webView.evaluateJavaScript(js) { [weak self] result, error in
            guard let self, !self.finished, !self.submitting else { return }
            guard let dict = result as? [String: Any] else { return }
            let done = (dict["done"] as? Bool) ?? false
            if let notice = dict["notice"] as? String, !notice.isEmpty {
                self.setStatus(notice)
            }
            if done, let param = dict["param"] as? String, !param.isEmpty {
                self.submit(param)
            }
        }
    }

    private func submit(_ param: String) {
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/submit")
        let key = GatewayViewController.sharedAPIKey
        if !key.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: key)] }
        guard let url = comps?.url else { return }
        submitting = true
        pollTimer?.invalidate()
        pollTimer = nil
        setStatus("验证通过，正在提交并领取积分…")
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: ["id": task.id, "param": param])
        req.timeoutInterval = 15
        URLSession.shared.dataTask(with: req) { [weak self] data, resp, err in
            DispatchQueue.main.async {
                guard let self, !self.finished else { return }
                let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
                if err == nil, status == 200 {
                    self.setStatus("验证通过，积分领取中…")
                    DispatchQueue.main.asyncAfter(deadline: .now() + 0.8) { [weak self] in
                        self?.finish(ok: true)
                    }
                } else {
                    self.submitting = false
                    self.setStatus("提交失败，正在重试…")
                    DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) { [weak self] in
                        self?.loadPage()
                    }
                }
            }
        }.resume()
    }

    private func finish(ok: Bool) {
        guard !finished else { return }
        finished = true
        pollTimer?.invalidate()
        pollTimer = nil
        dismiss(animated: true) { [weak self] in self?.onFinish?(ok) }
    }

    @objc private func onCancel() {
        guard !finished else { return }
        finished = true
        pollTimer?.invalidate()
        pollTimer = nil
        var comps = URLComponents(string: Gateway.workbuddyBase + "/xhx/captcha/cancel")
        let key = GatewayViewController.sharedAPIKey
        if !key.isEmpty { comps?.queryItems = [URLQueryItem(name: "key", value: key)] }
        if let url = comps?.url {
            var req = URLRequest(url: url)
            req.httpMethod = "POST"
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONSerialization.data(withJSONObject: ["id": task.id])
            URLSession.shared.dataTask(with: req).resume()
        }
        dismiss(animated: true) { [weak self] in self?.onFinish?(false) }
    }

    // MARK: WKNavigationDelegate

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        progress.isHidden = true
        guard !injected else { return }
        injected = true
        webView.evaluateJavaScript(task.script) { [weak self] _, error in
            guard let self else { return }
            if let error {
                self.setStatus("验证码脚本注入失败：\(error.localizedDescription)")
                return
            }
            self.setStatus("点右下角橙色「点此开始安全验证」按钮，然后按住滑块拖到最右边")
            self.startPolling()
        }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        progress.isHidden = true
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }
        setStatus("页面加载失败：\(error.localizedDescription)")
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
