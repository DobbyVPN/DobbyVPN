import SwiftUI
#if os(iOS)
import UIKit
import UniformTypeIdentifiers
#elseif os(macOS)
import AppKit
#endif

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

#if os(iOS)
private struct DobbyErrorDetailView: UIViewRepresentable {
    let text: String
    @ScaledMetric(relativeTo: .caption) private var fontSize: CGFloat = 11.5

    func makeUIView(context: Context) -> UITextView {
        let view = DobbyErrorTextView()
        configureErrorDetailTextView(view)
        return view
    }

    func updateUIView(_ view: UITextView, context: Context) {
        let font = UIFont.monospacedSystemFont(ofSize: fontSize, weight: .regular)
        if view.font != font { view.font = font }
        view.textColor = DobbyPalette.ink
        if view.text != text {
            view.text = text
            view.setContentOffset(.zero, animated: false)
        }
        view.accessibilityValue = text
    }
}
#endif

let buttonShape = RoundedRectangle(cornerRadius: pt(10))

public struct DobbyRootView: View {
    @ObservedObject private var model: DobbySessionViewModel
    @StateObject private var approval: DobbySystemApprovalMonitor
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.sizeCategory) private var sizeCategory
#if os(macOS)
    @Environment(\.controlActiveState) private var controlActiveState
#endif
    @AccessibilityFocusState private var logsFocused: Bool
    @State private var sourceFocused = false
    @State private var canPaste = false
    @State private var followingLogs = true
    @State private var exportedLogs: DobbyLogsExport?
    @State private var showingExport = false
    @State private var showingLogMenu = false
    @State private var rowHeight: CGFloat = 0
    @State private var errorDetailHeight: CGFloat = 240
    @State private var logBottomRowsHeight: CGFloat = 0
#if os(iOS)
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    @ScaledMetric(relativeTo: .caption) private var savedProfilesCaptionSize: CGFloat = 12
    @ScaledMetric(relativeTo: .body) private var subscriptionEditorFontSize: CGFloat = 15
    @State private var logActionsHeight: CGFloat = 0
    @State private var logTailExtension: CGFloat = 0
    @State private var uploadLayoutSpace = UploadLayoutSpace()
#endif

    public init(model: DobbySessionViewModel) {
        self.model = model
        _approval = StateObject(wrappedValue: DobbySystemApprovalMonitor(client: model.client))
    }

    public var body: some View {
        GeometryReader { geometry in
            VStack(spacing: 0) {
                VStack(spacing: controlsSpacing) {
                    subscriptionField
                    if !model.inventoryNotice.isEmpty {
                        Text(model.inventoryNotice)
                            .font(.caption)
                            .multilineTextAlignment(.center)
                            .accessibilityIdentifier("subscription.inventory-status")
                    }
                    if model.vpnPermissionNeeded {
                        DobbyPermissionNotice(text: "DobbyVPN needs VPN permission to connect.", identifier: "vpn.permission") {
                            copyError(model.vpnSetupFailureDetail, onObservation: model.recordErrorCopy)
                        }
                    }
                    if approval.pending {
                        DobbyPermissionNotice(text: "Allow DobbyVPN in System Settings to connect.", identifier: "system.approval")
                    }
                    mainButton
                    if let failure = model.connectionFailureStatus {
                        Text(failure).dobbyFont(13).foregroundColor(.muted)
                            .lineLimit(sizeCategory.isAccessibilityCategory ? 3 : 2)
                            .accessibilityIdentifier("connection.failure-status")
                    }
                    publicIPLine
                    reconnectLine(identifier: "connection.reconnect")
                    connections
                        .frame(minHeight: pt(72), maxHeight: profileTrayLimit(geometry.size.height - logBottomRowsHeight))
#if os(iOS)
                        .background(GeometryReader { tray in
                            Color.clear.preference(key: UploadLayoutSpaceKey.self, value: UploadLayoutSpace(tray: tray.size.height))
                        })
#endif
                        .padding(.top, controlsSpacing)
                }
                .padding(.horizontal, pt(12))
                .padding(.top, controlsVerticalPadding)
                .padding(.bottom, controlsVerticalPadding)
#if os(iOS)
                .modifier(CompactAX5ControlsViewport(scrolls: usesCompactAX5Layout))
#endif
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("Connection controls")
                // The controls, with the profile list up to its four rows, take
                // their height first; the log below gets what is left, so the
                // public IP line costs log height, not profile rows.
#if os(iOS)
                .layoutPriority(usesCompactAX5Layout ? 0 : 1)
#else
                .layoutPriority(1)
#endif
#if os(iOS)
                let footerOffset = sizeCategory == .large && geometry.safeAreaInsets.bottom >= pt(34) ? pt(5) : 0
                logs(footerOffset: footerOffset)
                    .fixedSize(horizontal: false, vertical: usesCompactAX5Layout)
                    .frame(maxHeight: usesCompactAX5Layout ? nil : .infinity)
                    .layoutPriority(usesCompactAX5Layout ? 1 : 0)
#else
                logs().frame(maxHeight: .infinity)
#endif
            }
#if os(macOS)
            // On macOS the window can be stretched arbitrarily wide; let the content follow it
            // instead of leaving empty margins on either side, the way iOS's fixed screen width
            // never needed a cap for.
            .frame(maxWidth: .infinity)
#else
            .frame(maxWidth: UIDevice.current.userInterfaceIdiom == .pad ? 720 : 480)
            .frame(maxWidth: .infinity)
#endif
        }
        .disabled(showingError || showingAutoFailure || model.vpnSetupExplanationVisible)
        .accessibilityHidden(showingError || showingAutoFailure || model.vpnSetupExplanationVisible)
        .background(Color.paper.ignoresSafeArea().onTapGesture {
            model.recordDiagnostic("background tap editor_focused=\(sourceFocused)",
                                   event: "subscription.focus", level: "INFO", refresh: false)
            sourceFocused = false
        })
        .ignoresSafeArea(.keyboard)
        .overlay { autoFailurePopup }
        .overlay { errorPopup }
        .overlay { vpnSetupExplanation }
        .onChange(of: model.visibleUploadReference) { reference in
            // The line appears without taking focus; VoiceOver hears the number, and
            // after Close focus returns to the logs.
            if reference != nil { announceUpload() } else if !showingAutoFailure { logsFocused = true }
        }
        .preferredColorScheme(.light)
#if os(macOS)
        .frame(minWidth: 320, minHeight: 460)
        .navigationTitle("doBBYVPN")
#endif
        .onAppear { model.setLogsVisible(true); refreshClipboard() }
        .onChange(of: sourceFocused) {
            model.recordDiagnostic("editor_focused=\($0)", event: "subscription.focus", level: "INFO", refresh: false)
        }
        .onDisappear {
            sourceFocused = false
            model.invalidateSubscriptionRefresh()
            model.setLogsVisible(false)
        }
        .onChange(of: model.subscriptionNotice?.id) { _ in
            model.announceSubscription(audible: canAnnounce, post: announce)
        }
        .onChange(of: model.savedProfilesInventory != nil) { visible in
            if visible, canAnnounce {
                postAccessibilityAnnouncement(
                    NSLocalizedString("Saved profiles", comment: "Subscription cache badge"), polite: true)
            }
        }
        .onChange(of: model.status) { announceStatus($0) }
        .onChange(of: model.logsShareError(inDialog: showingAutoFailure)) { message in
            if !message.isEmpty && !showingError && !model.vpnSetupExplanationVisible && model.pendingImport == nil && canAnnounce {
                announce(message)
            }
        }
        .onChange(of: showingError) { if $0 { sourceFocused = false } else { announceUpload() } }
        .onChange(of: showingAutoFailure) { if $0 { sourceFocused = false } }
        // A number that finished behind a dialog is announced once the dialog closes.
        .onChange(of: model.pendingImport == nil) { if $0 { announceUpload() } }
        .onChange(of: model.vpnSetupExplanationVisible) {
            if $0 { sourceFocused = false } else { announceUpload() }
        }
        .onChange(of: scenePhase) { phase in
            if phase != .active { sourceFocused = false }
            model.setLogsVisible(phase == .active)
            refreshClipboard()
            announceUpload()
        }
#if os(macOS)
        .onChange(of: controlActiveState) { if $0 == .inactive { sourceFocused = false } }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            refreshClipboard()
            announceUpload()
        }
#endif
        .onOpenURL { model.importLink($0) }
        .importConfirmation(model)
#if os(iOS)
        .onPreferenceChange(UploadLayoutSpaceKey.self) { uploadLayoutSpace = $0 }
        .sheet(isPresented: $showingExport, onDismiss: {
            model.recordLogsShare(kind: "archive", phase: "dismissed")
            removeExport()
        }) {
            if let export = exportedLogs {
                DobbyShareSheet(url: export.url) {
                    model.recordLogsShare(kind: "archive", phase: "controller-created")
                }.onAppear { model.recordLogsShare(kind: "archive", phase: "view-appeared") }
            }
        }
#endif
    }

    /// Four connections when there is room; on short screens the logs keep a quarter of the height.
    /// The log buttons and the version line come out of the tray's budget, so at large text the
    /// tray gives way before the log does.
    private func trayHeight(_ height: CGFloat) -> CGFloat {
        let fourRows = 4 * max(rowHeight, pt(56)) + 5 * pt(8)
        return min(max(height - pt(180) - height / 4, pt(72)), fourRows)
    }

    // At accessibility sizes, compact windows and upload notices need the
    // smaller gaps so actions, the 60pt log floor and footer remain reachable.
#if os(iOS)
    private var compactA11y: Bool {
        sizeCategory.isAccessibilityCategory && (verticalSizeClass == .compact ||
            model.hasFooterUploadFeedback)
    }
#else
    private let compactA11y = false
#endif
    private var controlsSpacing: CGFloat { compactA11y ? pt(4) : pt(8) }
    private var controlsVerticalPadding: CGFloat { compactA11y ? pt(2) : pt(8) }
    private var buildLineTopPadding: CGFloat { compactA11y ? 0 : pt(5) }

    private func profileTrayLimit(_ height: CGFloat) -> CGFloat {
        let usualLimit = trayHeight(height)
#if os(iOS)
        let needsRoomForNotices = !usesCompactUploadNotices &&
            ((sizeCategory == .large && DobbyLogAreaHeight.hasNotices(for: model, usesQueue: true)) || model.subscriptionNotice != nil)
            && logActionsHeight > 0 && uploadLayoutSpace.tray > 0 && uploadLayoutSpace.log > 0
        if adjustsForUploadNotices || needsRoomForNotices {
            return uploadLayoutSpace.profileLimit(usual: usualLimit, noticeHeight: logActionsHeight,
                                                   minimumTray: pt(72), minimumLog: DobbyLogAreaHeight.minimumJournal)
        }
#endif
        return usualLimit
    }

#if os(iOS)
    private var usesCompactAX5Layout: Bool {
        verticalSizeClass == .compact && sizeCategory == .accessibilityExtraExtraExtraLarge
    }

    private var usesCompactUploadNotices: Bool {
        verticalSizeClass == .compact && DobbyLogAreaHeight.hasNotices(for: model, usesQueue: sizeCategory == .large)
    }

    private var showsInlineClear: Bool {
        showingLogMenu && sizeCategory == .large && verticalSizeClass != .compact
    }

    private var adjustsForUploadNotices: Bool {
        !usesCompactUploadNotices && sizeCategory.isAccessibilityCategory
            && model.hasFooterUploadFeedback
            && logActionsHeight > 0 && uploadLayoutSpace.tray > 0 && uploadLayoutSpace.log > 0
    }

    private var showNoticeStartsFirst: Bool {
        adjustsForUploadNotices
            && logActionsHeight > uploadLayoutSpace.noticeCapacity(minimumTray: pt(72),
                                                                   minimumLog: DobbyLogAreaHeight.minimumJournal)
    }
#endif

    // Use the same clearance for both states. The caption sits across the
    // stroke even with compact controls, leaving the full editor line below it.
#if os(iOS)
    private var savedProfilesCaptionHeight: CGFloat {
        ceil(UIFont.systemFont(ofSize: savedProfilesCaptionSize, weight: .semibold).lineHeight)
    }
    private var savedProfilesOutset: CGFloat { floor(savedProfilesCaptionHeight / 2) }
    private var subscriptionOutlineHeight: CGFloat {
        let editorLineHeight = ceil(UIFont.systemFont(ofSize: subscriptionEditorFontSize).lineHeight)
        return max(pt(44), editorLineHeight + savedProfilesCaptionHeight + 8)
    }
    private var subscriptionExtraTop: CGFloat { max(0, savedProfilesOutset + 1 - controlsVerticalPadding) }
#else
    private var savedProfilesOutset: CGFloat { max(0, min(pt(6), controlsVerticalPadding - 1)) }
    private var subscriptionOutlineHeight: CGFloat { pt(44) }
    private var subscriptionExtraTop: CGFloat { 0 }
#endif

    var subscriptionField: some View {
        let showPaste = model.sourceText.isEmpty && !model.loading
        let showRefresh = model.showsSubscriptionRefresh
        let saved = model.savedProfilesInventory
        return HStack(spacing: pt(8)) {
            ZStack(alignment: .leading) {
                if model.sourceText.isEmpty {
                    Text("Subscription URL")
                        .dobbyFont(15)
                        .foregroundColor(.muted)
                        .lineLimit(1)
                        .accessibilityHidden(true)
                }
                DobbySubscriptionField(source: model.sourceText, focused: $sourceFocused,
                                       onChange: { model.sourceChanged($0) })
                    .fixedSize(horizontal: false, vertical: true)
            }
            if showRefresh {
                SubscriptionRefreshButton(running: model.refreshingSubscription) {
                    sourceFocused = false
                    model.refreshSubscription()
                }
            } else if model.loading && !model.refreshingSubscription {
                Text("Loading…").dobbyFont(13).foregroundColor(.muted)
            } else if showPaste {
                pasteButton
            }
        }
        .padding(.leading, pt(12))
        .padding(.trailing, showRefresh ? 0 : showPaste ? pt(5) : pt(12))
        .frame(minHeight: subscriptionOutlineHeight)
        .background(Color.surface, in: RoundedRectangle(cornerRadius: pt(8)))
        .overlay(RoundedRectangle(cornerRadius: pt(8)).strokeBorder(Color.ink, lineWidth: 1.5).allowsHitTesting(false))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("subscription.outline")
        .overlay(alignment: .topLeading) {
            if let saved {
#if os(iOS)
                SavedProfilesBorderButton(captionSize: savedProfilesCaptionSize, captionHeight: savedProfilesCaptionHeight) {
                    await model.savedProfilesDate(for: saved)
                }
                .padding(.leading, pt(10))
                .offset(y: -savedProfilesOutset)
#else
                SavedProfilesBorderButton { await model.savedProfilesDate(for: saved) }
                    .padding(.leading, pt(10))
                    .offset(y: -savedProfilesOutset)
#endif
            }
        }
        .padding(.top, subscriptionExtraTop)
    }

    @ViewBuilder
    private var pasteButton: some View {
#if os(iOS)
        if #available(iOS 16.0, *) {
            // The system button pastes without the "Allow Paste" prompt.
            PasteButton(payloadType: String.self) { values in
                model.pasteCallback(values)
            }
            .labelStyle(.titleOnly)
            .buttonBorderShape(.roundedRectangle(radius: pt(6)))
            .tint(.ink)
            .controlSize(.small)
            .font(.system(size: 14, weight: .semibold))
            // The system control draws past its frame at accessibility sizes, so it stops growing at Large.
            .dynamicTypeSize(...DynamicTypeSize.large)
            .accessibilityIdentifier("subscription.paste")
        } else if canPaste {
            PlainPasteButton { if let value = UIPasteboard.general.string { model.pasteCallback([value]) } }
                .accessibilityIdentifier("subscription.paste")
        }
#elseif os(macOS)
        if canPaste {
            PlainPasteButton { if let value = NSPasteboard.general.string(forType: .string) { model.paste(value) } }
        }
#endif
    }

    private func refreshClipboard() {
#if os(iOS)
        canPaste = UIPasteboard.general.hasStrings
#elseif os(macOS)
        canPaste = NSPasteboard.general.availableType(from: [.string]) != nil
#endif
    }


    @ViewBuilder
    private var mainButton: some View {
        // Approval, protected Retry, and a cleaned failure keep Stop beside the primary action.
        if approval.pending || model.snapshot.vpnActive && model.snapshot.state == "FAILED" && model.snapshot.canRetry ||
            model.hasUnacknowledgedTerminalFailure {
            // The primary action and Stop share one row, 2:1 as Android's weights 1 and 0.5.
            // A hidden title sets the row height while both buttons stay on one line.
            Text(mainTitle)
                .dobbyFont(20, .semibold)
                .lineLimit(1)
                .frame(maxWidth: .infinity, minHeight: pt(60))
                .hidden()
                .overlay(GeometryReader { row in
                    HStack(spacing: pt(8)) {
                        primaryButton(fillHeight: true).frame(width: max(0, row.size.width - pt(8)) * 2 / 3)
                        stopButton
                    }
                })
        } else {
            primaryButton()
        }
    }

    /// `fillHeight` lets the button match a taller neighbour in the Retry and Stop row.
    private var mainTitle: String { DobbyMainButtonState(model: model, approval: approval).title }

    private func primaryButton(fillHeight: Bool = false) -> some View {
        let state = DobbyMainButtonState(model: model, approval: approval)
        let title = state.title, enabled = state.enabled, filled = state.filled, outlined = state.outlined
        return Button {
            sourceFocused = false
            state.perform()
        } label: {
            Text(title)
                .dobbyFont(20, .semibold)
                // In the row the title keeps one line and shrinks rather than wrapping past its height.
                .lineLimit(fillHeight ? 1 : nil)
                .minimumScaleFactor(fillHeight ? 0.5 : 1)
                .foregroundColor(filled ? .surface : outlined ? .ink : .muted)
                .frame(maxWidth: .infinity, minHeight: pt(60), maxHeight: fillHeight ? .infinity : nil)
                .background(filled ? Color.ink : .clear, in: buttonShape)
                .overlay(buttonShape.strokeBorder(outlined ? Color.ink : .rule, lineWidth: filled ? 0 : outlined ? 2 : 1.5))
                .contentShape(buttonShape)
        }
        .buttonStyle(.plain)
        .disabled(!enabled)
        .accessibilityIdentifier("VPN connection action")
        .accessibilityValue(model.status)
        // While macOS waits for approval, Command-Return stays with Stop, as before.
        .modifier(DobbyReturnShortcut(enabled: !approval.pending))
    }

    private var stopButton: some View {
        let enabled = model.canStop
        return Button(action: model.stop) {
            Text("Stop")
                .dobbyFont(18, .semibold)
                // The third of the row stays narrow; large text shrinks instead of clipping.
                .lineLimit(1)
                .minimumScaleFactor(0.5)
                .foregroundColor(enabled ? .ink : .muted)
                .padding(.horizontal, pt(4))
                .frame(maxWidth: .infinity, minHeight: pt(60), maxHeight: .infinity)
                .overlay(buttonShape.stroke(enabled ? Color.ink : .rule, lineWidth: enabled ? 2 : 1.5))
                .contentShape(buttonShape)
        }
        .buttonStyle(.plain)
        .disabled(!enabled)
        .modifier(DobbyReturnShortcut(enabled: approval.pending))
        .accessibilityIdentifier("connection.stop")
    }

    /// Shown before the first save, which makes iOS ask for VPN permission.
    @ViewBuilder
    private var vpnSetupExplanation: some View {
        if model.vpnSetupExplanationVisible {
            ZStack {
                Color.black.opacity(0.32).ignoresSafeArea()
                VStack(alignment: .leading, spacing: pt(14)) {
                    HStack(alignment: .top, spacing: pt(10)) {
                        SockIcon(holey: false).frame(width: pt(26), height: pt(32.5))
                        Text("iOS will ask to add a VPN configuration. Tap Allow so DobbyVPN can connect.")
                            .dobbyFont(16)
                            .foregroundColor(.ink)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityIdentifier("vpn.setup.explanation.message")
                    }
                    DialogButton(title: "Continue", filled: true, action: model.continueVPNSetup)
                        .accessibilityIdentifier("vpn.setup.continue")
                }
                .padding(EdgeInsets(top: pt(16), leading: pt(16), bottom: pt(12), trailing: pt(16)))
                .background(Color.surface, in: buttonShape)
                .overlay(buttonShape.stroke(Color.ink, lineWidth: 1.5))
                .frame(maxWidth: 420)
                .padding(.horizontal, pt(24))
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("vpn.setup.explanation")
                .accessibilityAddTraits(.isModal)
            }
        }
    }

    private var connections: some View {
        DobbyProfileList(model: model, rowHeight: $rowHeight) { sourceFocused = false }
    }

    private func logs(footerOffset: CGFloat = 0) -> some View {
        VStack(spacing: 0) {
            Rectangle().fill(Color.ink).frame(height: 1.5)
#if os(iOS)
            if showingLogMenu && !showsInlineClear { logClearButton }
            iosLogArea(footerOffset: footerOffset)
#else
            DobbyUploadNotices(model: model, copy: copyUploadReference, announce: announce)
            DobbyLogView(
                entries: model.logEntries, following: $followingLogs, clear: model.clearRevision,
                interactive: !showingError,
                onClear: { followingLogs = true; model.clearLogs() }
            )
            .accessibilityIdentifier("Connection logs")
            .accessibilityFocused($logsFocused)
#endif
            VStack(spacing: 0) {
                logButtons
                buildLine
            }
            .background(GeometryReader { rows in
                Color.clear.preference(key: LogBottomRowsHeight.self, value: rows.size.height)
            })
            .onPreferenceChange(LogBottomRowsHeight.self) { logBottomRowsHeight = $0 }
#if os(iOS)
            // The version and its top padding leave the button row above the bottom safe edge.
            .offset(y: footerOffset)
#endif
        }
        .background(Color.surface.ignoresSafeArea(edges: .bottom))
    }

    private var logButtons: some View {
        logActions().padding(.top, controlsVerticalPadding).padding(.horizontal, pt(12))
    }

    private func logActions(inDialog: Bool = false) -> some View {
        let shareError = inDialog || !showingAutoFailure ? model.logsShareError(inDialog: inDialog) : ""
        let card = inDialog ? model.autoFailureNotice.owner : nil
        let upload = model.logUploadAction(inDialog: inDialog)
        return DobbyLogActions(canSend: upload.available, sending: upload.sending, sharing: model.exportingLogs,
                               inDialog: inDialog, shareError: shareError,
                               share: { sendLogs(fromCard: card) }, send: upload.perform)
    }

    /// The last line on screen: "doBBYVPN <version> · <commit>", not selectable.
    private var buildLine: some View {
        Text(model.buildLine)
            .dobbyFont(12)
            .foregroundColor(.muted)
            .multilineTextAlignment(.center)
            .lineLimit(1)
            .minimumScaleFactor(0.5)
            .frame(maxWidth: .infinity)
            .padding(.horizontal, pt(8))
            .padding(.top, buildLineTopPadding)
#if os(macOS)
            .padding(.bottom, pt(6))
#endif
            .accessibilityIdentifier("app.version")
    }

    private func copyUploadReference(_ text: String) -> Bool {
#if os(iOS)
        let pasteboard = UIPasteboard.general
        let textType = UTType.utf8PlainText.identifier
        let confirmationType = "org.dobbyvpn.upload-reference-copy"
        let confirmation = Data(UUID().uuidString.utf8)
        let previous = pasteboard.changeCount
        // Confirm only this write, without reading any other text on the pasteboard.
        pasteboard.setItems([[textType: text, confirmationType: confirmation]], options: [:])
        let written = pasteboard.changeCount
        let first = IndexSet(integer: 0)
        return written != previous
            && pasteboard.contains(pasteboardTypes: [textType], inItemSet: first)
            && pasteboard.contains(pasteboardTypes: [confirmationType], inItemSet: first)
            && pasteboard.data(forPasteboardType: confirmationType, inItemSet: first) == [confirmation]
            && pasteboard.changeCount == written
#else
        let pasteboard = NSPasteboard.general
        pasteboard.clearContents()
        return pasteboard.setString(text, forType: .string)
#endif
    }

    private func sendLogs(fromCard card: DobbyAutoFailureNotice.Owner?) {
#if os(iOS)
        guard exportedLogs == nil else { return }
        model.recordLogsShare(kind: "archive", phase: "requested", context: "scene=\(String(describing: scenePhase)) archive_binding=\(showingExport) menu_open=\(showingLogMenu)")
#endif
        model.prepareLogsExport(fromCard: card) { export in
#if os(macOS)
            DobbyMacSharePresenter.present(url: export.url, reportError: export.reportError)
#else
            exportedLogs = export
            showingExport = true
#endif
        }
    }

    private func removeExport() {
        guard let export = exportedLogs else { return }
        do { try FileManager.default.removeItem(at: export.url) } catch { export.reportError(error.localizedDescription) }
        exportedLogs = nil
    }
}

extension DobbyRootView {
    private var showingError: Bool { !model.visibleFailure.isEmpty }
    private var showingAutoFailure: Bool { model.showsAutoFailureDialog }

    @ViewBuilder
    private var autoFailurePopup: some View {
        if showingAutoFailure {
            DobbyAutoFailureDialog(
                dismiss: { model.autoFailureNotice.dismiss() },
                actions: { logActions(inDialog: true) },
                notices: {
                    if model.autoUploadFeedback(inDialog: true) != nil {
                        DobbyUploadNotices(model: model, copy: copyUploadReference, announce: announce,
                                           scrollsErrorText: false, uploadsOnly: true)
                    }
                })
        }
    }

    @ViewBuilder
    private var errorPopup: some View {
        let detail = model.visibleFailure
        if !detail.isEmpty {
            let loadFailed = detail == model.loadError
            GeometryReader { geometry in
              ZStack {
                Color.black.opacity(0.32).ignoresSafeArea().onTapGesture(perform: model.closeFailure)
                ScrollView(.vertical) {
                VStack(alignment: .leading, spacing: 0) {
                    HStack(spacing: pt(10)) {
                        SockIcon(holey: true).frame(width: pt(26), height: pt(32.5))
                        Text(loadFailed ? "Couldn't load the subscription" : "Something went wrong")
                            .dobbyFont(18, .semibold)
                            .foregroundColor(.ink)
                    }
                    if loadFailed {
                        Text("Check the link and whether another VPN is blocking it.")
                            .dobbyFont(14)
                            .foregroundColor(.muted)
                            .padding(.top, pt(8))
                    }
                    VStack(alignment: .leading, spacing: pt(6)) {
#if os(iOS)
                        DobbyErrorDetailView(text: errorDisplayText(detail))
                            .frame(height: min(240, max(0, geometry.size.height / 3)))
                            .layoutPriority(-1)
#else
                        ScrollView(.vertical) {
                            Text(errorDisplayText(detail))
                                .dobbyFont(11.5, design: .monospaced)
                                .foregroundColor(.ink)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .fixedSize(horizontal: false, vertical: true)
                                .background(GeometryReader { Color.clear.preference(key: ErrorDetailHeight.self, value: $0.size.height) })
                                .accessibilityIdentifier("error.detail")
                        }
                        .onPreferenceChange(ErrorDetailHeight.self) { errorDetailHeight = $0 }
                        // Sized to the text itself up to a cap; past that it scrolls instead of
                        // reserving a fixed block that is mostly empty for a short error.
                        .frame(height: min(errorDetailHeight, min(240, max(0, geometry.size.height / 3))))
                        .accessibilityIdentifier("error.detail.scroll")
                        .layoutPriority(-1)
#endif
                        DobbyErrorCopyButton(detail: detail, onObservation: model.recordErrorCopy)
                            .id(detail)
                    }
                    .padding(.horizontal, pt(10))
                    .padding(.vertical, pt(8))
                    .overlay(RoundedRectangle(cornerRadius: pt(6)).stroke(Color.rule, lineWidth: 1))
                    .padding(.top, pt(10))
                    reconnectLine(identifier: "failure.reconnect", top: pt(10))
                    Group {
                        if sizeCategory.isAccessibilityCategory {
                            VStack(spacing: pt(8)) { failureActions(loadFailed: loadFailed) }
                        } else {
                            HStack(spacing: pt(8)) { failureActions(loadFailed: loadFailed) }
                        }
                    }
                    .padding(.top, pt(14))
                }
                .padding(EdgeInsets(top: pt(16), leading: pt(16), bottom: pt(12), trailing: pt(16)))
                .background(Color.surface, in: buttonShape)
                .overlay(buttonShape.stroke(Color.ink, lineWidth: 1.5))
                .frame(maxWidth: 420)
                .padding(.horizontal, pt(24))
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("error.dialog")
                .accessibilityValue(model.status)
                .accessibilityAddTraits(.isModal)
#if os(macOS)
                // Center short dialogs while keeping tall content scrollable.
                .frame(maxWidth: .infinity, minHeight: max(0, geometry.size.height - pt(24)), alignment: .center)
#endif
                }
                .frame(maxHeight: max(0, geometry.size.height - pt(24)))
                .accessibilityIdentifier("error.dialog.scroll")
              }
            }
        }
    }

    /// One quiet line "before → with VPN" under the main button while a
    /// connection attempt is live. The arrow sits in the middle; a long address
    /// (IPv6) wraps inside its own half.
    @ViewBuilder
    private var publicIPLine: some View {
        if let publicIP = model.snapshot.publicIP {
            HStack(spacing: pt(6)) {
                publicIPValue("Before connection", publicIP.before, identifier: "connection.ip.before")
                    .frame(maxWidth: .infinity, alignment: .trailing)
                    .multilineTextAlignment(.trailing)
                Text("→").accessibilityHidden(true)
                publicIPValue("With VPN", publicIP.after, identifier: "connection.ip.after")
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .multilineTextAlignment(.leading)
            }
            .dobbyFont(13, design: .monospaced)
            .foregroundColor(.muted)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("connection.ip")
        }
    }

    private func publicIPValue(_ label: String, _ measurement: DobbyPublicIPMeasurement, identifier: String) -> some View {
        Text(publicIPDisplay(measurement))
            .accessibilityIdentifier(identifier)
            .accessibilityLabel("\(label): \(publicIPSpoken(measurement))")
    }

    /// "Reconnecting in 15 s…" counting down, or "Reconnecting…", next to Retry
    /// and Stop while the service reconnects a FAILED connection.
    @ViewBuilder
    private func reconnectLine(identifier: String, top: CGFloat = 0) -> some View {
        if model.reconnectText(now: Date()) != nil {
            TimelineView(.periodic(from: .now, by: 1)) { context in
                Text(model.reconnectText(now: context.date) ?? "")
                    .dobbyFont(13)
                    .foregroundColor(.muted)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier(identifier)
            }
            .padding(.top, top)
        }
    }

    @ViewBuilder
    private func failureActions(loadFailed: Bool) -> some View {
        DialogButton(title: "Close", filled: false, action: model.closeFailure)
            .accessibilityIdentifier("error.close")
        if model.canRetryActiveSelection {
            DialogButton(title: "Retry", filled: true, action: model.retryActiveSelection)
                .accessibilityIdentifier("connection.retry")
        }
        if model.canStop {
            DialogButton(title: "Stop", filled: false, action: model.stop)
                .accessibilityIdentifier("failure.stop")
        }
        if loadFailed {
            DialogButton(title: "Retry", filled: true) { model.retryLoad() }
                .accessibilityIdentifier("subscription.retry")
        }
    }

    private func announceStatus(_ status: String) {
        if canAnnounce { announce(status) }
    }

    /// The upload number is announced once, as soon as it can be heard.
    private func announceUpload() {
        model.announceUpload(audible: canAnnounce, post: announce)
        model.announceSubscription(audible: canAnnounce, post: announce)
    }

    private var canAnnounce: Bool {
#if os(macOS)
        scenePhase == .active || NSApp.isActive
#else
        scenePhase == .active
#endif
    }

    private func announce(_ text: String) {
        postAccessibilityAnnouncement(text, polite: false)
    }

    private func postAccessibilityAnnouncement(_ text: String, polite: Bool) {
#if os(iOS)
        if polite {
            let announcement = NSAttributedString(string: text, attributes: [.accessibilitySpeechQueueAnnouncement: true])
            UIAccessibility.post(notification: .announcement, argument: announcement)
        } else {
            UIAccessibility.post(notification: .announcement, argument: text)
        }
#elseif os(macOS)
        // Without a main or key window the app itself carries the announcement.
        let element: Any = NSApp.mainWindow ?? NSApp.keyWindow ?? NSApp
        NSAccessibility.post(element: element, notification: .announcementRequested, userInfo: [
            .announcement: text,
            .priority: (polite ? NSAccessibilityPriorityLevel.low : .medium).rawValue,
        ])
#endif
    }
}

#if os(iOS)
// At AX5 the subscription field and the action row can exhaust the height
// budget. Let the controls scroll while the journal floor and footer fit below.
private struct CompactAX5ControlsViewport: ViewModifier {
    let scrolls: Bool

    func body(content: Content) -> some View {
        if scrolls {
            ScrollView { content }
        } else {
            content
        }
    }
}

private extension DobbyRootView {
    var logClearButton: some View {
        // The double-tap panel holds only Clear.
        Button("Clear") { showingLogMenu = false; model.clearLogs() }
            .accessibilityIdentifier("logs.clear")
            .frame(maxWidth: .infinity)
            .padding()
            .background(Color.surface)
    }

    func iosLogArea(footerOffset: CGFloat) -> some View {
        GeometryReader { area in
            iosLogViewport(size: area.size, footerOffset: footerOffset)
        }
        .frame(minHeight: DobbyLogAreaHeight.minimum(
            for: model, usesQueue: sizeCategory == .large, compact: usesCompactUploadNotices, clear: showsInlineClear
        ))
        .background(GeometryReader { area in
            Color.clear.preference(key: UploadLayoutSpaceKey.self, value: UploadLayoutSpace(log: area.size.height))
        })
    }

    private func iosLogViewport(size: CGSize, footerOffset: CGFloat) -> some View {
        let noticeWidth = usesCompactUploadNotices ? size.width * 0.55 : 0
        return VStack(spacing: 0) {
            if !usesCompactUploadNotices { inlineUploadNotices(areaHeight: size.height) }
            iosJournal(footerOffset: footerOffset)
        }
        .padding(.leading, noticeWidth)
        .overlay(alignment: .leading) {
            if usesCompactUploadNotices {
                DobbyCompactUploadViewport(model: model, copy: copyUploadReference, announce: announce)
                    .frame(width: noticeWidth, height: size.height)
            }
        }
    }

    private func inlineUploadNotices(areaHeight: CGFloat) -> some View {
        DobbyInlineUploadViewport(areaHeight: areaHeight, showsClear: showsInlineClear) {
            VStack(spacing: 0) {
                if showsInlineClear { logClearButton }
                DobbyUploadNotices(model: model, copy: copyUploadReference, announce: announce,
                                   showNoticeStartsFirst: showNoticeStartsFirst)
            }
            .background(GeometryReader { content in
                Color.clear.preference(key: LogActionsHeight.self, value: content.size.height)
            })
            if sizeCategory != .large && model.showsDiagnosticStorageWarning {
                DobbyDiagnosticStorageNotice(dismiss: model.dismissDiagnosticStorageWarning)
            }
        }
        .accessibilityIdentifier("logs.actions.viewport")
        .onPreferenceChange(LogActionsHeight.self) { logActionsHeight = $0 }
    }

    private func iosJournal(footerOffset: CGFloat) -> some View {
        DobbyLogView(entries: model.logEntries, clear: model.clearRevision,
                     footerClearance: sizeCategory == .large ? pt(8) + footerOffset : 0,
                     onTailExtensionChange: { logTailExtension = $0 },
                     onShowMenu: { showingLogMenu.toggle() }, onClear: model.clearLogs)
            .accessibilityIdentifier("Connection logs")
            .accessibilityFocused($logsFocused)
            .frame(minHeight: DobbyLogAreaHeight.minimumJournal, maxHeight: .infinity)
            .padding(.bottom, sizeCategory == .large ? -logTailExtension : 0)
    }
}
#endif

private struct SavedProfilesBorderButton: View {
    var captionSize: CGFloat? = nil
    var captionHeight: CGFloat? = nil
    var lastUpdatedDate: () async -> Date?
    @Environment(\.locale) private var locale
    @Environment(\.timeZone) private var timeZone
    @State private var showingDetails = false
    @State private var date: Date?

    var body: some View {
        Button {
            Task {
                date = await lastUpdatedDate()
                showingDetails = true
            }
        } label: {
            Text("Saved profiles")
                .font(captionSize.map { .system(size: $0, weight: .semibold) } ?? .caption.weight(.semibold))
                .lineLimit(1)
                .frame(height: captionHeight)
                .foregroundColor(.muted)
                .padding(.horizontal, pt(5))
                .background(Color.surface, in: RoundedRectangle(cornerRadius: pt(3)))
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("configuration.offline")
        .accessibilityHint("Shows when the subscription was last updated")
        .alert("Last updated", isPresented: $showingDetails) {
            Button("OK", role: .cancel) {}
        } message: {
            if let date {
                Text(date.formatted(Date.FormatStyle(date: .abbreviated, time: .shortened,
                                                      locale: locale, timeZone: timeZone)))
            } else {
                Text("Unavailable")
            }
        }
    }
}

private struct SubscriptionRefreshButton: View {
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    let running: Bool
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            TimelineView(.animation(minimumInterval: 1.0 / 30, paused: !running || reduceMotion)) { tick in
                let turn = tick.date.timeIntervalSinceReferenceDate.truncatingRemainder(dividingBy: 1)
                Image(systemName: "arrow.clockwise")
#if os(iOS)
                    .font(.system(size: 21, weight: .semibold))
                    .frame(width: 46, height: 44)
#else
                    .font(.system(size: 18, weight: .semibold))
                    .frame(width: 38, height: 34)
#endif
                    .rotationEffect(.degrees(running && !reduceMotion ? turn * 360 : 0))
                    .foregroundColor(.ink)
                    .opacity(running && reduceMotion ? 0.5 : 1)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(running)
        .accessibilityLabel("Refresh subscription")
        .accessibilityValue(running ? "In progress" : "")
        .accessibilityIdentifier("subscription.refresh")
#if os(macOS)
        .help("Refresh subscription")
#endif
    }
}


private struct PlainPasteButton: View {
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Text("Paste")
                .dobbyFont(14, .semibold)
                .foregroundColor(.surface)
                .padding(.horizontal, pt(14))
                .frame(minHeight: pt(34))
                .background(Color.ink, in: RoundedRectangle(cornerRadius: pt(6)))
        }
        .buttonStyle(.plain)
    }
}

private struct ErrorDetailHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

/// Limit presentation work without changing the original copied diagnostic.
func errorDisplayText(_ raw: String) -> String {
    let scalars = raw.unicodeScalars
    guard scalars.count > 32_768 else { return raw }
    return String(String.UnicodeScalarView(scalars.prefix(32_768))) + "\n[Display truncated; Copy includes the complete error.]"
}

struct ErrorCopyObservation {
    let phase: String
    let scalarCount: Int
    let utf8Count: Int
    let changeCount: Int
    let accepted: Bool?
}

@MainActor
private struct DobbyErrorCopyButton: View {
    let detail: String
    let onObservation: (ErrorCopyObservation) -> Void
    @StateObject private var confirmation = DobbyErrorCopyConfirmation()

    var body: some View {
        Button {
            copyError(detail) { observation in
                onObservation(observation)
                confirmation.observe(observation)
            }
        } label: {
            Text("Copy")
                .underline()
                .opacity(confirmation.isCopied ? 0 : 1)
                .overlay {
                    if confirmation.isCopied {
                        Image(systemName: "checkmark").accessibilityHidden(true)
                    }
                }
                .dobbyFont(12, .semibold)
                .foregroundColor(.ink)
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("error.copy")
        .accessibilityLabel(confirmation.isCopied ? "Copied" : "Copy")
        .onDisappear { confirmation.reset() }
    }
}

#if os(macOS)
func copyError(_ text: String, to pasteboard: NSPasteboard = .general,
               onObservation: (ErrorCopyObservation) -> Void = { _ in }) {
    let scalarCount = text.unicodeScalars.count
    let utf8Count = text.utf8.count
    onObservation(ErrorCopyObservation(phase: "requested", scalarCount: scalarCount, utf8Count: utf8Count,
                                       changeCount: pasteboard.changeCount, accepted: nil))
    pasteboard.clearContents()
    let accepted = pasteboard.setString(text, forType: .string)
    onObservation(ErrorCopyObservation(phase: "completed", scalarCount: scalarCount, utf8Count: utf8Count,
                                       changeCount: pasteboard.changeCount, accepted: accepted))
}
#elseif os(iOS)
func copyError(_ text: String, onObservation: (ErrorCopyObservation) -> Void = { _ in }) {
    let pasteboard = UIPasteboard.general
    let scalarCount = text.unicodeScalars.count
    let utf8Count = text.utf8.count
    onObservation(ErrorCopyObservation(phase: "requested", scalarCount: scalarCount, utf8Count: utf8Count,
                                       changeCount: pasteboard.changeCount, accepted: nil))
    pasteboard.string = text
    onObservation(ErrorCopyObservation(phase: "completed", scalarCount: scalarCount, utf8Count: utf8Count,
                                       changeCount: pasteboard.changeCount, accepted: nil))
}
#endif

private extension View {
    func importConfirmation(_ model: DobbySessionViewModel) -> some View {
        alert("Replace subscription?", isPresented: Binding(
            get: { model.pendingImport != nil },
            // Both buttons act on their own, and the binding may be reset before the tapped action runs.
            set: { _ in }
        )) {
            Button("Replace") { model.confirmImport() }
            Button("Cancel", role: .cancel) { model.cancelImport() }
        } message: {
            let source = model.pendingImport ?? ""
            Text("\(URLComponents(string: source)?.host ?? "")\n\n\(source)\n\nThe saved subscription and the log upload address will be replaced.")
        }
    }
}
