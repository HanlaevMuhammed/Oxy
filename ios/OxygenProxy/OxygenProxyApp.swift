import SwiftUI
import UIKit

@main
struct OxygenProxyApp: App {
    @StateObject private var tunnelManager = TunnelManager()

    init() {
        UITabBar.appearance().barTintColor = .black
        UITabBar.appearance().backgroundColor = .black
    }

    var body: some Scene {
        WindowGroup {
            SplashView()
                .environmentObject(tunnelManager)
                .preferredColorScheme(.dark)
        }
    }
}
