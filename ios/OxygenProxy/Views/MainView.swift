import SwiftUI

struct MainView: View {
    @EnvironmentObject var tunnelManager: TunnelManager
    @State private var showAddConfig = false
    @State private var hintPulse = false

    private var isToggleOn: Bool {
        tunnelManager.isConnected || tunnelManager.isBusy
    }

    var body: some View {
        VStack(spacing: 0) {
            header
            Spacer()
            content
            Spacer()
            Spacer()
        }
        .background(OxyColor.background.ignoresSafeArea())
        .sheet(isPresented: $showAddConfig) {
            AddConfigView()
                .environmentObject(tunnelManager)
        }
        .alert("Ошибка", isPresented: Binding(
            get: { tunnelManager.lastErrorMessage != nil },
            set: { if !$0 { tunnelManager.lastErrorMessage = nil } }
        )) {
            Button("OK", role: .cancel) { tunnelManager.lastErrorMessage = nil }
        } message: {
            Text(tunnelManager.lastErrorMessage ?? "")
        }
    }

    private var header: some View {
        VStack(spacing: 0) {
            HStack(spacing: 1) {
                Image("logo")
                    .resizable()
                    .scaledToFit()
                    .frame(width: 50, height: 50)

                Text("OXYGEN PROXY")
                    .font(OxyFont.heading(18))
                    .foregroundColor(OxyColor.textPrimary)

                Spacer()

                Button(action: { showAddConfig = true }) {
                    Text("+")
                        .font(OxyFont.heading(22))
                        .foregroundColor(OxyColor.textPrimary)
                        .frame(width: 32, height: 32)
                        .overlay(Rectangle().stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth))
                }
                .buttonStyle(.plain)
            }
            
            if tunnelManager.storedConfig == nil {
                HStack {
                    Spacer()
                    HStack(spacing: 6) {
                        Text("нажмите")
                            .font(OxyFont.mono(18))
                            .foregroundColor(OxyColor.textSecondary)
                        Image(systemName: "arrow.turn.right.up")
                            .font(.system(size: 20, weight: .medium))
                            .foregroundColor(OxyColor.textSecondary)
                    }
                    .scaleEffect(hintPulse ? 1.05 : 0.95)
                    .animation(
                        .easeInOut(duration: 0.7).repeatForever(autoreverses: true),
                        value: hintPulse
                    )
                    .padding(.trailing, 6)
                    .padding(.top, 6)
                }
                .onAppear { hintPulse = true }
                .onDisappear { hintPulse = false }
            }
        }
        .padding(.horizontal, 15)
        .padding(.top, 10)
    }

    @ViewBuilder
        private var content: some View {
            if let config = tunnelManager.storedConfig {
                VStack(spacing: 38) {
                    Text("Конфиг: \(config.shortID)")
                        .font(OxyFont.mono(13))
                        .foregroundColor(OxyColor.textSecondary)

                    VStack(spacing: 4) {
                        Text("Время онлайн")
                            .font(OxyFont.body(12))
                            .foregroundColor(OxyColor.textSecondary)
                        Text(tunnelManager.stats.formattedClock)
                            .font(OxyFont.mono(42, weight: .bold))
                            .foregroundColor(OxyColor.textPrimary)
                    }

                    HStack(spacing: 4) {
                        trafficColumn(systemImage: "arrow.down", label: "Получено", value: tunnelManager.stats.formattedReceived)
                        trafficColumn(systemImage: "arrow.up", label: "Отправлено", value: tunnelManager.stats.formattedSent)
                    }

                    ToggleSwitchView(isOn: isToggleOn, isBusy: tunnelManager.isBusy) {
                        Task {
                            if isToggleOn {
                                tunnelManager.disconnect()
                            } else {
                                await tunnelManager.connect()
                            }
                        }
                    }
                }
                .padding(24)
            } else {
                Text("Добавьте конфигурацию")
                    .font(OxyFont.body(18))
                    .foregroundColor(OxyColor.textSecondary)
                    .onTapGesture {
                        showAddConfig = true
                    }
            }
        }

    private func trafficColumn(systemImage: String, label: String, value: String) -> some View {
        VStack(spacing: 6) {
            HStack(spacing: 6) {
                Image(systemName: systemImage)
                    .font(.system(size: 18, weight: .semibold))
                Text(label)
                    .font(OxyFont.body(14))
            }
            .foregroundColor(OxyColor.textSecondary)

            Text(value)
                .id(value)
                .transition(.opacity)
                .font(OxyFont.mono(20, weight: .bold))             // было 16
                .foregroundColor(OxyColor.textPrimary)
                .animation(.easeInOut(duration: 0.3), value: value)
        }
        .frame(maxWidth: .infinity)
    }
}

#if DEBUG
struct MainView_Previews: PreviewProvider {
    static var previews: some View {
        MainView().environmentObject(TunnelManager())
    }
}
#endif
