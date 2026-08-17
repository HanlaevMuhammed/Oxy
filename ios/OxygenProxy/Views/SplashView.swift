import SwiftUI

/// Shown for a beat on launch before handing off to `ContentView` — black
/// screen, centered eagle logo, smooth crossfade into the app.
struct SplashView: View {
    @State private var isActive = false

    var body: some View {
        if isActive {
            ContentView()
                .transition(.opacity)
        } else {
            ZStack {
                OxyColor.background.ignoresSafeArea()

                Image("logo")
                    .resizable()
                    .scaledToFit()
                    .frame(width: 280, height: 280)
            }
            .transition(.opacity)
            .onAppear {
                DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) {
                    withAnimation(.easeInOut(duration: 0.4)) {
                        isActive = true
                    }
                }
            }
        }
    }
}

#if DEBUG
struct SplashView_Previews: PreviewProvider {
    static var previews: some View {
        SplashView().environmentObject(TunnelManager())
    }
}
#endif
