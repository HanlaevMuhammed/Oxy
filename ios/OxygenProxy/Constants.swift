import Foundation

/// Shared identifiers used across the app. Change these to match the
/// bundle identifiers and App Group registered in your own Apple Developer
/// account before building — see README-BUILD.md.
enum AppConstants {
    /// App Group shared between OxygenProxy and OxygenProxyTunnel, used for
    /// Keychain sharing between the app and its Network Extension.
    static let appGroup = "group.com.oxyproxy"

    /// Bundle identifier of the Network Extension target. Must always be
    /// `<main app bundle id>.tunnel` for NETunnelProviderManager to find it.
    static var tunnelBundleIdentifier: String {
        (Bundle.main.bundleIdentifier ?? "com.oxyproxy.app") + ".tunnel"
    }

    static let supportTelegram = "https://t.me/oxyproxytg"
    static let privacyURL = "https://oxyproxy.online:8443/privacy.html"
    static let termsURL = "https://oxyproxy.online:8443/terms.html"
}
