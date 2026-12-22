import SwiftUI
import UniformTypeIdentifiers
import UIKit
import CoreImage.CIFilterBuiltins

/// 原生 SwiftUI 面板（方案三第一步）：账号池总览，直接读两个网关的 /panel/api/overview。
/// 其余高级页面（配置、日志、模型等）可点右上角按钮切到完整网页面板。
struct NativePanelView: View {
    @ObservedObject var model: GatewayModel
    @StateObject private var dash = NativeDashboardModel()
    @State private var confirm: ConfirmAction?
    @State private var notice: String?
    @State private var section = 0
    @State private var showCockpitImporter = false
    @State private var promptAction: PromptAction?
    @State private var promptText = ""
    @State private var billsText: String?
    @State private var showBills = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                Picker("", selection: $section) {
                    Text("账号池").tag(0)
                    Text("模型").tag(1)
                    Text("用量").tag(2)
                    Text("日志").tag(3)
                    Text("配置").tag(4)
                    Text("添加").tag(5)
                    Text("积分").tag(6)
                    Text("任务").tag(7)
                    Text("请求").tag(8)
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
                case 5: addSection
                case 6: pointsSection
                case 7: tasksSection
                case 8: requestsSection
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
        .onChange(of: model.refreshTick) { _, _ in
            Task { await dash.refresh(tab: model.selectedTab, key: model.apiKey()) }
            if section != 0 { dash.loadSection(section, tab: model.selectedTab, key: model.apiKey()) }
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
        .fileImporter(isPresented: $showCockpitImporter, allowedContentTypes: [.json, .data], allowsMultipleSelection: false) { result in
            if case .success(let urls) = result, let url = urls.first {
                let ok = url.startAccessingSecurityScopedResource()
                let data = try? Data(contentsOf: url)
                if ok { url.stopAccessingSecurityScopedResource() }
                if let data {
                    Task { await dash.uploadCockpit(data: data, filename: url.lastPathComponent, key: model.apiKey()) }
                }
            }
        }
        .alert(promptAction?.title ?? "", isPresented: Binding(get: { promptAction != nil }, set: { if !$0 { promptAction = nil } }), presenting: promptAction) { p in
            TextField(p.placeholder, text: $promptText)
            Button("取消", role: .cancel) { promptAction = nil }
            Button("确定") {
                let uid = p.uid, kind = p.kind, text = promptText
                promptAction = nil
                Task { await dash.submitPrompt(kind: kind, uid: uid, text: text, key: model.apiKey()) }
            }
        }
        .sheet(isPresented: $showBills) {
            NavigationView {
                ScrollView {
                    Text(billsText ?? "加载失败").font(.caption.monospaced()).padding()
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                .navigationTitle("账单")
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("关闭") { showBills = false } } }
            }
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
                Button("刷新") { Task { await dash.refreshModels(tab: model.selectedTab, key: model.apiKey()) } }.font(.caption)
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
            if model.selectedTab == .workbuddy {
                Picker("", selection: $dash.usageHours) {
                    Text("1小时").tag(1)
                    Text("24小时").tag(24)
                    Text("7天").tag(168)
                    Text("30天").tag(720)
                }
                .pickerStyle(.segmented)
                .onChange(of: dash.usageHours) { _, h in
                    Task { await dash.fetchUsage(tab: .workbuddy, key: model.apiKey(), hours: h) }
                }
            }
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
                if model.selectedTab == .workbuddy {
                    Button("检查更新") { Task { await dash.checkUpdateWB(key: model.apiKey()) } }.font(.caption)
                }
                Button("重新加载") { Task { await dash.fetchConfig(tab: model.selectedTab, key: model.apiKey()) } }
                    .font(.caption)
            }
            if let u = dash.updateText, !u.isEmpty {
                Text(u).font(.caption2).foregroundStyle(.secondary)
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

    private var addSection: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("添加账号").font(.headline)
            if model.selectedTab == .workbuddy {
                TextField("API Key（ck_/pt_ 开头）", text: $dash.addKey)
                    .textFieldStyle(.roundedBorder).autocorrectionDisabled().textInputAutocapitalization(.never)
                TextField("UID（可选）", text: $dash.addUID).textFieldStyle(.roundedBorder)
                TextField("昵称（可选）", text: $dash.addNickname).textFieldStyle(.roundedBorder)
                Button("导入 API Key") { Task { await dash.addWorkBuddyKey(tab: model.selectedTab, key: model.apiKey()) } }
                    .buttonStyle(.borderedProminent).tint(Gateway.accent)
                Button("导入 Cockpit 文件") { showCockpitImporter = true }
                    .buttonStyle(.bordered)
                Divider()
                Text("浏览器授权登录").font(.subheadline.weight(.semibold))
                Picker("登录站点", selection: $dash.wbLoginRealm) {
                    Text("国内版").tag("cn")
                    Text("国际版").tag("global")
                }.pickerStyle(.segmented)
                Button("开始 OAuth 登录") { Task { await dash.startWBLogin(tab: model.selectedTab, key: model.apiKey()) } }
                    .buttonStyle(.bordered)
            } else {
                Picker("", selection: $dash.raccoonLoginMode) {
                    Text("导入").tag(0)
                    Text("授权").tag(1)
                    Text("扫码").tag(2)
                    Text("短信").tag(3)
                    Text("密码").tag(4)
                }
                .pickerStyle(.segmented)
                switch dash.raccoonLoginMode {
                case 0:
                    Text("粘贴账号 JSON / access_token / 授权回调链接").font(.caption).foregroundStyle(.secondary)
                    TextEditor(text: $dash.importContent)
                        .font(.caption.monospaced()).frame(minHeight: 120)
                        .padding(6).background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                        .autocorrectionDisabled().textInputAutocapitalization(.never)
                    Button("导入账号") { Task { await dash.importRaccoon(tab: model.selectedTab, key: model.apiKey()) } }
                        .buttonStyle(.borderedProminent).tint(Gateway.accent)
                case 1:
                    Text("浏览器授权登录").font(.subheadline.weight(.semibold))
                    Button("开始浏览器授权") { Task { await dash.startXHXLogin(tab: model.selectedTab, key: model.apiKey()) } }
                        .buttonStyle(.bordered)
                case 2:
                    Button("开始扫码登录") { Task { await dash.startXHXQR(tab: model.selectedTab, key: model.apiKey()) } }
                        .buttonStyle(.borderedProminent).tint(Gateway.accent)
                    if let c = dash.qrContent, !c.isEmpty {
                        if let img = qrImage(c) {
                            Image(uiImage: img).interpolation(.none).resizable().scaledToFit()
                                .frame(width: 200, height: 200)
                                .padding(6).background(Color.white, in: RoundedRectangle(cornerRadius: 10))
                        }
                        Text(c).font(.caption2.monospaced()).textSelection(.enabled)
                    }
                case 3:
                    TextField("手机号", text: $dash.smsPhone).textFieldStyle(.roundedBorder).keyboardType(.phonePad)
                    TextField("captcha_param（滑块票据，可手动粘贴）", text: $dash.smsCaptcha)
                        .textFieldStyle(.roundedBorder).autocorrectionDisabled().textInputAutocapitalization(.never)
                    HStack {
                        TextField("验证码", text: $dash.smsCode).textFieldStyle(.roundedBorder).keyboardType(.numberPad)
                        Button("发送") { Task { await dash.sendXHXSms(tab: model.selectedTab, key: model.apiKey()) } }
                            .buttonStyle(.bordered)
                    }
                    Button("验证码登录") { Task { await dash.verifyXHXSms(tab: model.selectedTab, key: model.apiKey()) } }
                        .buttonStyle(.borderedProminent).tint(Gateway.accent)
                default:
                    TextField("手机号", text: $dash.passwordPhone).textFieldStyle(.roundedBorder).keyboardType(.phonePad)
                    SecureField("密码", text: $dash.password).textFieldStyle(.roundedBorder)
                    Button("密码登录") { Task { await dash.loginXHXPassword(tab: model.selectedTab, key: model.apiKey()) } }
                        .buttonStyle(.borderedProminent).tint(Gateway.accent)
                }
            }
            if let st = dash.loginStatus, !st.isEmpty {
                Text(st).font(.caption).foregroundStyle(.secondary)
            }
            if let u = dash.loginURL, let url = URL(string: u) {
                Link("打开授权页面", destination: url).font(.caption)
            }
        }
    }

    private var pointsSection: some View {
        let list = dash.pointsAccounts(tab: model.selectedTab)
        return VStack(alignment: .leading, spacing: 8) {
            Text(model.selectedTab == .workbuddy ? "积分构成" : "积分体检").font(.headline)
            if list.isEmpty {
                Text("暂无数据").font(.footnote).foregroundStyle(.secondary)
            } else {
                ForEach(Array(list.enumerated()), id: \.offset) { _, a in
                    VStack(alignment: .leading, spacing: 4) {
                        HStack {
                            Text((a["nickname"] as? String) ?? (a["uid"] as? String) ?? "-").font(.subheadline.weight(.semibold))
                            Spacer()
                            if let r = a["remain"] as? NSNumber { Text("\(r.intValue) 分").font(.caption).foregroundStyle(.secondary) }
                        }
                        if let err = a["error"] as? String, !err.isEmpty {
                            Text(err).font(.caption2).foregroundStyle(.red)
                        } else if let packs = a["packages"] as? [[String: Any]] {
                            Text("\(packs.count) 个积分包").font(.caption2).foregroundStyle(.secondary)
                            ForEach(Array(packs.enumerated()), id: \.offset) { _, p in
                                HStack {
                                    Text((p["name"] as? String) ?? "积分包").font(.caption2).lineLimit(1)
                                    Spacer()
                                    Text("剩 \(p.int("remain")) / \(p.int("size"))").font(.caption2).foregroundStyle(.secondary)
                                }
                            }
                        } else {
                            Text("已获取积分体检数据").font(.caption2).foregroundStyle(.secondary)
                        }
                    }
                    .padding(10).frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                }
            }
        }
    }

    private func batchButton(_ title: String, _ path: String) -> some View {
        Button(title) {
            Task { await dash.batch(path, tab: model.selectedTab, key: model.apiKey()) }
        }
        .font(.caption.weight(.medium))
        .buttonStyle(.bordered)
    }

    private func taskSubtitle(_ t: [String: Any]) -> String {
        let cur = t.int("current")
        let target = t.int("target")
        let credit = (t["credit"] as? NSNumber)?.intValue ?? 0
        var s = "进度 \(cur)/\(target)"
        if credit > 0 { s += " · +\(credit) 积分" }
        return s
    }

    private var tasksSection: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Text("任务中心").font(.headline)
                Spacer()
                if model.selectedTab == .workbuddy {
                    Button("扫描全部") { Task { await dash.scanAllWB(key: model.apiKey()) } }.font(.caption)
                    Button("运行队列") { Task { await dash.runQueueWB(key: model.apiKey()) } }.font(.caption)
                }
                Button("刷新") { Task { await dash.fetchTasks(tab: model.selectedTab, key: model.apiKey()) } }
                    .font(.caption)
            }
            if model.selectedTab == .workbuddy {
                let rows = dash.tasksWB
                if rows.isEmpty {
                    Text("暂无任务数据").font(.footnote).foregroundStyle(.secondary)
                } else {
                    ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                        let uid = row["uid"] as? String ?? ""
                        VStack(alignment: .leading, spacing: 6) {
                            HStack {
                                Text((row["nickname"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? uid)
                                    .font(.subheadline.weight(.semibold))
                                Spacer()
                                Text("可领 \(row.int("claimable")) · 已领 \(row.int("claimed"))")
                                    .font(.caption2).foregroundStyle(.secondary)
                                Button("一键") { Task { await dash.autoWBTasks(uid: uid, key: model.apiKey()) } }
                                    .font(.caption2).buttonStyle(.bordered)
                            }
                            if let err = row["error"] as? String, !err.isEmpty {
                                Text(err).font(.caption2).foregroundStyle(.red)
                            }
                            if let tasks = row["tasks"] as? [[String: Any]] {
                                ForEach(Array(tasks.enumerated()), id: \.offset) { _, t in
                                    HStack(spacing: 6) {
                                        VStack(alignment: .leading, spacing: 1) {
                                            Text((t["title"] as? String) ?? (t["task_code"] as? String) ?? "-")
                                                .font(.caption.weight(.medium)).lineLimit(1)
                                            Text(taskSubtitle(t))
                                                .font(.caption2).foregroundStyle(.secondary)
                                        }
                                        Spacer()
                                        if (t["claimed"] as? Bool) == true {
                                            Text("已领").font(.caption2).foregroundStyle(.green)
                                        } else if (t["claimable"] as? Bool) == true {
                                            Button("领取") {
                                                Task { await dash.claimWBTask(uid: uid, code: t["task_code"] as? String ?? "", key: model.apiKey()) }
                                            }
                                            .font(.caption2).buttonStyle(.borderedProminent).tint(Gateway.accent)
                                        } else if (t["accept_status"] as? String) == "" {
                                            Button("接受") {
                                                Task { await dash.acceptWBTask(uid: uid, code: t["task_code"] as? String ?? "", key: model.apiKey()) }
                                            }
                                            .font(.caption2).buttonStyle(.bordered)
                                        }
                                    }
                                    .padding(.vertical, 3)
                                }
                            }
                        }
                        .padding(10).frame(maxWidth: .infinity, alignment: .leading)
                        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                    }
                }
            } else {
                let rows = dash.tasksXHX
                if rows.isEmpty {
                    Text("暂无任务数据").font(.footnote).foregroundStyle(.secondary)
                } else {
                    ForEach(Array(rows.enumerated()), id: \.offset) { _, row in
                        let uid = row["uid"] as? String ?? ""
                        VStack(alignment: .leading, spacing: 6) {
                            HStack {
                                Text((row["nickname"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? uid)
                                    .font(.subheadline.weight(.semibold))
                                Spacer()
                                Button("补领积分") {
                                    Task { await dash.claimXHXPoints(uid: uid, key: model.apiKey()) }
                                }
                                .font(.caption2).buttonStyle(.bordered)
                            }
                            if let err = row["error"] as? String, !err.isEmpty {
                                Text(err).font(.caption2).foregroundStyle(.red)
                            } else if let audit = row["audit"] as? [String: Any] {
                                if let tasks = audit["tasks"] as? [String: Any] {
                                    if let nu = tasks["new_user_task_states"] as? [[String: Any]], !nu.isEmpty {
                                        Text("新人任务：\(nu.count) 项").font(.caption2).foregroundStyle(.secondary)
                                        ForEach(Array(nu.enumerated()), id: \.offset) { _, t in
                                            Text("· \(t["key"] as? String ?? "-")：\(t["status"] as? String ?? "-")")
                                                .font(.caption2).foregroundStyle(.secondary)
                                        }
                                    }
                                    if let inv = tasks["invite"] as? [String: Any] {
                                        Text("邀请：已注册 \(inv.int("registered_invitee_count")) 人 · 剩余名额 \(inv.int("remaining_reward_invitees"))")
                                            .font(.caption2).foregroundStyle(.secondary)
                                    }
                                } else {
                                    Text("已获取积分体检数据").font(.caption2).foregroundStyle(.secondary)
                                }
                            }
                        }
                        .padding(10).frame(maxWidth: .infinity, alignment: .leading)
                        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 10))
                    }
                }
            }
        }
    }

    private func qrImage(_ text: String) -> UIImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(text.utf8)
        filter.correctionLevel = "M"
        guard let output = filter.outputImage else { return nil }
        let scaled = output.transformed(by: CGAffineTransform(scaleX: 8, y: 8))
        let ctx = CIContext()
        guard let cg = ctx.createCGImage(scaled, from: scaled.extent) else { return nil }
        return UIImage(cgImage: cg)
    }

    private var requestsSection: some View {
        let list = dash.requestLogs
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("请求记录").font(.headline)
                Spacer()
                Button("刷新") { Task { await dash.fetchRequests(tab: model.selectedTab, key: model.apiKey()) } }.font(.caption)
                Text("\(list.count) 条").font(.caption).foregroundStyle(.secondary)
            }
            if list.isEmpty {
                Text("暂无请求记录").font(.footnote).foregroundStyle(.secondary).padding(.vertical, 20)
            } else {
                ForEach(list) { item in
                    VStack(alignment: .leading, spacing: 3) {
                        HStack {
                            Text(item.model.isEmpty ? item.path : item.model).font(.caption.monospaced().weight(.medium)).lineLimit(1)
                            Spacer()
                            Text("\(item.status)").font(.caption2.weight(.semibold))
                                .foregroundStyle(item.status >= 200 && item.status < 400 ? .green : .red)
                        }
                        HStack(spacing: 8) {
                            Text(item.time).font(.caption2).foregroundStyle(.secondary)
                            Text("\(item.durationMs)ms").font(.caption2).foregroundStyle(.secondary)
                            if item.tokens > 0 { Text("\(item.tokens) tok").font(.caption2).foregroundStyle(.secondary) }
                        }
                    }
                    .padding(9).frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 9))
                }
            }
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
            HStack(spacing: 6) {
                batchButton("全部签到", "checkin_all")
                batchButton("全部余额", "balance_all")
                batchButton("全部保活", "keepalive_all")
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
        let cooling = a.bool("cooling") || a.bool("cooling_down") || !((a["cooldown_kind"] as? String) ?? "").isEmpty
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
                if model.selectedTab == .xhx {
                    actionButton("补绑", .bindDevice, uid: uid, disabled: disabled)
                    Button("优先级") { promptAction = PromptAction(uid: uid, kind: .priority); promptText = "100" }
                        .font(.caption.weight(.medium)).buttonStyle(.bordered)
                    Button("设密") { promptAction = PromptAction(uid: uid, kind: .setPassword); promptText = "" }
                        .font(.caption.weight(.medium)).buttonStyle(.bordered)
                    Button("账单") { Task { billsText = await dash.fetchBills(uid: uid, key: model.apiKey()); showBills = true } }
                        .font(.caption.weight(.medium)).buttonStyle(.bordered)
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
    @Published var addKey = ""
    @Published var addUID = ""
    @Published var addNickname = ""
    @Published var importContent = ""
    @Published var loginStatus: String?
    @Published var loginURL: String?
    @Published var packagesWB: [[String: Any]] = []
    @Published var pointsXHX: [[String: Any]] = []
    @Published var tasksWB: [[String: Any]] = []
    @Published var tasksXHX: [[String: Any]] = []
    @Published var raccoonLoginMode = 0
    @Published var smsPhone = ""
    @Published var smsCode = ""
    @Published var passwordPhone = ""
    @Published var password = ""
    @Published var qrContent: String?
    @Published var smsCaptcha = ""
    @Published var wbLoginRealm = "cn"
    @Published var updateText: String?
    @Published var usageHours = 24
    @Published var requestLogs: [RequestItem] = []
    private var loginTimer: Timer?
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
            if section == 6 { await fetchPoints(tab: tab, key: key) }
            if section == 7 { await fetchTasks(tab: tab, key: key) }
            if section == 8 { await fetchRequests(tab: tab, key: key) }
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
    func fetchUsage(tab: GatewayTab, key: String, hours: Int? = nil) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        var path = "/panel/api/usage"
        if tab == .workbuddy { path += "?hours=\(hours ?? usageHours)" }
        let obj = await getJSON(base + path, key: key)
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

    func pointsAccounts(tab: GatewayTab) -> [[String: Any]] {
        tab == .workbuddy ? packagesWB : pointsXHX
    }

    @MainActor
    func fetchPoints(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let path = tab == .workbuddy ? "/panel/api/packages" : "/panel/api/points"
        let obj = await getJSON(base + path, key: key)
        let arr = (obj["accounts"] as? [[String: Any]]) ?? []
        if tab == .workbuddy { packagesWB = arr } else { pointsXHX = arr }
        error = obj["error"] as? String
    }

    private func postJSON(_ urlString: String, key: String, body: [String: Any]?, timeout: TimeInterval = 30) async -> (Int, [String: Any]) {
        guard let url = URL(string: urlString) else { return (0, ["error": "invalid url"]) }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        if let body, let data = try? JSONSerialization.data(withJSONObject: body) { req.httpBody = data }
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
            return (code, obj)
        } catch {
            return (0, ["error": error.localizedDescription])
        }
    }

    @MainActor
    func addWorkBuddyKey(tab: GatewayTab, key: String) async {
        let body: [String: Any] = ["access_token": addKey.trimmingCharacters(in: .whitespacesAndNewlines),
                                   "uid": addUID.trimmingCharacters(in: .whitespacesAndNewlines),
                                   "nickname": addNickname.trimmingCharacters(in: .whitespacesAndNewlines)]
        let (code, obj) = await postJSON(Gateway.workbuddyBase + "/panel/api/accounts/add_apikey", key: key, body: body)
        if code == 200 { loginStatus = "API Key 导入成功"; addKey = ""; await refresh(tab: .workbuddy, key: key) }
        else { loginStatus = "导入失败：" + ((obj["error"] as? String) ?? "HTTP \(code)") }
    }

    @MainActor
    func importRaccoon(tab: GatewayTab, key: String) async {
        let (code, obj) = await postJSON(Gateway.xhxBase + "/panel/api/accounts/import", key: key,
                                         body: ["content": importContent], timeout: 60)
        if code == 200 { loginStatus = "账号导入成功"; importContent = ""; await refresh(tab: .xhx, key: key) }
        else { loginStatus = "导入失败：" + ((obj["error"] as? String) ?? "HTTP \(code)") }
    }

    @MainActor
    func startWBLogin(tab: GatewayTab, key: String) async {
        loginStatus = "正在发起登录…"
        let (code, obj) = await postJSON(Gateway.workbuddyBase + "/panel/api/login/start", key: key, body: ["realm": wbLoginRealm])
        guard code == 200, let url = obj["url"] as? String, let state = obj["state"] as? String else {
            loginStatus = "发起失败：" + ((obj["error"] as? String) ?? "HTTP \(code)"); return
        }
        loginURL = url
        loginStatus = "请在浏览器完成登录…"
        loginTimer?.invalidate()
        var tries = 0
        loginTimer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] t in
            guard let self else { return }
            tries += 1
            if tries > 90 { t.invalidate(); self.loginStatus = "登录超时"; return }
            Task {
                let (c, o) = await self.postJSON(Gateway.workbuddyBase + "/panel/api/login/poll?state=" + (state.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? state), key: key, body: nil, timeout: 10)
                if c == 200, (o["done"] as? Bool) == true {
                    t.invalidate(); self.loginStatus = "登录成功"; self.loginURL = nil
                    await self.refresh(tab: .workbuddy, key: key)
                } else if c == 200, let st = o["status"] as? String, !st.isEmpty {
                    self.loginStatus = st
                }
            }
        }
    }

    @MainActor
    func startXHXLogin(tab: GatewayTab, key: String) async {
        loginStatus = "正在发起浏览器授权…"
        let (code, obj) = await postJSON(Gateway.xhxBase + "/panel/api/login/device/start", key: key, body: [:])
        guard code == 200, let url = obj["url"] as? String, let id = obj["id"] as? String else {
            loginStatus = "发起失败：" + ((obj["error"] as? String) ?? "HTTP \(code)"); return
        }
        loginURL = url
        loginStatus = "请在浏览器完成授权…"
        loginTimer?.invalidate()
        var tries = 0
        loginTimer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] t in
            guard let self else { return }
            tries += 1
            if tries > 90 { t.invalidate(); self.loginStatus = "授权超时"; return }
            Task {
                let (c, o) = await self.getJSONAsync(Gateway.xhxBase + "/panel/api/login/device/poll?id=" + (id.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? id), key: key)
                if c == 200, (o["done"] as? Bool) == true {
                    t.invalidate(); self.loginStatus = "授权成功"; self.loginURL = nil
                    await self.refresh(tab: .xhx, key: key)
                } else if c == 200, let st = o["status"] as? String, !st.isEmpty {
                    self.loginStatus = st
                }
            }
        }
    }

    private func getJSONAsync(_ urlString: String, key: String) async -> (Int, [String: Any]) {
        guard let url = URL(string: urlString) else { return (0, [:]) }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 10)
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        do {
            let (data, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
            return (code, obj)
        } catch { return (0, ["error": error.localizedDescription]) }
    }

    @MainActor
    func batch(_ path: String, tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let (c, o) = await postJSON(base + "/panel/api/" + path, key: key, body: [:], timeout: 300)
        if c == 200 { await refresh(tab: tab, key: key) } else { error = o["error"] as? String ?? "批量操作失败" }
    }

    @MainActor
    func fetchTasks(tab: GatewayTab, key: String) async {
        if tab == .workbuddy {
            let obj = await getJSON(Gateway.workbuddyBase + "/panel/api/tasks/live?fresh=1", key: key)
            tasksWB = (obj["accounts"] as? [[String: Any]]) ?? []
            error = obj["error"] as? String
        } else {
            let obj = await getJSON(Gateway.xhxBase + "/panel/api/points", key: key)
            tasksXHX = (obj["accounts"] as? [[String: Any]]) ?? []
            error = obj["error"] as? String
        }
    }

    @MainActor
    func claimWBTask(uid: String, code: String, key: String) async {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let (c, o) = await postJSON(Gateway.workbuddyBase + "/panel/api/accounts/" + enc + "/tasks/claim", key: key,
                                    body: ["task_code": code], timeout: 60)
        if c == 200 { await fetchTasks(tab: .workbuddy, key: key) } else { error = o["error"] as? String ?? "领取失败" }
    }

    @MainActor
    func acceptWBTask(uid: String, code: String, key: String) async {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let (c, o) = await postJSON(Gateway.workbuddyBase + "/panel/api/accounts/" + enc + "/tasks/accept", key: key,
                                    body: ["task_codes": [code]], timeout: 30)
        if c == 200 { await fetchTasks(tab: .workbuddy, key: key) } else { error = o["error"] as? String ?? "接受失败" }
    }

    @MainActor
    func claimXHXPoints(uid: String, key: String) async {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/accounts/" + enc + "/points/claim", key: key,
                                    body: [:], timeout: 60)
        if c == 200 { await fetchTasks(tab: .xhx, key: key) } else { error = o["error"] as? String ?? "补领失败" }
    }

    @MainActor
    func startXHXQR(tab: GatewayTab, key: String) async {
        loginStatus = "正在获取二维码…"
        let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/login/qr/start", key: key, body: [:])
        guard c == 200, let id = o["id"] as? String else {
            loginStatus = "获取二维码失败：" + ((o["error"] as? String) ?? "HTTP \(c)"); return
        }
        qrContent = o["content"] as? String
        loginStatus = "请使用 App 扫码…"
        loginTimer?.invalidate()
        var tries = 0
        loginTimer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] t in
            guard let self else { return }
            tries += 1
            if tries > 90 { t.invalidate(); self.loginStatus = "扫码超时"; return }
            Task {
                let (code, obj) = await self.getJSONAsync(Gateway.xhxBase + "/panel/api/login/qr/poll?id=" + (id.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? id), key: key)
                if code == 200, (obj["done"] as? Bool) == true {
                    t.invalidate(); self.loginStatus = "扫码成功，已入池"; self.qrContent = nil
                    await self.refresh(tab: .xhx, key: key)
                } else if code == 200, let st = obj["status"] as? String {
                    self.loginStatus = st
                }
            }
        }
    }

    @MainActor
    func sendXHXSms(tab: GatewayTab, key: String) async {
        loginStatus = "正在发送验证码…"
        let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/login/sms/send", key: key,
                                    body: ["phone": smsPhone, "nation_code": "+86", "captcha_param": smsCaptcha], timeout: 30)
        loginStatus = c == 200 ? "验证码已发送" : "发送失败：" + ((o["error"] as? String) ?? "HTTP \(c)")
    }

    @MainActor
    func verifyXHXSms(tab: GatewayTab, key: String) async {
        loginStatus = "正在登录…"
        let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/login/sms/verify", key: key,
                                    body: ["phone": smsPhone, "nation_code": "+86", "code": smsCode], timeout: 60)
        if c == 200 { loginStatus = "登录成功"; await refresh(tab: .xhx, key: key) }
        else { loginStatus = "登录失败：" + ((o["error"] as? String) ?? "HTTP \(c)") }
    }

    @MainActor
    func loginXHXPassword(tab: GatewayTab, key: String) async {
        loginStatus = "正在登录…"
        let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/login/password", key: key,
                                    body: ["phone": passwordPhone, "nation_code": "+86", "password": password], timeout: 60)
        if c == 200 { loginStatus = "登录成功"; await refresh(tab: .xhx, key: key) }
        else { loginStatus = "登录失败：" + ((o["error"] as? String) ?? "HTTP \(c)") }
    }

    @MainActor
    func scanAllWB(key: String) async {
        let (c, o) = await postJSON(Gateway.workbuddyBase + "/panel/api/tasks/scan_all", key: key, body: [:], timeout: 120)
        error = c == 200 ? nil : (o["error"] as? String ?? "扫描失败")
        await fetchTasks(tab: .workbuddy, key: key)
    }

    @MainActor
    func runQueueWB(key: String) async {
        let (c, o) = await postJSON(Gateway.workbuddyBase + "/panel/api/tasks/run_queue", key: key, body: [:], timeout: 300)
        error = c == 200 ? nil : (o["error"] as? String ?? "队列执行失败")
        await fetchTasks(tab: .workbuddy, key: key)
    }

    @MainActor
    func autoWBTasks(uid: String, key: String) async {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let (c, o) = await postJSON(Gateway.workbuddyBase + "/panel/api/accounts/" + enc + "/tasks/auto_all", key: key, body: [:], timeout: 300)
        if c != 200 { error = o["error"] as? String ?? "自动任务失败" }
        await fetchTasks(tab: .workbuddy, key: key)
    }

    @MainActor
    func refreshModels(tab: GatewayTab, key: String) async {
        if tab == .workbuddy {
            let obj = await getJSON(Gateway.workbuddyBase + "/panel/api/models?refresh=1", key: key)
            if let arr = obj["models"] as? [[String: Any]] { models = arr; error = nil } else { error = obj["error"] as? String }
        } else {
            _ = await postJSON(Gateway.xhxBase + "/panel/api/models/refresh", key: key, body: [:], timeout: 60)
            await fetchModels(tab: .xhx, key: key)
        }
    }

    @MainActor
    func checkUpdateWB(key: String) async {
        let obj = await getJSON(Gateway.workbuddyBase + "/panel/api/update", key: key)
        if let msg = obj["message"] as? String, !msg.isEmpty { updateText = msg }
        else if let latest = obj["latest"] as? String, !latest.isEmpty { updateText = "最新版本：" + latest }
        else if let err = obj["error"] as? String { updateText = err }
        else { updateText = "当前已是最新版本" }
    }

    @MainActor
    func uploadCockpit(data: Data, filename: String, key: String) async {
        guard let url = URL(string: Gateway.workbuddyBase + "/panel/api/import/cockpit") else { return }
        let boundary = "----RaccoonBuddy" + UUID().uuidString
        var body = Data()
        body.append("--\(boundary)\r\n".data(using: .utf8)!)
        body.append("Content-Disposition: form-data; name=\"file\"; filename=\"\(filename)\"\r\n".data(using: .utf8)!)
        body.append("Content-Type: application/json\r\n\r\n".data(using: .utf8)!)
        body.append(data)
        body.append("\r\n--\(boundary)--\r\n".data(using: .utf8)!)
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)
        req.httpMethod = "POST"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        if !key.isEmpty { req.setValue("Bearer " + key, forHTTPHeaderField: "Authorization") }
        req.httpBody = body
        do {
            let (d, resp) = try await session.data(for: req)
            let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
            let obj = (try? JSONSerialization.jsonObject(with: d)) as? [String: Any] ?? [:]
            if code == 200 {
                loginStatus = "Cockpit 导入成功：" + "\(obj["imported"] ?? 0) 个账号"
                await refresh(tab: .workbuddy, key: key)
            } else {
                loginStatus = "导入失败：" + ((obj["error"] as? String) ?? "HTTP \(code)")
            }
        } catch { loginStatus = "导入失败：\(error.localizedDescription)" }
    }

    @MainActor
    func submitPrompt(kind: PromptKind, uid: String, text: String, key: String) async {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        if kind == .priority {
            let p = Int(text.trimmingCharacters(in: .whitespacesAndNewlines)) ?? 100
            let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/accounts/" + enc + "/priority", key: key, body: ["priority": p])
            if c != 200 { error = o["error"] as? String ?? "设置失败" }
        } else {
            let (c, o) = await postJSON(Gateway.xhxBase + "/panel/api/accounts/" + enc + "/set-password", key: key, body: ["password": text], timeout: 60)
            if c != 200 { error = o["error"] as? String ?? "设置失败" }
        }
        await refresh(tab: .xhx, key: key)
    }

    @MainActor
    func fetchBills(uid: String, key: String) async -> String {
        let enc = uid.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? uid
        let obj = await getJSON(Gateway.xhxBase + "/panel/api/accounts/" + enc + "/bills?limit=50", key: key)
        if let err = obj["error"] as? String { return err }
        if let data = try? JSONSerialization.data(withJSONObject: obj, options: [.prettyPrinted, .sortedKeys]),
           let s = String(data: data, encoding: .utf8) { return s }
        return "暂无账单"
    }

    @MainActor
    func fetchRequests(tab: GatewayTab, key: String) async {
        let base = tab == .workbuddy ? Gateway.workbuddyBase : Gateway.xhxBase
        let path = tab == .workbuddy ? "/panel/api/request_logs?limit=100" : "/panel/api/requests?limit=100"
        let obj = await getJSON(base + path, key: key)
        let arr = (obj["events"] as? [[String: Any]]) ?? (obj["requests"] as? [[String: Any]]) ?? []
        requestLogs = arr.map { e in
            RequestItem(time: String((e["time"] as? String ?? "").suffix(8).prefix(5)),
                        path: e["path"] as? String ?? "",
                        model: e["model"] as? String ?? "",
                        status: e.int("status"),
                        durationMs: e.int("duration_ms"),
                        tokens: e.int("total_tokens"))
        }
        error = obj["error"] as? String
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


enum PromptKind { case priority, setPassword }
struct PromptAction: Identifiable {
    let id = UUID()
    let uid: String
    let kind: PromptKind
    var title: String { kind == .priority ? "设置优先级（正整数）" : "设置登录密码" }
    var placeholder: String { kind == .priority ? "100" : "新密码" }
}

struct RequestItem: Identifiable {
    let id = UUID()
    let time: String
    let path: String
    let model: String
    let status: Int
    let durationMs: Int
    let tokens: Int
}

struct LogItem: Identifiable {
    let id = UUID()
    let time: String
    let text: String
}

enum AccountAction: String {
    case checkin, balance, pause, resume, disable, revive, remove
    case bindDevice = "bind-device"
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
