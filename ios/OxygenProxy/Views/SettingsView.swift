import SwiftUI
import UIKit

struct SettingsView: View {
    @EnvironmentObject var tunnelManager: TunnelManager
    @State private var showResetConfirm = false
    @State private var showAbout = false
    @State private var showResetToast = false

    var body: some View {
        NavigationView {
            ZStack {
                ScrollView {
                    VStack(alignment: .leading, spacing: 28) {
                        Text("Версия 1.0.0 (build 1)")
                            .font(OxyFont.mono(12))
                            .foregroundColor(OxyColor.textSecondary)

                        Button(action: { showResetConfirm = true }) {
                            HStack {
                                Image(systemName: "trash.fill")
                                    .font(.system(size: 14))
                                Text("Сбросить конфигурацию")
                            }
                            .font(OxyFont.body(14, weight: .bold))
                            .foregroundColor(.red)
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, 14)
                            .overlay(
                                RoundedRectangle(cornerRadius: 8)
                                    .stroke(Color.red, lineWidth: 1)
                            )
                        }
                        .disabled(tunnelManager.storedConfig == nil)

                        section(title: "О приложении") {
                            settingsRow("Политика конфиденциальности") {
                                open(AppConstants.privacyURL)
                            }
                            divider
                            settingsRow("Пользовательское соглашение") {
                                open(AppConstants.termsURL)
                            }
                            divider
                            settingsRow("Связаться с поддержкой") {
                                open(AppConstants.supportTelegram)
                            }
                        }
                    }
                    .padding(20)
                }
                .background(OxyColor.background.ignoresSafeArea())

                if showResetToast {
                    VStack {
                        Spacer()
                        Text("Конфигурация сброшена")
                            .font(OxyFont.mono(14))
                            .foregroundColor(.black)
                            .padding(.horizontal, 20)
                            .padding(.vertical, 12)
                            .background(Color.white)
                            .cornerRadius(8)
                            .padding(.bottom, 40)
                    }
                    .transition(.opacity)
                    .animation(.easeInOut(duration: 0.3), value: showResetToast)
                }
            }
            .navigationTitle("НАСТРОЙКИ")
        }
        .navigationViewStyle(.stack)
        .alert("Сбросить конфигурацию?", isPresented: $showResetConfirm) {
            Button("Отмена", role: .cancel) {}
            Button("Сбросить", role: .destructive) {
                Task {
                    await tunnelManager.resetConfiguration()
                    showResetToast = true
                    DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) {
                        showResetToast = false
                    }
                }
            }
        } message: {
            Text("Конфигурация и VPN-подключение будут удалены с этого устройства.")
        }
    }

    private func section<Content: View>(title: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(title.uppercased())
                .font(OxyFont.body(12, weight: .bold))
                .foregroundColor(OxyColor.textSecondary)

            VStack(spacing: 0) {
                content()
            }
            .oxyCard(padding: 0)
        }
    }

    private func settingsRow(_ title: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack {
                Text(title)
                    .font(OxyFont.body(15))
                    .foregroundColor(OxyColor.textPrimary)
                Spacer()
                Text("›")
                    .foregroundColor(OxyColor.textSecondary)
            }
            .padding(16)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    private var divider: some View {
        Rectangle()
            .fill(OxyColor.border)
            .frame(height: OxyMetrics.borderWidth)
    }

    private func open(_ urlString: String) {
        guard let url = URL(string: urlString) else { return }
        UIApplication.shared.open(url)
    }
}

#if DEBUG
struct SettingsView_Previews: PreviewProvider {
    static var previews: some View {
        SettingsView().environmentObject(TunnelManager())
    }
}
#endif
