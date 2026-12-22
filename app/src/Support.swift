import UIKit

/// 两个内嵌网关的常量与地址判断。
enum Gateway {
    /// 统一品牌蓝 #2563EB（与 RaccoonBuddy 图标、统一面板一致）。
    static let accent = UIColor(red: 37.0 / 255.0, green: 99.0 / 255.0, blue: 235.0 / 255.0, alpha: 1)

    /// 统一网关端口：WorkBuddy 在根路径，Raccoon挂在 /xhx/ 前缀下。
    static let gatewayPort: Int32 = 7890
    static let workbuddyPort: Int32 = gatewayPort
    static let xhxPort: Int32 = gatewayPort
    static let keepAlivePref = "wb.audioKeepAlive"

    static let workbuddyBase = "http://127.0.0.1:\(gatewayPort)"
    static let xhxBase = "http://127.0.0.1:\(gatewayPort)/xhx"

    static func isLoopback(_ host: String?) -> Bool {
        guard let h = host?.lowercased() else { return false }
        return h == "127.0.0.1" || h == "localhost" || h == "::1"
    }
}

enum GatewayTab: Int {
    case workbuddy = 0
    case xhx = 1
}
