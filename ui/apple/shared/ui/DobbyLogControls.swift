import SwiftUI

struct DobbyUploadNotices: View {
    @ObservedObject var model: DobbySessionViewModel
    let copy: (String) -> Bool
    let announce: (String) -> Void
    var showNoticeStartsFirst = false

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
            DobbyLogNotice(style: .failure, alignment: showNoticeStartsFirst ? .top : .center) {
                Text(model.uploadError)
                    .dobbyFont(13)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("logs.upload.error")
            } actions: {
                DobbyLogNoticeButton(symbol: "xmark", label: "Close upload error",
                                     id: "logs.upload.error.close", action: model.dismissUploadError)
            }
        }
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
