import SwiftUI

/// What the main button shows and does; the root view renders exactly this.
@MainActor
struct DobbyMainButtonState {
    let title: String
    let enabled: Bool
    let filled: Bool
    let outlined: Bool
    private let action: () -> Void

    init(model: DobbySessionViewModel, approval: DobbySystemApprovalMonitor) {
        title = approval.title(replacing: model.mainActionTitle)
        enabled = approval.pending || model.mainActionEnabled
        // After a refused VPN setup, or while macOS waits for the extension approval,
        // the main button is the filled way forward.
        let idle = title == "Auto connect" || title == "Allow VPN" || approval.pending
        filled = enabled && idle
        outlined = enabled || !idle
        action = approval.pending ? approval.openSettings : model.mainAction
    }

    func perform() { action() }
}

/// Command-Return on exactly one of the main row's buttons.
struct DobbyReturnShortcut: ViewModifier {
    let enabled: Bool

    @ViewBuilder
    func body(content: Content) -> some View {
        if enabled { content.keyboardShortcut(.return, modifiers: .command) } else { content }
    }
}

/// A permission the user has to give: one sentence above the main button and, for
/// the iOS VPN permission, the technical detail only behind Copy.
struct DobbyPermissionNotice: View {
    let text: String
    let identifier: String
    var copy: (() -> Void)?

    var body: some View {
        VStack(alignment: .leading, spacing: pt(6)) {
            Text(text)
                .dobbyFont(15)
                .foregroundColor(.ink)
                .fixedSize(horizontal: false, vertical: true)
                .accessibilityIdentifier(identifier + ".message")
            if let copy {
                Button(action: copy) {
                    Text("Copy").underline().dobbyFont(12, .semibold).foregroundColor(.ink)
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Copy VPN setup details")
                .accessibilityIdentifier(identifier + ".copy")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }
}

struct DialogButton: View {
    let title: String
    let filled: Bool
    let action: () -> Void

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: pt(8))
        Button(action: action) {
            Text(title)
                .dobbyFont(15, .semibold)
                .foregroundColor(filled ? .surface : .ink)
                .frame(maxWidth: .infinity, minHeight: pt(44))
                .background(filled ? Color.ink : .clear, in: shape)
                .overlay(shape.stroke(Color.ink, lineWidth: filled ? 0 : 1.5))
                .contentShape(shape)
        }
        .buttonStyle(.plain)
    }
}

extension Color {
    static let paper = Color(DobbyPalette.paper)
    static let ink = Color(DobbyPalette.ink)
    static let surface = Color(DobbyPalette.surface)
    static let muted = Color(DobbyPalette.muted)
    static let rule = Color(DobbyPalette.rule)
    static let tray = Color(DobbyPalette.tray)
}

#if os(macOS)
// The mockup is drawn for phones; desktop text and controls are smaller.
private let textScale: CGFloat = 0.85
private let sizeScale: CGFloat = 0.75
#else
private let textScale: CGFloat = 1
private let sizeScale: CGFloat = 1
#endif

/// A mockup length in points, scaled for the platform.
func pt(_ value: CGFloat) -> CGFloat { value * sizeScale }

/// Mockup font sizes that still follow the system text size on iOS.
private struct ScaledFont: ViewModifier {
    @ScaledMetric private var size: CGFloat
    private let weight: Font.Weight
    private let design: Font.Design

    init(size: CGFloat, weight: Font.Weight, design: Font.Design) {
        _size = ScaledMetric(wrappedValue: size * textScale)
        self.weight = weight
        self.design = design
    }

    func body(content: Content) -> some View {
        content.font(.system(size: size, weight: weight, design: design))
    }
}

extension View {
    func dobbyFont(_ size: CGFloat, _ weight: Font.Weight = .regular, design: Font.Design = .default) -> some View {
        modifier(ScaledFont(size: size, weight: weight, design: design))
    }
}
