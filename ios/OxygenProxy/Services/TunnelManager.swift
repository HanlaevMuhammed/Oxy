import Foundation

/// Temporary stub: the real Network Extension / WireGuardKit tunnel is
/// pulled out until we have a paid Apple Developer account (needed for the
/// Network Extension + App Group entitlements — see ios/README-BUILD.md).
///
/// This keeps the same @Published surface the UI already binds to —
/// `connect()`/`disconnect()` just flip local state instead of driving a
/// real `NETunnelProviderManager`, so MainView/AddConfigView/SettingsView
/// don't need to change when the real tunnel comes back.
@MainActor
final class TunnelManager: ObservableObject {
    @Published private(set) var isConnected = false
    @Published private(set) var isBusy = false
    @Published private(set) var stats = ConnectionStats()
    @Published private(set) var storedConfig: StoredTunnelConfig?
    @Published var lastErrorMessage: String?

    private let keychain = KeychainStore()
    private var refreshTimer: Timer?

    init() {
        storedConfig = try? keychain.load()
    }

    deinit {
        refreshTimer?.invalidate()
    }

    // MARK: - Config

    func saveConfig(rawText: String) async throws {
        let config = try StoredTunnelConfig.make(fromWgQuickConfig: rawText)
        try keychain.save(config)
        storedConfig = config
    }

    /// Wipes the stored config and any live state.
    func resetConfiguration() async {
        disconnect()
        try? keychain.delete()
        storedConfig = nil
    }

    // MARK: - Connect / disconnect

    func connect() async {
        guard storedConfig != nil, !isConnected else { return }
        isBusy = true
        try? await Task.sleep(nanoseconds: 400_000_000)
        isBusy = false
        isConnected = true
        stats.connectedSince = Date()
        startRefreshTimer()
    }

    func disconnect() {
        isConnected = false
        stats = ConnectionStats()
        stopRefreshTimer()
    }

    // MARK: - Stats

    private func startRefreshTimer() {
        guard refreshTimer == nil else { return }
        refreshTimer = Timer.scheduledTimer(withTimeInterval: 1.0, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                // Forces the view to recompute `stats.formattedClock`
                // every second; there's no real traffic to poll for yet.
                self?.objectWillChange.send()
            }
        }
    }

    private func stopRefreshTimer() {
        refreshTimer?.invalidate()
        refreshTimer = nil
    }
}
