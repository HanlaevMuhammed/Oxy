import SwiftUI

/// Strict black & white engineering aesthetic — matches the Oxygen Proxy
/// web cabinet: no color accents, no rounded corners, no shadows, no
/// gradients, no animation beyond quick press/hover transitions.
enum OxyColor {
    static let background = Color.black
    static let card = Color(red: 10.0 / 255, green: 10.0 / 255, blue: 10.0 / 255)
    static let border = Color(red: 51.0 / 255, green: 51.0 / 255, blue: 51.0 / 255)
    static let textPrimary = Color.white
    static let textSecondary = Color(red: 136.0 / 255, green: 136.0 / 255, blue: 136.0 / 255)
    /// Danger state is communicated with weight (bold), not a distinct hue.
    static let danger = Color(red: 136.0 / 255, green: 136.0 / 255, blue: 136.0 / 255)
}

enum OxyFont {
    /// "Helvetica Neue" ships on every iOS device, so this needs no bundled
    /// font asset.
    static func heading(_ size: CGFloat, weight: Font.Weight = .bold) -> Font {
        .custom("HelveticaNeue-Bold", size: size)
    }

    static func body(_ size: CGFloat, weight: Font.Weight = .regular) -> Font {
        weight == .bold
            ? .custom("HelveticaNeue-Bold", size: size)
            : .custom("HelveticaNeue", size: size)
    }

    /// The public, stable way to get "SF Mono" in SwiftUI is the
    /// `.monospaced` font design, rather than naming the private font
    /// directly.
    static func mono(_ size: CGFloat, weight: Font.Weight = .regular) -> Font {
        .system(size: size, weight: weight, design: .monospaced)
    }
}

enum OxyMetrics {
    static let borderWidth: CGFloat = 1
    static let pressTransition: Double = 0.15
}

/// Filled button: white background / black text. Inverts on press, mirroring
/// the hover-invert pattern used across the web cabinet.
struct OxyFilledButtonStyle: ButtonStyle {
    var isEnabled: Bool = true

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(OxyFont.heading(15))
            .frame(maxWidth: .infinity)
            .padding(.vertical, 14)
            .foregroundColor(configuration.isPressed ? OxyColor.textPrimary : .black)
            .background(configuration.isPressed ? Color.clear : OxyColor.textPrimary)
            .overlay(Rectangle().stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth))
            .opacity(isEnabled ? 1 : 0.35)
            .animation(.easeInOut(duration: OxyMetrics.pressTransition), value: configuration.isPressed)
    }
}

/// Outline button: transparent background / white border. Inverts on press.
struct OxyOutlineButtonStyle: ButtonStyle {
    var isEnabled: Bool = true

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(OxyFont.heading(15))
            .frame(maxWidth: .infinity)
            .padding(.vertical, 14)
            .foregroundColor(configuration.isPressed ? .black : OxyColor.textPrimary)
            .background(configuration.isPressed ? OxyColor.textPrimary : Color.clear)
            .overlay(Rectangle().stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth))
            .opacity(isEnabled ? 1 : 0.35)
            .animation(.easeInOut(duration: OxyMetrics.pressTransition), value: configuration.isPressed)
    }
}

/// Plain bold-gray text button — the monochrome system's "danger" style.
struct OxyDangerButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(OxyFont.body(14, weight: .bold))
            .foregroundColor(OxyColor.danger)
            .opacity(configuration.isPressed ? 0.6 : 1)
            .animation(.easeInOut(duration: OxyMetrics.pressTransition), value: configuration.isPressed)
    }
}

extension View {
    /// A flat, bordered section — the app's equivalent of the web cabinet's
    /// `.card` (solid #0a0a0a, 1px #333 border, sharp corners, no shadow).
    func oxyCard(padding: CGFloat = 16) -> some View {
        self
            .padding(padding)
            .background(OxyColor.card)
            .overlay(Rectangle().stroke(OxyColor.border, lineWidth: OxyMetrics.borderWidth))
    }
}
