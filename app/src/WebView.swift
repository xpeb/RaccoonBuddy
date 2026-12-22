import SwiftUI
import WebKit

/// 把两个常驻 WKWebView 放进同一个 UIKit 容器；标签切换只改 isHidden，
/// 不销毁/重建视图，彻底避免 SwiftUI 重新挂载导致的闪屏。
struct DualWebView: UIViewRepresentable {
    let wbWebView: WKWebView
    let xhxWebView: WKWebView
    let selectedTab: GatewayTab

    final class Container: UIView {
        var wb: WKWebView?
        var xhx: WKWebView?
    }

    func makeUIView(context: Context) -> Container {
        let c = Container()
        c.backgroundColor = Gateway.panelBackgroundUIColor
        for wv in [wbWebView, xhxWebView] {
            wv.translatesAutoresizingMaskIntoConstraints = false
            c.addSubview(wv)
            NSLayoutConstraint.activate([
                wv.topAnchor.constraint(equalTo: c.topAnchor),
                wv.leadingAnchor.constraint(equalTo: c.leadingAnchor),
                wv.trailingAnchor.constraint(equalTo: c.trailingAnchor),
                wv.bottomAnchor.constraint(equalTo: c.bottomAnchor),
            ])
        }
        c.wb = wbWebView
        c.xhx = xhxWebView
        apply(c)
        return c
    }

    func updateUIView(_ uiView: Container, context: Context) {
        if uiView.wb !== wbWebView {
            uiView.wb?.removeFromSuperview()
            wbWebView.translatesAutoresizingMaskIntoConstraints = false
            uiView.addSubview(wbWebView)
            NSLayoutConstraint.activate([
                wbWebView.topAnchor.constraint(equalTo: uiView.topAnchor),
                wbWebView.leadingAnchor.constraint(equalTo: uiView.leadingAnchor),
                wbWebView.trailingAnchor.constraint(equalTo: uiView.trailingAnchor),
                wbWebView.bottomAnchor.constraint(equalTo: uiView.bottomAnchor),
            ])
            uiView.wb = wbWebView
        }
        if uiView.xhx !== xhxWebView {
            uiView.xhx?.removeFromSuperview()
            xhxWebView.translatesAutoresizingMaskIntoConstraints = false
            uiView.addSubview(xhxWebView)
            NSLayoutConstraint.activate([
                xhxWebView.topAnchor.constraint(equalTo: uiView.topAnchor),
                xhxWebView.leadingAnchor.constraint(equalTo: uiView.leadingAnchor),
                xhxWebView.trailingAnchor.constraint(equalTo: uiView.trailingAnchor),
                xhxWebView.bottomAnchor.constraint(equalTo: uiView.bottomAnchor),
            ])
            uiView.xhx = xhxWebView
        }
        apply(uiView)
    }

    private func apply(_ c: Container) {
        wbWebView.isHidden = selectedTab != .workbuddy
        xhxWebView.isHidden = selectedTab != .xhx
    }
}

/// 单 WebView 封装（安全验证页使用）。
struct WebView: UIViewRepresentable {
    let webView: WKWebView

    func makeUIView(context: Context) -> WKWebView { webView }
    func updateUIView(_ uiView: WKWebView, context: Context) {}
}
