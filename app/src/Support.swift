import SwiftUI
import UIKit

// Go 网关（libwb2api.a，c-archive）导出的 C 函数。
@_silgen_name("WbStart")
func WbStart(_ cfgPath: UnsafeMutablePointer<CChar>?) -> Int32

/// 统一网关常量与地址判断。
enum Gateway {
    /// 统一品牌蓝 #2563EB（与 RaccoonBuddy 图标、统一面板一致）。
    static let accent = Color(red: 37.0 / 255.0, green: 99.0 / 255.0, blue: 235.0 / 255.0)
    static let accentUIColor = UIColor(red: 37.0 / 255.0, green: 99.0 / 255.0, blue: 235.0 / 255.0, alpha: 1)
    /// 面板底色 #0c0e14：WebView 初始底色与面板一致，加载/切换时不会闪白或闪蓝。
    static let panelBackgroundUIColor = UIColor(red: 12.0 / 255.0, green: 14.0 / 255.0, blue: 20.0 / 255.0, alpha: 1)
    static let panelBackground = Color(red: 12.0 / 255.0, green: 14.0 / 255.0, blue: 20.0 / 255.0)
    static let headerBackground = Color(red: 20.0 / 255.0, green: 23.0 / 255.0, blue: 31.0 / 255.0)

    /// 统一网关端口：WorkBuddy 与 Raccoon 合并为单网关，共用 7890 端口。
    static let gatewayPort: Int32 = 7890
    static let keepAlivePref = "wb.audioKeepAlive"

    static let workbuddyBase = "http://127.0.0.1:\(gatewayPort)"
    static let xhxBase = "http://127.0.0.1:\(gatewayPort)/xhx"

    static func isLoopback(_ host: String?) -> Bool {
        guard let h = host?.lowercased() else { return false }
        return h == "127.0.0.1" || h == "localhost" || h == "::1"
    }

    /// 面板 iframe 内允许加载的子框架域名：本机回环与阿里云验证码控件。
    static func isAllowedSubframe(_ host: String?) -> Bool {
        guard let h = host?.lowercased() else { return false }
        if isLoopback(host) { return true }
        return h.hasSuffix("alicdn.com") || h.hasSuffix("aliyuncs.com") ||
            h.hasSuffix("captcha-open.aliyun.com") || h.hasSuffix("captcha-open.alibaba.com")
    }
}

enum GatewayTab: Int, CaseIterable, Identifiable {
    case workbuddy = 0
    case xhx = 1

    var id: Int { rawValue }
    var title: String { self == .workbuddy ? "WorkBuddy" : "Raccoon" }
    var tabParam: String { self == .workbuddy ? "wb" : "xhx" }
}
