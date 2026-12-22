import SwiftUI

/// 原生 SwiftUI 面板（方案三第一步）：账号池总览，直接读两个网关的 /panel/api/overview。
/// 其余高级页面（配置、日志、模型等）可点右上角按钮切到完整网页面板。
struct NativePanelView: View {
    @ObservedObject var model: GatewayModel
    @StateObject private var dash = NativeDashboardModel()
    @State private var confirm: ConfirmAction?
    @State private var notice: String?
    @State private var section = 0

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                Picker("", selection: $section) {
                    Text("账号池").tag(0)
                    Text("模型").tag(1)
                    Text("用量").tag(2)
                    Text("日志").tag(3)
                    Text("配置").tag(4)
                }
                .pickerStyle(.segmented)
                if let err = dash.error {
                    Text(err)
                        .font(.footnote)
                        .foregroundStyle(.red)
                        .padding(.horizontal, 4)
                }
                switch section {
                case 1: modelsSection
                case 2: usageSection
                case 3: logsSection
                case 4: configSection
                default:
                    summary
                    accounts
                }
            }
            .padding(12)
        }
        .background(Color(.systemGroupedBackground))
        .refreshable { await dash.refresh(tab: model.selectedTab, key: model.apiKey()) }
        .onAppear { dash.start(tab: model.selectedTab, key: model.apiKey()) }
        .onDisappear { dash.stop() }
        .onChange(of: model.selectedTab) { _, tab in
            dash.start(tab: tab, key: model.apiKey())
            if section != 0 { dash.loadSection(section, tab: tab, key: model.apiKey()) }
        }
        .onChange(of: section) { _, sec in
            if sec != 0 { dash.loadSection(sec, tab: model.selectedTab, key: model.apiKey()) }
        }
        .confirmationDialog(confirm?.title ?? "", isPresented: Binding(
            get: { confirm != nil }, set: { if !$0 { confirm = nil } }), presenting: confirm) { c in
            Button(c.confirmTitle, role: .destructive) {
                let uid = c.uid, action = c.action
                confirm = nil
                Task { await run(action, uid: uid) }
            }
            Button("取消", role: .cancel) { confirm = nil }
        }
        .overlay(alignment: .bottom) {
            if let notice {
                Text(notice)
                    .font(.footnote.weight(.medium))
                    .padding(.horizontal, 14).padding(.vertical, 9)
                    .background(Color(.label).opacity(0.88), in: Capsule())
                    .foregroundStyle(Color(.systemBackground))
                    .padding(.bottom, 16)
                    .transition(.opacity)
            }
        }
    }

    private func run(_ action: AccountAction, uid: String) async {
        let msg = await dash.perform(action, uid: uid, tab: model.selectedTab, key: model.apiKey())
        notice = msg
        DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) {
            if notice == msg { notice = nil }
        }
    }

    private var modelsSection: some View {
        let list = dash.models
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("模型").font(.headline)
                Spacer()
                Text("\(list.count) 个模型").font(.caption).foregroundStyle(.secondary)
            }
            if list.isEmpty {
                Text("暂无模型数据").font(.footnote).foregroundStyle(.secondary).padding(.vertical, 20)
            } else {
                ForEach(Array(list.enumerated()), id: \.offset) { _, m in
                    VStack(alignment: .leading, spacing: 4) {
                        HStack {
                            Text((m["id"] as? String) ?? "-").font(.subheadline.monospaced().weight(.semibold)).lineLimit(1)
                            if (m["default"] as? Bool) == true { tag("默认") }
                            if (m["vision"] as? Bool) == true { tag("视觉") }
                            Spacer()
                        }
                        if let name = m["name"] as? String, !name.isEmpty, name != (m["id"] as? String) {
                            Text(name).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                        }
                        HStack(spacing: 10) {
                            if let ctx = m["context_length"] as? NSNumber {
                                Text("上下文 \(ctx.intValue)").font(.caption2).foregroundStyle(.secondary)
                            }
                            if let credits = m["credits"] as? String, !credits.isEmpty {
                                Text(credits).font(.caption2).foregroundStyle(.secondary)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(10)
                    .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                }
            }
        }
    }

    private var usageSection: some View {
        let t = dash.usageTotals(tab: model.selectedTab)
        let models = dash.usageModels(tab: model.selectedTab)
        return VStack(alignment: .leading, spacing: 10) {
            LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 8) {
                usageCard("请求数", t["requests"])
                usageCard("Token 总量", t["total_tokens"])
                usageCard("失败数", t["failures"] ?? t["errors"])
                usageCard("积分消耗", t["credits"])
            }
            Text("按模型").font(.headline)
            if models.isEmpty {
                Text("暂无用量数据").font(.footnote).foregroundStyle(.secondary)
            } else {
                ForEach(Array(models.enumerated()), id: \.offset) { _, m in
                    HStack {
                        Text((m["model"] as? String) ?? (m["id"] as? String) ?? "-")
                            .font(.caption.monospaced()).lineLimit(1)
                        Spacer()
                        Text("请求 \(m.int("requests")) · Token \(m.int("total_tokens"))")
                            .font(.caption2).foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 3)
                }
            }
        }
    }

    private func usageCard(_ title: String, _ value: Any?) -> some View {
        let text: String = {
            if let n = value as? NSNumber { return n.stringValue }
            if let s = value as? String { return s }
            return "—"
        }()
        return VStack(alignment: .leading, spacing: 2) {
            Text(text).font(.title3.weight(.semibold)).lineLimit(1).minimumScaleFactor(0.7)
            Text(title).font(.caption2).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(10)
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
    }

    private var configSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("配置").font(.headline)
                Spacer()
                Button("重新加载") { Task { await dash.fetchConfig(tab: model.selectedTab, key: model.apiKey()) } }
                    .font(.caption)
            }
            if let path = dash.configPath, !path.isEmpty {
                Text(path).font(.caption2.monospaced()).foregroundStyle(.secondary).lineLimit(1)
            }
            TextEditor(text: Binding(get: { dash.configText }, set: { dash.configText = $0 }))
                .font(.caption.monospaced())
                .frame(minHeight: 360)
                .padding(6)
                .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                .autocorrectionDisabled()
                .textInputAutocapitalization(.never)
            Button {
                Task {
                    let msg = await dash.saveConfig(tab: model.selectedTab, key: model.apiKey())
                    notice = msg
                    DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) { notice = nil }
                }
            } label: {
                Text("保存配置").frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent)
            .tint(Gateway.accent)
        }
    }

    private var logsSection: some View {
        let list = dash.logs
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("运行日志").font(.headline)
                Spacer()
                Text("\(list.count) 条").font(.caption).foregroundStyle(.secondary)
            }
            if list.isEmpty {
                Text("暂无日志").font(.footnote).foregroundStyle(.secondary).padding(.vertical, 20)
            } else {
                ForEach(list) { item in
                    HStack(alignment: .top, spacing: 8) {
                        Text(item.time).font(.caption2.monospaced()).foregroundStyle(.secondary)
                        Text(item.text).font(.caption.monospaced()).foregroundStyle(.primary)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .padding(.vertical, 2)
                }
            }
        }
    }

    private var summary: some View {
        let d = dash.current(tab: model.selectedTab)
        let stats: [(String, String, Color)] = model.selectedTab == .workbuddy
            ? [("账号总数", d.str("total"), .primary), ("可用", d.str("healthy"), .green),
               ("冷却中", d.str("cooling"), .orange), ("已禁用", d.str("disabled"), .red),
               ("已暂停", d.str("paused"), .orange), ("粘性会话", d.str("sticky_sessions"), .primary)]
            : [("账号总数", d.str("counts.total"), .primary), ("可用", d.str("counts.healthy"), .green),
               ("冷却中", d.str("counts.cooling"), .orange), ("已禁用", d.str("counts.disabled"), .red),
               ("已暂停", d.str("counts.paused"), .orange), ("粘性会话", d.str("session.bindings"), .primary)]
        return LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible()), GridItem(.flexible())], spacing: 8) {
            ForEach(Array(stats.enumerated()), id: \.offset) { _, item in
                VStack(alignment: .leading, spacing: 2) {
                    Text(item.1).font(.title3.weight(.semibold)).foregroundStyle(item.2)
                    Text(item.0).font(.caption2).foregroundStyle(.secondary)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(10)
                .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
            }
        }
    }

    private var accounts: some View {
        let list = dash.accounts(tab: model.selectedTab)
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("账号池").font(.headline)
                Spacer()
                Text("\(list.count) 个账号").font(.caption).foregroundStyle(.secondary)
            }
            if list.isEmpty {
                Text("暂无账号").font(.footnote).foregroundStyle(.secondary).padding(.vertical, 20)
            } else {
                ForEach(Array(list.enumerated()), id: \.offset) { _, a in
                    accountCard(a)
                }
            }
        }
    }

    private func accountCard(_ a: [String: Any]) -> some View {
        let name = (a["nickname"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? (a["uid"] as? String) ?? "未命名"
        let uid = a["uid"] as? String ?? ""
        let credits = a.int("credits")
        let total = a.int("credits_total")
        let disabled = a.bool("disabled")
        let paused = a.bool("paused")
        let cooling = a.bool("cooling") || a.bool("cooling_down")
        let statusText = disabled ? "已禁用" : (cooling ? "冷却中" : (paused ? "已暂停" : "可用"))
        let statusColor: Color = disabled ? .red : (cooling ? .orange : (paused ? .orange : .green))
        return VStack(alignment: .leading, spacing: 6) {
            HStack {
                Text(name).font(.subheadline.weight(.semibold)).lineLimit(1)
                if a.bool("enterprise") { tag("企业版") }
                if a.bool("api_key") { tag("API Key") }
                Spacer()
                Text(statusText).font(.caption2.weight(.medium)).foregroundStyle(statusColor)
            }
            Text(uid).font(.caption2.monospaced()).foregroundStyle(.secondary).lineLimit(1)
            HStack(spacing: 10) {
                Text("积分 \(credits)" + (total > 0 ? " / \(total)" : ""))
                    .font(.caption).foregroundStyle(.secondary)
                Spacer()
                Text("成功 \(a.int("success_count") > 0 ? a.int("success_count") : a.int("success"))")
                    .font(.caption).foregroundStyle(.secondary)
                Text("失败 \(a.int("err_total") > 0 ? a.int("err_total") : a.int("fail"))")
                    .font(.caption).foregroundStyle(.secondary)
            }
            HStack(spacing: 6) {
                if !a.bool("api_key") {
                    actionButton("签到", .checkin, uid: uid, disabled: disabled)
                }
                actionButton("余额", .balance, uid: uid, disabled: disabled)
                if paused {
                    actionButton("恢复", .resume, uid: uid, disabled: disabled)
                } else {
                    actionButton("暂停", .pause, uid: uid, disabled: disabled)
                }
                if disabled || cooling {
                    actionButton("解冻", .revive, uid: uid, disabled: false)
                } else {
                    actionButton("禁用", .disable, uid: uid, disabled: false, destructive: true)
                }
                Spacer(minLength: 0)
                actionButton("移除", .remove, uid: uid, disabled: false, destructive: true)
            }
        }
        .padding(12)
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 12))
    }

    @ViewBuilder
    private func actionButton(_ title: String, _ action: AccountAction, uid: String,
                              disabled: Bool, destructive: Bool = false) -> some View {
        Button {
            if action == .remove || action == .disable {
                confirm = ConfirmAction(uid: uid, action: action)
            } else {
                Task { await run(action, uid: uid) }
            }
        } label: {
            Text(title)
                .font(.caption.weight(.medium))
                .padding(.horizontal, 9).padding(.vertical, 5)
                .background(Color(.tertiarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 7))
                .foregroundStyle(destructive ? .red : .primary)
        }
        .buttonStyle(.plain)
        .disabled(disabled)
        .opacity(disabled ? 0.45 : 1)
    }

    private func tag(_ s: String) -> some View {
        Text(s).font(.system(size: 10, weight: .medium))
            .padding(.horizontal, 5).padding(.vertical, 1)
            .background(Color.blue.opacity(0.12), in: RoundedRectangle(cornerRadius: 4))
            .foregroundStyle(.blue)
    }
}

final class NativeDashboardModel: ObservableObject {
    @Published var wbData: [String: Any] = [:]
    @Published var xhxData: [String: Any] = [:]
    @Published var models: [[String: Any]] = []
    @Published var logs: [LogItem] = []
    @Published var usageWB: [String: Any] = [:]
    @Published var usageXHX: [String: Any] = [:]
    @Published var configText = ""
    @Published var configPath: String?
    @Published var error: String?

    private var timer: Timer?
    private var tab: GatewayTab = .workbuddy
    private var key = ""
    let session: URLSession = {
        let c = URLSessionConfiguration.ephemeral
        c.timeoutIntervalForRequest = 5
        return URLSession(configuration: c)
    }()

    func current(tab: GatewayTab) -> NSDict {
        NSDict(tab == .workbuddy ? wbData : xhxData)
    }

    func accounts(tab: GatewayTab) -> [[String: Any]] {
        let d = tab == .workbuddy ? wbData : xhxData
        return (d["accounts"] as? [[String: Any]]) ?? []
    }

    func loadSection(_ section: Int, tab: GatewayTab, key: String) {
        Task {
            if section == 1 { await fetchModels(tab: tab, key: key) }
            if section == 2 { await fetchUsage(tab: tab, key: key) }
            if section == 3 { await fetchLogs(tab: tab, key: key) }
            if section == 4 { await fetchConfig(tab: tab, key: key) }
        }
    }

    @MainActor
    func fetchModels(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let obj = await getJSON(base + "/panel/api/models", key: key)
        if let arr = obj["models"] as? [[String: Any]] {
            models = arr
            error = nil
        } else if let e = obj["error"] as? String {
            error = e
        }
    }

    @MainActor
    func fetchUsage(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let obj = await getJSON(base + "/panel/api/usage", key: key)
        if tab == .workbuddy { usageWB = obj } else { usageXHX = obj }
        error = obj["error"] as? String
    }

    func usageTotals(tab: GatewayTab) -> [String: Any] {
        if tab == .workbuddy {
            return (usageWB["totals"] as? [String: Any]) ?? [:]
        }
        return (usageXHX["lifetime"] as? [String: Any]) ?? [:]
    }

    func usageModels(tab: GatewayTab) -> [[String: Any]] {
        if tab == .workbuddy {
            let raw = (usageWB["by_model"] as? [[String: Any]]) ?? []
            return raw.map { item in
                var m: [String: Any] = ["model": item["key"] ?? item["name"] ?? "-"]
                if let agg = item["agg"] as? [String: Any] {
                    m["requests"] = agg["requests"]
                    m["total_tokens"] = agg["total_tokens"]
                }
                return m
            }
        }
        return (usageXHX["models"] as? [[String: Any]]) ?? []
    }

    @MainActor
    func fetchConfig(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let obj = await getJSON(base + "/panel/api/config", key: key)
        if let err = obj["error"] as? String { error = err; return }
        configPath = obj["path"] as? String
        if let cfg = obj["config"] {
            if let data = try? JSONSerialization.data(withJSONObject: cfg, options: [.prettyPrinted, .sortedKeys]),
               let text = String(data: data, encoding: .utf8) {
                configText = text
            }
        }
        error = nil
    }

    @MainActor
    func saveConfig(tab: GatewayTab, key: String) async -> String {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        guard let url = URL(string: base + "/panel/api/config") else { return "保存失败：无效地址" }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 15)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        req.httpBody = configText.data(using: .utf8)
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
            if code == 200 {
                let restart = (obj["restart_required"] as? [Any])?.count ?? 0
                return restart > 0 ? "配置已保存（\(restart) 项需重启生效）" : "配置已保存"
            }
            return "保存失败：" + ((obj["error"] as? String) ?? "HTTP \(code)")
        } catch {
            return "保存失败：\(error.localizedDescription)"
        }
    }

    @MainActor
    func fetchLogs(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let obj = await getJSON(base + "/panel/api/logs", key: key)
        var out: [LogItem] = []
        if let entries = obj["entries"] as? [[String: Any]] {
            for e in entries.reversed() {
                out.append(LogItem(time: String((e["ts"] as? String ?? "").suffix(8).prefix(5)),
                                   text: e["text"] as? String ?? ""))
            }
        } else if let lines = obj["lines"] as? [[String: Any]] {
            for e in lines {
                out.append(LogItem(time: e["time"] as? String ?? "", text: e["text"] as? String ?? ""))
            }
        }
        logs = out
        error = nil
    }

    private func getJSON(_ urlString: String, key: String) async -> [String: Any] {
        guard let url = URL(string: urlString) else { return [:] }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 10)
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            guard code == 200 else { return ["error": "HTTP \(code)"] }
            return (try JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
        } catch {
            return ["error": error.localizedDescription]
        }
    }

    func start(tab: GatewayTab, key: String) {
        self.tab = tab
        self.key = key
        stop()
        Task { await refresh(tab: tab, key: key) }
        timer = Timer.scheduledTimer(withTimeInterval: 5, repeats: true) { [weak self] _ in
            guard let self else { return }
            Task { await self.refresh(tab: self.tab, key: self.key) }
        }
    }

    func stop() {
        timer?.invalidate()
        timer = nil
    }

    @MainActor
    func refresh(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase + "/panel/api/overview" : Gateway.xhxBase + "/panel/api/overview"
        guard let url = URL(string: base) else { return }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 5)
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            guard code == 200 else { throw NSError(domain: "panel", code: code) }
            let obj = (try JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
            if tab == .workbuddy { wbData = obj } else { xhxData = obj }
            error = nil
        } catch {
            self.error = "刷新失败：\(error.localizedDescription)"
        }
    }
}

/// 字典读取辅助（支持 "counts.total" 这类点路径）。
struct NSDict {
    let d: [String: Any]
    init(_ d: [String: Any]) { self.d = d }
    private func value(_ path: String) -> Any? {
        var cur: Any? = d
        for part in path.split(separator: ".") {
            guard let m = cur as? [String: Any] else { return nil }
            cur = m[String(part)]
        }
        return cur
    }
    func str(_ path: String) -> String {
        if let n = value(path) as? NSNumber { return n.stringValue }
        return (value(path) as? String) ?? "—"
    }
}

extension Dictionary where Key == String, Value == Any {
    func int(_ key: String) -> Int {
        if let n = self[key] as? NSNumber { return n.intValue }
        if let s = self[key] as? String { return Int(s) ?? 0 }
        return 0
    }
    func bool(_ key: String) -> Bool {
        if let n = self[key] as? NSNumber { return n.boolValue }
        if let s = self[key] as? String { return s == "true" || s == "1" }
        return false
    }
}


struct LogItem: Identifiable {
    let id = UUID()
    let time: String
    let text: String
}

enum AccountAction: String {
    case checkin, balance, pause, resume, disable, revive, remove
}

struct ConfirmAction: Identifiable {
    let id = UUID()
    let uid: String
    let action: AccountAction
    var title: String {
        action == .remove ? "确认移除该账号？将删除本地凭证，不可恢复。" : "确认禁用该账号？"
    }
    var confirmTitle: String { action == .remove ? "移除" : "禁用" }
}

extension NativeDashboardModel {
    @MainActor
    func perform(_ action: AccountAction, uid: String, tab: GatewayTab, key: String) async -> String {
        let encoded = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        guard let url = URL(string: base + "/panel/api/accounts/" + encoded + "/" + action.rawValue) else {
            return "操作失败：无效地址"
        }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
            if code == 200 {
                await refresh(tab: tab, key: key)
                return (obj["message"] as? String) ?? "操作成功"
            }
            return "操作失败：" + ((obj["error"] as? String) ?? "HTTP \(code)")
        } catch {
            return "操作失败：\(error.localizedDescription)"
        }
    }
}
