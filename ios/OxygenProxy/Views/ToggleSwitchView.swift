import SwiftUI

/// Vertical capsule power switch. Both "ON" (top) and "OFF" (bottom) labels
/// are always visible; a pill-shaped knob slides between them — transparent
/// with a white border when resting on OFF, neon green with a glow when
/// resting on ON. Tap anywhere to toggle.
struct ToggleSwitchView: View {
    let isOn: Bool
    var isBusy: Bool = false
    let action: () -> Void

    private let width: CGFloat = 100
    private let height: CGFloat = 230
    private let neonGreen = Color(red: 0, green: 1, blue: 0)

    var body: some View {
        Button(action: action) {
            ZStack(alignment: isOn ? .top : .bottom) {
                RoundedRectangle(cornerRadius: width / 2, style: .continuous)
                    .stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth)

                RoundedRectangle(cornerRadius: width / 2, style: .continuous)
                    .fill(isOn ? neonGreen : Color.clear)
                    .overlay(
                        RoundedRectangle(cornerRadius: width / 2, style: .continuous)
                            .stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth)
                    )
                    .shadow(color: isOn ? neonGreen : .clear, radius: 20)
                    .frame(width: width, height: height / 2)

                VStack(spacing: 0) {
                    Text("ON")
                        .frame(height: height / 2)
                        .foregroundColor(isOn ? .black : OxyColor.textSecondary)
                    Text("OFF")
                        .frame(height: height / 2)
                        .foregroundColor(!isOn ? OxyColor.textPrimary : OxyColor.textSecondary)
                }
                .font(OxyFont.heading(14))
            }
            .frame(width: width, height: height)
        }
        .buttonStyle(ToggleCapsuleButtonStyle())
        .disabled(isBusy)
        .opacity(isBusy ? 0.5 : 1)
        .animation(.spring(response: 0.3, dampingFraction: 0.7), value: isOn)
    }
}

private struct ToggleCapsuleButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .scaleEffect(configuration.isPressed ? 0.95 : 1.0)
            .animation(.spring(response: 0.3, dampingFraction: 0.6), value: configuration.isPressed)
    }
}

#if DEBUG
struct ToggleSwitchView_Previews: PreviewProvider {
    static var previews: some View {
        ZStack {
            OxyColor.background.ignoresSafeArea()
            ToggleSwitchView(isOn: true, action: {})
        }
    }
}
#endif
