import SwiftUI
import WebKit

/// 把已有的 WKWebView 实例嵌入 SwiftUI；实例由 GatewayModel / CaptchaController 持有。
struct WebView: UIViewRepresentable {
    let webView: WKWebView

    func makeUIView(context: Context) -> WKWebView { webView }
    func updateUIView(_ uiView: WKWebView, context: Context) {}
}
