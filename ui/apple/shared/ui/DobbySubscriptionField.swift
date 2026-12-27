import SwiftUI
#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

#if os(iOS)
final class SubscriptionTextField: UITextField {
    var beforeFocus: (() -> Void)?
    var afterBlur: (() -> Void)?
    private(set) var acquiringFocus = false
    override func becomeFirstResponder() -> Bool {
        if acquiringFocus { return super.becomeFirstResponder() }
        acquiringFocus = true
        beforeFocus?()
        let accepted = super.becomeFirstResponder()
        acquiringFocus = false
        if !isFirstResponder { afterBlur?() }
        return accepted
    }
    override func resignFirstResponder() -> Bool {
        let accepted = super.resignFirstResponder()
        if !isFirstResponder && !acquiringFocus { afterBlur?() }
        return accepted
    }
}

struct DobbySubscriptionField: UIViewRepresentable {
    let source: String
    @Binding var focused: Bool
    let onChange: (String) -> Void
    @ScaledMetric(relativeTo: .body) private var fontSize: CGFloat = 15

    init(source: String, focused: Binding<Bool>, onChange: @escaping (String) -> Void) {
        self.source = source
        _focused = focused
        self.onChange = onChange
    }

    final class Coordinator: NSObject, UITextFieldDelegate {
        var focused: Binding<Bool>
        var onChange: ((String) -> Void)?
        var updating = false
        var raw: String {
            didSet { if raw != oldValue { masked = SubscriptionSourcePresentation.masked(raw) } }
        }
        var masked: String
        init(_ owner: DobbySubscriptionField) {
            focused = owner.$focused
            onChange = owner.onChange
            raw = owner.source
            masked = SubscriptionSourcePresentation.masked(owner.source)
        }
        func render(_ field: UITextField, editing: Bool) {
            let value = editing ? raw : masked
            if field.text != value { field.text = value }
        }
        @objc func changed(_ field: UITextField) {
            guard !updating, field.isFirstResponder else { return }
            let value = field.text ?? ""
            raw = value
            onChange?(value)
        }
        func textFieldDidBeginEditing(_ field: UITextField) {
            if !updating { focused.wrappedValue = true }
        }
        func textFieldDidEndEditing(_ field: UITextField) {
            render(field, editing: false)
            if !updating { focused.wrappedValue = false }
        }
        func textFieldShouldReturn(_ field: UITextField) -> Bool {
            field.resignFirstResponder()
            return false
        }
    }
    func makeCoordinator() -> Coordinator { Coordinator(self) }
    func makeUIView(context: Context) -> SubscriptionTextField {
        let field = SubscriptionTextField()
        field.delegate = context.coordinator
        field.keyboardType = .URL
        field.autocapitalizationType = .none
        field.autocorrectionType = .no
        field.returnKeyType = .done
        field.font = .systemFont(ofSize: fontSize)
        field.textColor = UIColor(Color.ink)
        field.borderStyle = .none
        field.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        field.accessibilityIdentifier = "Connection configuration"
        field.accessibilityLabel = "Subscription URL"
        field.addTarget(context.coordinator, action: #selector(Coordinator.changed(_:)), for: .editingChanged)
        field.beforeFocus = { [weak field, weak coordinator = context.coordinator] in
            if let field { coordinator?.render(field, editing: true) }
        }
        field.afterBlur = { [weak field, weak coordinator = context.coordinator] in
            if let field { coordinator?.render(field, editing: false) }
        }
        return field
    }
    func updateUIView(_ field: SubscriptionTextField, context: Context) {
        let coordinator = context.coordinator
        coordinator.focused = $focused
        coordinator.onChange = onChange
        coordinator.raw = source
        coordinator.updating = true
        if field.font?.pointSize != fontSize { field.font = .systemFont(ofSize: fontSize) }
        // Revealing text can reenter layout before UIKit finishes acquiring the responder.
        if !field.acquiringFocus {
            if focused && !field.isFirstResponder { field.becomeFirstResponder() }
            if !focused && field.isFirstResponder { field.resignFirstResponder() }
        }
        coordinator.render(field, editing: field.isFirstResponder || field.acquiringFocus)
        coordinator.updating = false
    }
    static func dismantleUIView(_ field: SubscriptionTextField, coordinator: Coordinator) {
        coordinator.updating = true
        if field.isFirstResponder { field.resignFirstResponder() }
        coordinator.render(field, editing: false)
        field.delegate = nil
        field.removeTarget(coordinator, action: nil, for: .allEvents)
        field.beforeFocus = nil
        field.afterBlur = nil
        coordinator.onChange = nil
    }
}
#elseif os(macOS)
final class SubscriptionTextField: NSTextField {
    var beforeFocus: (() -> Void)?
    var afterBlur: (() -> Void)?
    var didFocus: (() -> Void)?
    override func becomeFirstResponder() -> Bool {
        beforeFocus?()
        let accepted = super.becomeFirstResponder()
        if !accepted { afterBlur?() }
        if accepted { didFocus?() }
        return accepted
    }
}

struct DobbySubscriptionField: NSViewRepresentable {
    let source: String
    @Binding var focused: Bool
    let onChange: (String) -> Void
    final class Coordinator: NSObject, NSTextFieldDelegate {
        var focused: Binding<Bool>
        var onChange: ((String) -> Void)?
        var updating = false
        var raw: String {
            didSet { if raw != oldValue { masked = SubscriptionSourcePresentation.masked(raw) } }
        }
        var masked: String
        init(_ owner: DobbySubscriptionField) {
            focused = owner.$focused
            onChange = owner.onChange
            raw = owner.source
            masked = SubscriptionSourcePresentation.masked(owner.source)
        }
        func render(_ field: NSTextField, editing: Bool) {
            let value = editing ? raw : masked
            if field.stringValue != value { field.stringValue = value }
            if let editor = field.currentEditor(), editor.string != value { editor.string = value }
        }
        func controlTextDidBeginEditing(_ notification: Notification) {
            if !updating { focused.wrappedValue = true }
        }
        func controlTextDidChange(_ notification: Notification) {
            guard !updating, let field = notification.object as? NSTextField,
                  field.currentEditor() != nil else { return }
            raw = field.stringValue
            onChange?(field.stringValue)
        }
        func controlTextDidEndEditing(_ notification: Notification) {
            if let field = notification.object as? NSTextField { render(field, editing: false) }
            if !updating { focused.wrappedValue = false }
        }
        func control(_ control: NSControl, textView: NSTextView, doCommandBy selector: Selector) -> Bool {
            guard selector == #selector(NSResponder.insertNewline(_:)),
                  let field = control as? NSTextField else { return false }
            if field.currentEditor() === field.window?.firstResponder { field.window?.makeFirstResponder(nil) }
            return true
        }
    }
    func makeCoordinator() -> Coordinator { Coordinator(self) }
    func makeNSView(context: Context) -> SubscriptionTextField {
        let field = SubscriptionTextField()
        field.delegate = context.coordinator
        field.isEditable = true
        field.isSelectable = true
        field.isBezeled = false
        field.drawsBackground = false
        field.font = .systemFont(ofSize: 12.75)
        field.textColor = NSColor(Color.ink)
        field.cell?.isScrollable = true
        field.cell?.wraps = false
        field.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        field.setAccessibilityIdentifier("Connection configuration")
        field.setAccessibilityLabel("Subscription URL")
        field.didFocus = { [weak coordinator = context.coordinator] in
            guard let coordinator, !coordinator.updating else { return }
            coordinator.focused.wrappedValue = true
        }
        field.beforeFocus = { [weak field, weak coordinator = context.coordinator] in
            if let field { coordinator?.render(field, editing: true) }
        }
        field.afterBlur = { [weak field, weak coordinator = context.coordinator] in
            if let field { coordinator?.render(field, editing: false) }
        }
        return field
    }
    func updateNSView(_ field: SubscriptionTextField, context: Context) {
        let coordinator = context.coordinator
        coordinator.focused = $focused
        coordinator.onChange = onChange
        coordinator.raw = source
        coordinator.updating = true
        let ownsEditor = field.currentEditor() === field.window?.firstResponder && field.currentEditor() != nil
        if !focused && ownsEditor { field.window?.makeFirstResponder(nil) }
        if focused && !ownsEditor { field.window?.makeFirstResponder(field) }
        coordinator.render(field, editing: field.currentEditor() != nil)
        coordinator.updating = false
    }
    static func dismantleNSView(_ field: SubscriptionTextField, coordinator: Coordinator) {
        coordinator.updating = true
        if let editor = field.currentEditor(), editor === field.window?.firstResponder {
            field.window?.makeFirstResponder(nil)
        }
        coordinator.render(field, editing: false)
        field.delegate = nil
        field.beforeFocus = nil
        field.afterBlur = nil
        field.didFocus = nil
        coordinator.onChange = nil
    }
}
#endif

struct SavedProfilesBorderButton: View {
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

struct SubscriptionRefreshButton: View {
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

struct PlainPasteButton: View {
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
