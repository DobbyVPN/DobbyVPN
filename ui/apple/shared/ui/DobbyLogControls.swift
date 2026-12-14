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
            if !showNoticeStartsFirst { errorNotice }
            if let result = model.uploadResult {
                DobbyLogNotice(style: .success) {
                    VStack(alignment: .leading, spacing: pt(2)) {
                        Text("Logs uploaded")
                            .dobbyFont(15, .semibold)
                            .accessibilityHidden(true)
                        Text(result.reference)
                            .dobbyFont(12, design: .monospaced)
                            .lineLimit(1)
                            .truncationMode(.tail)
                            .accessibilityLabel("Logs uploaded")
                            .accessibilityValue(Text(result.reference))
                            .accessibilityIdentifier("logs.upload.result")
                    }
                } actions: {
                    DobbyLogNoticeCopyButton(label: "Copy upload number", id: "logs.upload.copy",
                                             copy: { copy(result.reference) },
                                             announce: { announce("Upload ID copied") })
                        .id(result.reference)
                    DobbyLogNoticeButton(symbol: "xmark", label: "Close upload result",
                                         id: "logs.upload.close", action: model.closeUploadResult)
                }
            }
            if showNoticeStartsFirst { errorNotice }
        }
        .frame(maxWidth: .infinity)
    }

    @ViewBuilder
    private var errorNotice: some View {
        if !model.uploadError.isEmpty {
#if os(iOS)
            let message = model.uploadError
#endif
            DobbyLogNotice(style: .failure, alignment: showNoticeStartsFirst ? .top : .center) {
                uploadErrorText
            } actions: {
#if os(iOS)
                DobbyLogNoticeCopyButton(label: "Copy upload error", id: "logs.upload.error.copy",
                                         copy: { copy(message) },
                                         announce: { announce("Upload error copied") })
                    .id(message)
#endif
                DobbyLogNoticeButton(symbol: "xmark", label: "Close upload error",
                                     id: "logs.upload.error.close", action: model.dismissUploadError)
            }
        }
    }

    @ViewBuilder
    private var uploadErrorText: some View {
#if os(iOS)
        if sizeCategory == .large && scrollsErrorText {
            DobbyScrollableUploadError(message: model.uploadError)
                .id(model.uploadError)
        } else {
            fullUploadErrorText
        }
#else
        fullUploadErrorText
#endif
    }

    private var fullUploadErrorText: some View {
        Text(model.uploadError)
            .dobbyFont(13)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityIdentifier("logs.upload.error")
    }
}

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

#if os(iOS)
struct DobbyInlineUploadViewport<Content: View>: View {
    @Environment(\.sizeCategory) private var sizeCategory
    @ViewBuilder let content: () -> Content

    var body: some View {
        if sizeCategory == .large {
            content()
                .fixedSize(horizontal: false, vertical: true)
                .frame(minHeight: 0, maxHeight: .infinity, alignment: .top)
                .clipped()
        } else {
            ScrollView { content() }
        }
    }
}

struct DobbyCompactUploadViewport: View {
    @ObservedObject var model: DobbySessionViewModel
    let copy: (String) -> Bool
    let announce: (String) -> Void

    var body: some View {
        // Keep the journal height for the log and scroll the notices in their
        // own column. A long error has no second scroll view in this layout.
        ScrollView {
            DobbyUploadNotices(model: model, copy: copy, announce: announce,
                               showNoticeStartsFirst: true, scrollsErrorText: false)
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
