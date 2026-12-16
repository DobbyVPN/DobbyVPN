import SwiftUI

/// Subscription inventory presentation shared by the Apple clients.
struct DobbyProfileList: View {
    @ObservedObject var model: DobbySessionViewModel
    @Binding var rowHeight: CGFloat
    let dismissSourceFocus: () -> Void

    var body: some View {
        let snapshot = model.snapshot
        let orphan = model.orphanProfile
        let inventory = model.displayedInventory
        let profiles = inventory?.profiles ?? []
        return ZStack {
            Color.tray.onTapGesture { dismissSourceFocus() }
            if profiles.isEmpty && orphan == nil && !model.loadError.isEmpty {
                scrollableNotice {
                    VStack(spacing: pt(10)) {
                        SockIcon(holey: true).frame(width: pt(40), height: pt(50))
                        Text(errorDisplayText(model.loadError))
                            .dobbyFont(15, .medium)
                            .foregroundColor(.ink)
                            .multilineTextAlignment(.center)
                            .padding(.horizontal, pt(16))
                            .accessibilityIdentifier("tray.subscription-error")
                        if validSubscription(model.sourceText.trimmingCharacters(in: .whitespacesAndNewlines)) {
                            Button { model.retryLoad() } label: {
                                Text("Retry")
                                    .dobbyFont(15, .semibold)
                                    .foregroundColor(.surface)
                                    .padding(.horizontal, pt(22))
                                    .frame(minHeight: pt(40))
                                    .background(Color.ink, in: RoundedRectangle(cornerRadius: pt(8)))
                            }
                            .buttonStyle(.plain)
                            .accessibilityIdentifier("tray.retry")
                        }
                    }
                }
            } else if profiles.isEmpty && orphan == nil {
                scrollableNotice {
                    if model.showsEmptyInventory { EmptyTray() }
                    else {
                        Text(model.inventoryNotice)
                            .dobbyFont(15)
                            .foregroundColor(.muted)
                            .multilineTextAlignment(.center)
                            .padding(pt(16))
                            .accessibilityIdentifier("tray.inventory-unavailable")
                    }
                }
            } else {
                ScrollView(showsIndicators: false) {
                    LazyVStack(spacing: pt(8)) {
                        if let orphan {
                            let orphanConnected = snapshot.state == "CONNECTED" && snapshot.pendingTarget == nil
                            ConnectionButton(
                                name: orphan.name,
                                details: model.profileDetails(orphan, status: model.sessionStatus, orphan: true),
                                on: isOn(model.sessionStatus),
                                action: orphanConnected ? "Connected" : model.mainActionTitle
                            ) { dismissSourceFocus(); model.mainAction() }
                            .disabled(!model.mainActionEnabled || orphanConnected)
                            .accessibilityIdentifier("profile.active")
                        }
                        ForEach(profiles) { profile in
                            let status = model.profileStatus(profile.index)
                            let title = model.profileActionTitle(profile.index)
                            ConnectionButton(
                                name: profile.name,
                                details: model.profileDetails(profile, status: status),
                                on: isOn(status),
                                action: title
                            ) { dismissSourceFocus(); model.performPrimaryAction(profile.index) }
                            .disabled(!model.canAct(profile.index) || title == "Connected")
                            .accessibilityIdentifier("profile.\(inventory?.digest ?? "").\(profile.index).action")
                        }
                    }
                    .padding(pt(8))
                }
                .accessibilityIdentifier("Profile list viewport")
                .onPreferenceChange(RowHeight.self) { rowHeight = $0 }
            }
        }
        .clipShape(RoundedRectangle(cornerRadius: pt(14)))
    }

    private func scrollableNotice<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        let notice = content()
        return GeometryReader { tray in
            ScrollView {
                notice
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, minHeight: tray.size.height)
            }
        }
    }

    private func isOn(_ status: DobbyProfileStatus?) -> Bool {
        status == .connected || status == .reconnecting
    }

}

/// What the list area shows before any subscription is loaded.
private struct EmptyTray: View {
    var body: some View {
        VStack(spacing: pt(10)) {
            SockIcon(holey: false)
                .frame(width: pt(40), height: pt(50))
                .accessibilityElement()
                .accessibilityLabel("No subscription yet")
            Text("Paste the subscription link from your VPN provider above.")
                .dobbyFont(15)
                .foregroundColor(.muted)
                .multilineTextAlignment(.center)
                .padding(.horizontal, pt(16))
                .accessibilityIdentifier("tray.empty-hint")
        }
    }
}

private struct ConnectionButton: View {
    let name: String
    let details: [String?]
    let on: Bool
    let action: String
    let perform: () -> Void

    var body: some View {
        Button(action: perform) {
            HStack(spacing: pt(12)) {
                VStack(alignment: .leading, spacing: 0) {
                    Text(name)
                        .dobbyFont(17, .medium)
                        .foregroundColor(.ink)
                        .lineLimit(2)
                    Text(details.compactMap { $0 }.joined(separator: " · "))
                        .dobbyFont(13, on ? .semibold : .regular)
                        .foregroundColor(on ? .ink : .muted)
                        .lineLimit(1)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                Text(action)
                    .dobbyFont(15, .semibold)
                    .foregroundColor(.ink)
            }
            .padding(.horizontal, pt(14))
            .padding(.vertical, pt(8))
            .frame(minHeight: pt(56))
            .background(Color.surface, in: buttonShape)
            .overlay(buttonShape.stroke(Color.ink, lineWidth: on ? 3 : 1.5))
            .contentShape(buttonShape)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(action)
        .accessibilityValue(([name] + details.compactMap { $0 }).joined(separator: " · "))
        .background(GeometryReader { Color.clear.preference(key: RowHeight.self, value: $0.size.height) })
    }
}

private struct RowHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

/// The doBBYVPN sock, drawn in a 40×50 box: plain when there is no subscription, holey on errors.
struct SockIcon: View {
    let holey: Bool

    var body: some View {
        Canvas { context, size in
            context.scaleBy(x: size.width / 40, y: size.width / 40)
            let sock = Self.sock
            if holey {
                context.fill(sock, with: .color(.paper))
                context.stroke(sock, with: .color(.ink), style: StrokeStyle(lineWidth: 2.5, lineCap: .round, dash: [3.2, 2.8]))
                context.fill(Self.hole, with: .color(.ink))
                context.stroke(Self.rays, with: .color(.ink), style: StrokeStyle(lineWidth: 1.2, lineCap: .round))
            } else {
                context.fill(sock, with: .color(.surface))
                context.stroke(sock, with: .color(.ink), lineWidth: 2.5)
                context.stroke(Self.stripes, with: .color(.ink), lineWidth: 2)
            }
        }
    }

    // The shapes are shared with the macOS menu bar icon.
    static let sock: Path = {
        var path = Path()
        path.move(to: CGPoint(x: 17, y: 3))
        path.addLine(to: CGPoint(x: 29, y: 3))
        path.addQuadCurve(to: CGPoint(x: 30.5, y: 4.5), control: CGPoint(x: 30.5, y: 3))
        path.addLine(to: CGPoint(x: 30.5, y: 27))
        path.addQuadCurve(to: CGPoint(x: 26, y: 40), control: CGPoint(x: 32, y: 36))
        path.addLine(to: CGPoint(x: 14, y: 46.5))
        path.addQuadCurve(to: CGPoint(x: 4.8, y: 44.5), control: CGPoint(x: 8, y: 49))
        path.addQuadCurve(to: CGPoint(x: 7.5, y: 36), control: CGPoint(x: 2.2, y: 39.5))
        path.addLine(to: CGPoint(x: 13, y: 32.5))
        path.addQuadCurve(to: CGPoint(x: 15.5, y: 27.5), control: CGPoint(x: 15.5, y: 30.8))
        path.addLine(to: CGPoint(x: 15.5, y: 4.5))
        path.addQuadCurve(to: CGPoint(x: 17, y: 3), control: CGPoint(x: 15.5, y: 3))
        path.closeSubpath()
        return path
    }()

    static let stripes: Path = {
        var path = Path()
        for y in [8.5, 12.5] {
            path.move(to: CGPoint(x: 15.5, y: y))
            path.addLine(to: CGPoint(x: 30.5, y: y))
        }
        return path
    }()

    static let hole = Path(ellipseIn: CGRect(x: -3.6, y: -2.9, width: 7.2, height: 5.8))
        .applying(CGAffineTransform(translationX: 10.5, y: 41).rotated(by: -25 * .pi / 180))

    static let rays: Path = {
        let rays: [[CGFloat]] = [
            [5.6, 39.6, -1.5, -0.7], [6.4, 43.8, -1.2, 1.1], [9.8, 45.5, -0.3, 1.6], [13.6, 44.6, 1, 1.3],
            [15.6, 41.2, 1.6, 0.2], [14, 37.6, 1.1, -1.3], [10.2, 36.6, -0.2, -1.6], [7, 37.2, -1, -1.2],
        ]
        var path = Path()
        for ray in rays {
            path.move(to: CGPoint(x: ray[0], y: ray[1]))
            path.addLine(to: CGPoint(x: ray[0] + ray[2], y: ray[1] + ray[3]))
        }
        return path
    }()
}
