import SwiftUI

struct ContentView: View {
    @EnvironmentObject var tunnelManager: TunnelManager

    var body: some View {
        TabView {
            MainView()
                .tabItem {
                    Image(systemName: "house.fill")
                    Text("ГЛАВНАЯ")
                }

            SettingsView()
                .tabItem {
                    Image(systemName: "gearshape.fill")
                    Text("НАСТРОЙКИ")
                }
        }
        .accentColor(Color(red: 1.0, green: 0.3, blue: 0.5))
        .environmentObject(tunnelManager)
    }
}

#if DEBUG
struct ContentView_Previews: PreviewProvider {
    static var previews: some View {
        ContentView().environmentObject(TunnelManager())
    }
}
#endif
