import SwiftUI

struct ContentView: View {
    @ObservedObject var model: GatewayModel
    @State private var dialogText = ""
    @State private var showWeb = false

    var body: some View {
        VStack(spacing: 0) {
            header
            if showWeb {
                WebView(webView: model.webView)
            } else {
                NativePanelView(model: model)
            }
        }
        .background(Color(.systemBackground))
        .onAppear { model.onAppear() }
        .onChange(of: model.selectedTab) { _, tab in model.onTabChange(tab) }
        .onChange(of: showWeb) { _, on in model.setWebMode(on) }
        .onChange(of: model.dialog?.id) { _, _ in dialogText = model.dialog?.defaultText ?? "" }
        .alert(model.dialogTitle,
               isPresented: Binding(get: { model.dialog != nil }, set: { if !$0 { model.resolveDialog(nil) } }),
               presenting: model.dialog) { dialog in
            if dialog.kind == .prompt {
                TextField("", text: $dialogText)
            }
            Button("取消", role: .cancel) { model.resolveDialog(nil) }
            Button("确定") {
                model.resolveDialog(dialog.kind == .prompt ? dialogText : (dialog.kind == .confirm ? "ok" : ""))
            }
        } message: { dialog in
            Text(dialog.message)
        }
        .fullScreenCover(item: $model.captchaTask) { task in
            CaptchaView(task: task, apiKey: model.apiKey(), onFinish: { _ in model.captchaTask = nil })
        }
    }

    private var header: some View {
        VStack(spacing: 8) {
            HStack(spacing: 7) {
                Circle().fill(model.statusColor).frame(width: 10, height: 10)
                Text(model.statusText)
                    .font(.system(size: 12, weight: .semibold, design: .monospaced))
                    .lineLimit(1)
                    .onTapGesture { model.onStatusTap() }
                Spacer(minLength: 8)
                Text("音频保活")
                    .font(.system(size: 12, weight: .medium))
                    .foregroundStyle(.secondary)
                Toggle("", isOn: Binding(get: { model.keepAlive }, set: { model.setKeepAlive($0) }))
                    .labelsHidden()
                    .tint(Gateway.accent)
                Button {
                    showWeb.toggle()
                } label: {
                    Image(systemName: showWeb ? "list.bullet.rectangle" : "globe")
                        .font(.system(size: 15, weight: .semibold))
                        .frame(width: 32, height: 32)
                }
                .buttonStyle(.plain)
                .accessibilityLabel(showWeb ? "切换到原生面板" : "打开完整网页面板")
            }
            Picker("", selection: $model.selectedTab) {
                ForEach(GatewayTab.allCases) { tab in
                    Text(tab.title).tag(tab)
                }
            }
            .pickerStyle(.segmented)
            .tint(Gateway.accent)
        }
        .padding(.horizontal, 12)
        .padding(.top, 6)
        .padding(.bottom, 8)
        .background(Color(.systemBackground))
    }
}
