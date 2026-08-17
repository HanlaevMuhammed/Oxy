import SwiftUI

struct AboutView: View {
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationView {
            ScrollView {
                VStack(spacing: 20) {
                    Image("logo")
                        .resizable()
                        .scaledToFit()
                        .frame(width: 64, height: 64)
                        .padding(.top, 24)

                    Text("OXYGEN PROXY")
                        .font(OxyFont.heading(20))
                        .foregroundColor(OxyColor.textPrimary)

                    Text("Версия 1.0.0 (build 1)")
                        .font(OxyFont.mono(12))
                        .foregroundColor(OxyColor.textSecondary)

                    Spacer(minLength: 20)
                }
                .padding(20)
            }
            .background(OxyColor.background.ignoresSafeArea())
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) {
                    Button("Закрыть") { dismiss() }
                        .foregroundColor(OxyColor.textPrimary)
                }
            }
        }
        .navigationViewStyle(.stack)
    }
}

#if DEBUG
struct AboutView_Previews: PreviewProvider {
    static var previews: some View {
        AboutView()
    }
}
#endif
