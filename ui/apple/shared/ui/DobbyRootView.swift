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
    @FocusState private var sourceFocused: Bool
    @State private var canPaste = false
    @State private var followingLogs = true
    @State private var exportedLogsURL: URL?
    @State private var showingExport = false
    @State private var showingLogMenu = false
    @State private var rowHeight: CGFloat = 0
    @State private var errorDetailHeight: CGFloat = 240
    @State private var logBottomRowsHeight: CGFloat = 0
#if os(iOS)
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
                VStack(spacing: pt(8)) {
                    subscriptionField
                    if !model.snapshot.offlineAcceptedAt.isEmpty {
                        Text("Using saved profiles from \(model.snapshot.offlineAcceptedAt)")
                            .font(.caption)
                            .accessibilityIdentifier("configuration.offline")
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
                    publicIPLine
                    reconnectLine(identifier: "connection.reconnect")
                    connections
                        .frame(minHeight: pt(72), maxHeight: profileTrayLimit(geometry.size.height - logBottomRowsHeight))
#if os(iOS)
                        .background(GeometryReader { tray in
                            Color.clear.preference(key: UploadLayoutSpaceKey.self, value: UploadLayoutSpace(tray: tray.size.height))
                        })
#endif
                        .padding(.top, pt(8))
                }
                .padding(.horizontal, pt(12))
                .padding(.top, pt(8))
                .padding(.bottom, pt(12))
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("Connection controls")
                // The controls, with the profile list up to its four rows, take
                // their height first; the log below gets what is left, so the
                // public IP line costs log height, not profile rows.
                .layoutPriority(1)
#if os(iOS)
                let footerOffset = sizeCategory == .large && geometry.safeAreaInsets.bottom >= pt(34) ? pt(5) : 0
                logs(footerOffset: footerOffset).frame(maxHeight: .infinity)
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
        .disabled(showingError || model.vpnSetupExplanationVisible)
        .accessibilityHidden(showingError || model.vpnSetupExplanationVisible)
        .background(Color.paper.ignoresSafeArea().onTapGesture { sourceFocused = false })
        .ignoresSafeArea(.keyboard)
        .overlay { errorPopup }
        .overlay { vpnSetupExplanation }
        .onChange(of: model.uploadResult?.reference) { reference in
            // The line appears without taking focus; VoiceOver hears the number, and
            // after Close focus returns to the logs.
            if reference != nil { announceUpload() } else { logsFocused = true }
        }
        .preferredColorScheme(.light)
#if os(macOS)
        .frame(minWidth: 320, minHeight: 460)
        .navigationTitle("doBBYVPN")
#endif
        .onAppear { model.setLogsVisible(true); refreshClipboard() }
        .onDisappear { model.setLogsVisible(false) }
        .onChange(of: model.status) { announceStatus($0) }
        .onChange(of: showingError) { if $0 { sourceFocused = false } else { announceUpload() } }
        // A number that finished behind a dialog is announced once the dialog closes.
        .onChange(of: model.pendingImport == nil) { if $0 { announceUpload() } }
        .onChange(of: model.vpnSetupExplanationVisible) { if !$0 { announceUpload() } }
        .onChange(of: scenePhase) { phase in
            model.setLogsVisible(phase == .active)
            refreshClipboard()
            announceUpload()
        }
#if os(macOS)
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
            if let url = exportedLogsURL {
                DobbyShareSheet(url: url) {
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

    private func profileTrayLimit(_ height: CGFloat) -> CGFloat {
        let usualLimit = trayHeight(height)
#if os(iOS)
        let needsRoomForUploadError = sizeCategory == .large && !model.uploadError.isEmpty
            && logActionsHeight > 0 && uploadLayoutSpace.tray > 0 && uploadLayoutSpace.log > 0
        if adjustsForUploadNotices || needsRoomForUploadError {
            return uploadLayoutSpace.profileLimit(usual: usualLimit, noticeHeight: logActionsHeight,
                                                   minimumTray: pt(72), minimumLog: pt(60))
        }
#endif
        return usualLimit
    }

#if os(iOS)
    private var adjustsForUploadNotices: Bool {
        sizeCategory.isAccessibilityCategory && (model.uploadResult != nil || !model.uploadError.isEmpty)
            && logActionsHeight > 0 && uploadLayoutSpace.tray > 0 && uploadLayoutSpace.log > 0
    }

    private var showNoticeStartsFirst: Bool {
        adjustsForUploadNotices
            && logActionsHeight > uploadLayoutSpace.noticeCapacity(minimumTray: pt(72), minimumLog: pt(60))
    }
#endif

    private var subscriptionField: some View {
        let showPaste = model.sourceText.isEmpty && !model.loading
        return HStack(spacing: pt(8)) {
            ZStack(alignment: .leading) {
                if model.sourceText.isEmpty {
                    Text("Subscription URL")
                        .dobbyFont(15)
                        .foregroundColor(.muted)
                        .lineLimit(1)
                        .accessibilityHidden(true)
                }
                TextField("", text: sourceBinding)
                    .textFieldStyle(.plain)
                    .dobbyFont(15)
                    .foregroundColor(.ink)
                    .focused($sourceFocused)
                    .accessibilityIdentifier("Connection configuration")
                    .accessibilityLabel("Subscription URL")
#if os(iOS)
                    .keyboardType(.URL)
                    .textInputAutocapitalization(.never)
                    .autocorrectionDisabled()
                    .submitLabel(.done)
#endif
            }
            if model.loading {
                Text("Loading…").dobbyFont(13).foregroundColor(.muted)
            } else if showPaste {
                pasteButton
            }
        }
        .padding(.leading, pt(12))
        .padding(.trailing, showPaste ? pt(5) : pt(12))
        .frame(minHeight: pt(44))
        .background(Color.surface, in: RoundedRectangle(cornerRadius: pt(8)))
        .overlay(RoundedRectangle(cornerRadius: pt(8)).stroke(Color.ink, lineWidth: 1.5))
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

    private var sourceBinding: Binding<String> {
        Binding(get: { model.sourceText }, set: { model.sourceChanged($0) })
    }

    @ViewBuilder
    private var mainButton: some View {
        // While macOS waits for System Settings approval, Stop stays next to the main button.
        if approval.pending || model.snapshot.vpnActive && model.snapshot.state == "FAILED" && model.snapshot.canRetry {
            // Retry and Stop share one row, 2:1 as Android's weights 1 and 0.5. A hidden
            // copy of the Retry title sets the row height, so larger text grows the row;
            // both titles stay on one line, so the copy's width does not change the height.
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
                .overlay(buttonShape.stroke(outlined ? Color.ink : .rule, lineWidth: filled ? 0 : outlined ? 2 : 1.5))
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
            if showingLogMenu {
                // Send over… and Upload are buttons under the log; the double-tap panel holds only Clear.
                Button("Clear") { showingLogMenu = false; model.clearLogs() }
                    .accessibilityIdentifier("logs.clear")
                    .frame(maxWidth: .infinity)
                    .padding()
                    .background(Color.surface)
            }
            GeometryReader { geometry in
                VStack(spacing: 0) {
                    // The upload result and errors can grow with Dynamic Type.
                    // Scroll them within the space left after reserving real log
                    // content, rather than pushing the connection controls off screen.
                    uploadNoticeViewport {
                        DobbyUploadNotices(model: model, copy: copyUploadReference, announce: announce,
                                           showNoticeStartsFirst: showNoticeStartsFirst)
                            .background(GeometryReader { content in
                                Color.clear.preference(key: LogActionsHeight.self, value: content.size.height)
                            })
                    }
                    .frame(height: min(logActionsHeight, max(0, geometry.size.height - pt(60))))
                    .accessibilityIdentifier("logs.actions.viewport")
                    .onPreferenceChange(LogActionsHeight.self) { logActionsHeight = $0 }
                    DobbyLogView(entries: model.logEntries, clear: model.clearRevision,
                                 footerClearance: sizeCategory == .large ? pt(8) + footerOffset : 0,
                                 onTailExtensionChange: { logTailExtension = $0 },
                                 onShowMenu: { showingLogMenu.toggle() }, onClear: model.clearLogs)
                        .accessibilityIdentifier("Connection logs")
                        .accessibilityFocused($logsFocused)
                        .frame(minHeight: pt(60), maxHeight: .infinity)
                        .padding(.bottom, sizeCategory == .large ? -logTailExtension : 0)
                }
            }
            .frame(minHeight: pt(60))
            .background(GeometryReader { area in
                Color.clear.preference(key: UploadLayoutSpaceKey.self, value: UploadLayoutSpace(log: area.size.height))
            })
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

#if os(iOS)
    @ViewBuilder
    private func uploadNoticeViewport<Content: View>(@ViewBuilder content: () -> Content) -> some View {
        if sizeCategory == .large {
            // The error text is the only scrollable part of the notices at this size.
            content()
                .fixedSize(horizontal: false, vertical: true)
                .frame(minHeight: 0, maxHeight: .infinity, alignment: .top)
                .clipped()
        } else {
            ScrollView { content() }
        }
    }
#endif

    /// Send over… and, when the configuration allows it, Upload: one row under the log.
    /// Upload is hidden rather than disabled when it is not allowed.
    private var logButtons: some View {
        HStack(spacing: pt(8)) {
            DobbyLogButton(title: "Send over…", symbol: "square.and.arrow.up",
                           label: "Send logs over…", id: "logs.share", action: sendLogs)
            if model.snapshot.logsUploadAvailable {
                DobbyLogButton(title: model.uploading ? "Uploading…" : "Upload", symbol: "icloud.and.arrow.up",
                               label: model.uploading ? "Uploading logs" : "Upload logs",
                               id: "logs.upload", uploading: model.uploading, action: model.startLogsUpload)
            }
        }
        .padding(.top, pt(8))
        .padding(.horizontal, pt(12))
    }

    /// The last line on screen: "doBBYVPN <version> · <commit>", not selectable.
    private var buildLine: some View {
        Text(model.buildLine)
            .dobbyFont(12)
            .foregroundColor(.muted)
            .multilineTextAlignment(.center)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity)
            .padding(.horizontal, pt(8))
            .padding(.top, pt(5))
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

    private func sendLogs() {
#if os(iOS)
        model.recordLogsShare(kind: "archive", phase: "requested", context: "scene=\(String(describing: scenePhase)) archive_binding=\(showingExport) menu_open=\(showingLogMenu)")
#endif
        model.prepareLogsExport { url in
#if os(macOS)
            DobbyMacSharePresenter.present(url: url, reportError: model.reportLogsError)
#else
            exportedLogsURL = url
            showingExport = true
#endif
        }
    }

    private func removeExport() {
        guard let url = exportedLogsURL else { return }
        do { try FileManager.default.removeItem(at: url) } catch { model.reportLogsError(error.localizedDescription) }
        exportedLogsURL = nil
    }
}

extension DobbyRootView {
    private var showingError: Bool { !model.visibleFailure.isEmpty }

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
    }

    private var canAnnounce: Bool {
#if os(macOS)
        scenePhase == .active || NSApp.isActive
#else
        scenePhase == .active
#endif
    }

    private func announce(_ text: String) {
#if os(iOS)
        UIAccessibility.post(notification: .announcement, argument: text)
#elseif os(macOS)
        // Without a main or key window the app itself carries the announcement.
        let element: Any = NSApp.mainWindow ?? NSApp.keyWindow ?? NSApp
        NSAccessibility.post(element: element, notification: .announcementRequested, userInfo: [
            .announcement: text, .priority: NSAccessibilityPriorityLevel.medium.rawValue,
        ])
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

private struct LogBottomRowsHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

#if os(iOS)
struct UploadLayoutSpace: Equatable {
    var tray: CGFloat = 0
    var log: CGFloat = 0

    // The total does not change when the tray gives height to the log area.
    func noticeCapacity(minimumTray: CGFloat, minimumLog: CGFloat) -> CGFloat {
        max(0, tray + log - minimumTray - minimumLog)
    }

    func profileLimit(usual: CGFloat, noticeHeight: CGFloat, minimumTray: CGFloat, minimumLog: CGFloat) -> CGFloat {
        min(usual, max(minimumTray, tray + log - minimumLog - noticeHeight))
    }
}

private struct UploadLayoutSpaceKey: PreferenceKey {
    static var defaultValue = UploadLayoutSpace()
    static func reduce(value: inout UploadLayoutSpace, nextValue: () -> UploadLayoutSpace) {
        let next = nextValue()
        value.tray = max(value.tray, next.tray)
        value.log = max(value.log, next.log)
    }
}

private struct LogActionsHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}
#endif

private struct ErrorDetailHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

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
private struct DobbyReturnShortcut: ViewModifier {
    let enabled: Bool

    @ViewBuilder
    func body(content: Content) -> some View {
        if enabled { content.keyboardShortcut(.return, modifiers: .command) } else { content }
    }
}

/// A permission the user has to give: one sentence above the main button and, for
/// the iOS VPN permission, the technical detail only behind Copy.
private struct DobbyPermissionNotice: View {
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

private struct DialogButton: View {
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
