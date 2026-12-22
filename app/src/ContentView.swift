import SwiftUI

struct ContentView: View {
    @ObservedObject var model: GatewayModel

    var body: some View {
        VStack(spacing: 0) {
            header
            NativePanelView(model: model)
        }
        .background(Color(.systemBackground))
        .onAppear { model.onAppear() }
        .onChange(of: model.selectedTab) { _, tab in model.onTabChange(tab) }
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
