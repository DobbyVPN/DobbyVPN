import SwiftUI

struct DobbyUploadNotices: View {
#if os(iOS)
    @Environment(\.sizeCategory) private var sizeCategory
#endif
    @ObservedObject var model: DobbySessionViewModel
    let copy: (String) -> Bool
    let announce: (String) -> Void
    var showNoticeStartsFirst = false
    var scrollsErrorText = true

    var body: some View {
        VStack(spacing: 0) {
#if os(iOS)
            if sizeCategory == .large {
                ForEach(model.logEvents) { event in
                    notice(event)
                        .background(GeometryReader { row in
                            Color.clear.preference(key: LogEventHeights.self, value: [event.id: row.size.height])
                        })
                }
                .onPreferenceChange(LogEventHeights.self) { model.fitLogEvents($0) }
            } else {
                currentUpload
                if let event = model.subscriptionNotice { notice(event) }
            }
#else
            ForEach(model.logEvents) { event in
                notice(event)
            }
#endif
        }
        .frame(maxWidth: .infinity)
    }

    @ViewBuilder
    private func notice(_ event: DobbyLogEvent) -> some View {
        switch event.content {
        case .storage:
#if os(iOS)
            if model.showsDiagnosticStorageWarning {
                DobbyDiagnosticStorageNotice { model.closeLogEvent(event) }
            }
#else
            EmptyView()
#endif
        case .success(let reference):
            successNotice(reference) { model.closeLogEvent(event) }
        case .failure(let message):
            failureNotice(message) { model.closeLogEvent(event) }
        case .subscription(let message, let failed):
            DobbyLogNotice(style: failed ? .failure : .success) {
                Text(message)
                    .dobbyFont(14, .semibold)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("subscription.notice")
            } actions: {
                DobbyLogNoticeButton(symbol: "xmark", label: "Dismiss notification",
                                     id: "subscription.notice.close") { model.closeLogEvent(event) }
            }
        }
    }

    @ViewBuilder
    private var currentUpload: some View {
        if !showNoticeStartsFirst { errorNotice }
        if let result = model.uploadResult {
            successNotice(result.reference, close: model.closeUploadResult)
        }
        if showNoticeStartsFirst { errorNotice }
    }

    private func successNotice(_ reference: String, close: @escaping () -> Void) -> some View {
        DobbyLogNotice(style: .success) {
            VStack(alignment: .leading, spacing: pt(2)) {
                Text("Logs uploaded")
                    .dobbyFont(15, .semibold)
                    .accessibilityHidden(true)
                Text(reference)
                    .dobbyFont(12, design: .monospaced)
                    .lineLimit(1)
#if os(iOS)
                    .minimumScaleFactor(sizeCategory == .large ? 0.8 : 1)
#endif
                    .truncationMode(.tail)
                    .accessibilityLabel("Logs uploaded")
                    .accessibilityValue(Text(reference))
                    .accessibilityIdentifier("logs.upload.result")
            }
        } actions: {
            DobbyLogNoticeCopyButton(label: "Copy upload number", id: "logs.upload.copy",
                                     copy: { copy(reference) },
                                     announce: { announce("Upload ID copied") })
                .id(reference)
            DobbyLogNoticeButton(symbol: "xmark", label: "Close upload result",
                                 id: "logs.upload.close", action: close)
        }
    }

    @ViewBuilder
    private var errorNotice: some View {
        if !model.uploadError.isEmpty {
            failureNotice(model.uploadError, close: model.dismissUploadError)
        }
    }

    private func failureNotice(_ message: String, close: @escaping () -> Void) -> some View {
        DobbyLogNotice(style: .failure, alignment: showNoticeStartsFirst ? .top : .center) {
            uploadErrorText(message)
        } actions: {
#if os(iOS)
            DobbyLogNoticeCopyButton(label: "Copy upload error", id: "logs.upload.error.copy",
                                     copy: { copy(message) },
                                     announce: { announce("Upload error copied") })
                .id(message)
#endif
            DobbyLogNoticeButton(symbol: "xmark", label: "Close upload error",
                                 id: "logs.upload.error.close", action: close)
        }
    }

    @ViewBuilder
    private func uploadErrorText(_ message: String) -> some View {
#if os(iOS)
        if sizeCategory == .large && scrollsErrorText {
            DobbyScrollableUploadError(message: message)
                .id(message)
        } else {
            fullUploadErrorText(message)
        }
#else
        fullUploadErrorText(message)
#endif
    }

    private func fullUploadErrorText(_ message: String) -> some View {
        Text(message)
            .dobbyFont(13)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityIdentifier("logs.upload.error")
    }
}

#if os(iOS)
private struct LogEventHeights: PreferenceKey {
    static let defaultValue: [UUID: CGFloat] = [:]
    static func reduce(value: inout [UUID: CGFloat], nextValue: () -> [UUID: CGFloat]) {
        value.merge(nextValue(), uniquingKeysWith: max)
    }
}

struct DobbyDiagnosticStorageNotice: View {
    let dismiss: () -> Void

    var body: some View {
        DobbyLogNotice(style: .storageWarning) {
            VStack(alignment: .leading, spacing: pt(2)) {
                Text("Couldn't save diagnostics")
                    .dobbyFont(15, .semibold)
                Text("Free up some space on your iPhone.")
                    .dobbyFont(13)
            }
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("diagnostics.storage-full")
        } actions: {
            DobbyLogNoticeButton(symbol: "xmark", label: "Close diagnostic storage warning",
                                 id: "diagnostics.storage-full.close", action: dismiss)
        }
    }
}
#endif

struct DobbyLogNoticeStyle {
    let symbol: String
    let fill: Color
    let ink: Color
    let separator: Color

    static let success = Self(
        symbol: "checkmark.circle",
        fill: Color(red: 228.0 / 255, green: 239.0 / 255, blue: 229.0 / 255),
        ink: Color(red: 24.0 / 255, green: 77.0 / 255, blue: 51.0 / 255),
        separator: Color(red: 181.0 / 255, green: 202.0 / 255, blue: 186.0 / 255)
    )
#if os(iOS)
    static let storageWarning = Self(
        symbol: "exclamationmark.triangle",
        fill: Color(red: 255.0 / 255, green: 240.0 / 255, blue: 206.0 / 255),
        ink: Color(red: 112.0 / 255, green: 69.0 / 255, blue: 9.0 / 255),
        separator: Color(red: 224.0 / 255, green: 197.0 / 255, blue: 143.0 / 255)
    )
#endif
    static let failure = Self(
        symbol: "exclamationmark.circle",
        fill: Color(red: 252.0 / 255, green: 229.0 / 255, blue: 222.0 / 255),
        ink: Color(red: 135.0 / 255, green: 47.0 / 255, blue: 38.0 / 255),
        separator: Color(red: 230.0 / 255, green: 186.0 / 255, blue: 176.0 / 255)
    )
}

/// A stackable row above the log. Each caller owns its content, actions and dismissal.
struct DobbyLogNotice<Content: View, Actions: View>: View {
    let style: DobbyLogNoticeStyle
    var alignment: VerticalAlignment = .center
    @ViewBuilder let content: () -> Content
    @ViewBuilder let actions: () -> Actions

    var body: some View {
        VStack(spacing: 0) {
            HStack(alignment: alignment, spacing: 0) {
                Image(systemName: style.symbol)
                    .font(.system(size: pt(22), weight: .medium))
                    .padding(.trailing, pt(8))
                    .accessibilityHidden(true)
                content()
                    .frame(maxWidth: .infinity, alignment: .leading)
                actions()
            }
            .foregroundColor(style.ink)
            .padding(.vertical, pt(2))
            .padding(.leading, pt(12))
            .padding(.trailing, pt(4))
            Rectangle().fill(style.separator).frame(height: 1)
        }
        .background(style.fill)
        .accessibilityElement(children: .contain)
    }
}

struct DobbyLogNoticeButton: View {
    let symbol: String
    let label: String
    let id: String
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: symbol)
                .font(.system(size: pt(18), weight: .medium))
                .frame(width: pt(44), height: pt(44))
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(label)
        .accessibilityIdentifier(id)
    }
}

@MainActor
struct DobbyLogNoticeCopyButton: View {
    let label: String
    let id: String
    let copy: () -> Bool
    let announce: () -> Void
    @StateObject private var confirmation = DobbyCopyConfirmation()

    var body: some View {
        DobbyLogNoticeButton(symbol: confirmation.isCopied ? "checkmark" : "doc.on.doc", label: label, id: id) {
            confirmation.performCopy(copy, announce: announce)
        }
        .accessibilityValue(confirmation.isCopied ? "Copied" : "")
        .onDisappear { confirmation.reset() }
    }
}

struct DobbyLogButton: View {
    let title: String
    let symbol: String
    let label: String
    let id: String
    var uploading = false
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: pt(7)) {
                Group {
                    if uploading {
                        ProgressView()
                            .progressViewStyle(.circular)
                            .controlSize(.small)
                            .tint(.muted)
                    } else {
                        Image(systemName: symbol)
                            .font(.system(size: pt(18), weight: .medium))
                    }
                }
                .frame(width: pt(20))
                .accessibilityHidden(true)
                Text(title)
                    .dobbyFont(16, .semibold)
                    .lineLimit(1)
                    .minimumScaleFactor(0.6)
            }
            .foregroundColor(uploading ? .muted : .ink)
            .padding(.horizontal, pt(4))
            .frame(maxWidth: .infinity, minHeight: pt(46))
            .background(Color.surface, in: buttonShape)
            .overlay(buttonShape.stroke(uploading ? Color.rule : .ink, lineWidth: 1.5))
            .contentShape(buttonShape)
        }
        .buttonStyle(.plain)
        .disabled(uploading)
        .accessibilityLabel(label)
        .accessibilityIdentifier(id)
    }
}

enum DobbyLogAreaHeight {
    static let minimumJournal = pt(60)

    @MainActor
    static func hasNotices(for model: DobbySessionViewModel, usesQueue: Bool) -> Bool {
        if usesQueue { return !model.logEvents.isEmpty }
        return model.showsDiagnosticStorageWarning || model.uploadResult != nil || !model.uploadError.isEmpty
            || model.subscriptionNotice != nil
    }

    @MainActor
    static func minimum(for model: DobbySessionViewModel, usesQueue: Bool, compact: Bool, clear: Bool) -> CGFloat {
        minimum(inlineActions: !compact && (clear || hasNotices(for: model, usesQueue: usesQueue)))
    }

    static func minimum(inlineActions: Bool) -> CGFloat {
        // Leave room to scroll a full 44 pt action with its row insets and separator.
        minimumJournal + (inlineActions ? pt(49) : 0)
    }

    static func noticeViewport(in area: CGFloat, content: CGFloat) -> CGFloat {
        min(content, max(0, area - minimumJournal))
    }
}

#if os(iOS)
struct DobbyInlineUploadViewport<Content: View>: View {
    private enum Anchor { case top }

    let areaHeight: CGFloat
    let showsClear: Bool
    @ViewBuilder let content: () -> Content
    @State private var contentHeight: CGFloat = 0

    var body: some View {
        ScrollViewReader { reader in
            noticeScrollView
                .onChange(of: showsClear) { visible in
                    if visible { reader.scrollTo(Anchor.top, anchor: .top) }
                }
        }
        .frame(height: DobbyLogAreaHeight.noticeViewport(in: areaHeight, content: contentHeight))
        .onPreferenceChange(InlineUploadContentHeight.self) { contentHeight = $0 }
    }

    @ViewBuilder
    private var noticeScrollView: some View {
        if #available(iOS 16.4, *) {
            scrollView.scrollBounceBehavior(.basedOnSize)
        } else {
            scrollView
        }
    }

    private var scrollView: some View {
        // Retain one scroll hierarchy as the stack grows and shrinks, including
        // the text scroller and action state of each existing card.
        ScrollView {
            VStack(spacing: 0, content: content)
                .fixedSize(horizontal: false, vertical: true)
                .background(GeometryReader { stack in
                    Color.clear.preference(key: InlineUploadContentHeight.self, value: stack.size.height)
                })
                .id(Anchor.top)
        }
    }
}

private struct InlineUploadContentHeight: PreferenceKey {
    static let defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

struct DobbyCompactUploadViewport: View {
    @Environment(\.sizeCategory) private var sizeCategory
    @ObservedObject var model: DobbySessionViewModel
    let copy: (String) -> Bool
    let announce: (String) -> Void

    var body: some View {
        // Keep the journal height for the log and scroll the notices in their
        // own column. A long error has no second scroll view in this layout.
        ScrollView {
            VStack(spacing: 0) {
                DobbyUploadNotices(model: model, copy: copy, announce: announce,
                                   showNoticeStartsFirst: sizeCategory == .large, scrollsErrorText: false)
                if sizeCategory != .large && model.showsDiagnosticStorageWarning {
                    DobbyDiagnosticStorageNotice(dismiss: model.dismissDiagnosticStorageWarning)
                }
            }
        }
        .background(Color.surface)
        .accessibilityIdentifier("logs.actions.viewport")
    }
}

private struct DobbyScrollableUploadError: View {
    let message: String
    @State private var heights = UploadErrorTextHeights()

    private var text: some View {
        Text(message).dobbyFont(13)
    }

    private var cappedText: some View {
        text.lineLimit(6)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var canScroll: Bool {
        heights.visible > 0 && heights.full > heights.visible + 0.5
    }

    var body: some View {
        cappedText
            .background(GeometryReader { proxy in
                Color.clear.preference(key: UploadErrorTextHeightsKey.self,
                                       value: UploadErrorTextHeights(visible: proxy.size.height))
            })
            .hidden()
            .accessibilityHidden(true)
            .overlay(alignment: .topLeading) {
                text.fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(GeometryReader { proxy in
                        Color.clear.preference(key: UploadErrorTextHeightsKey.self,
                                               value: UploadErrorTextHeights(full: proxy.size.height))
                    })
                    .hidden()
                    .accessibilityHidden(true)
            }
            .overlay(alignment: .topLeading) {
                if canScroll {
                    ScrollView(.vertical) {
                        text.fixedSize(horizontal: false, vertical: true)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                } else {
                    cappedText
                }
            }
            .onPreferenceChange(UploadErrorTextHeightsKey.self) { heights = $0 }
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(Text(message))
            .accessibilityAddTraits(.isStaticText)
            .accessibilityIdentifier("logs.upload.error")
    }
}

private struct UploadErrorTextHeights: Equatable {
    var visible: CGFloat = 0
    var full: CGFloat = 0
}

private struct UploadErrorTextHeightsKey: PreferenceKey {
    static let defaultValue = UploadErrorTextHeights()

    static func reduce(value: inout UploadErrorTextHeights, nextValue: () -> UploadErrorTextHeights) {
        let next = nextValue()
        value.visible = max(value.visible, next.visible)
        value.full = max(value.full, next.full)
    }
}
#endif

struct LogBottomRowsHeight: PreferenceKey {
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

struct UploadLayoutSpaceKey: PreferenceKey {
    static var defaultValue = UploadLayoutSpace()
    static func reduce(value: inout UploadLayoutSpace, nextValue: () -> UploadLayoutSpace) {
        let next = nextValue()
        value.tray = max(value.tray, next.tray)
        value.log = max(value.log, next.log)
    }
}

struct LogActionsHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}
#endif
