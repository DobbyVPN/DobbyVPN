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
    let onSubmit: () -> Void
    @ScaledMetric private var fontSize: CGFloat = 15

    init(source: String, focused: Binding<Bool>, onChange: @escaping (String) -> Void,
         onSubmit: @escaping () -> Void = {}) {
        self.source = source
        _focused = focused
        self.onChange = onChange
        self.onSubmit = onSubmit
    }

    final class Coordinator: NSObject, UITextFieldDelegate {
        var focused: Binding<Bool>
        var onChange: ((String) -> Void)?
        var onSubmit: (() -> Void)?
        var updating = false
        var raw: String {
            didSet { if raw != oldValue { masked = SubscriptionSourcePresentation.masked(raw) } }
        }
        var masked: String
        init(_ owner: DobbySubscriptionField) {
            focused = owner.$focused
            onChange = owner.onChange
            onSubmit = owner.onSubmit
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
            onSubmit?()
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
        coordinator.onSubmit = onSubmit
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
        coordinator.onSubmit = nil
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
    let onSubmit: () -> Void

    init(source: String, focused: Binding<Bool>, onChange: @escaping (String) -> Void,
         onSubmit: @escaping () -> Void = {}) {
        self.source = source
        _focused = focused
        self.onChange = onChange
        self.onSubmit = onSubmit
    }

    final class Coordinator: NSObject, NSTextFieldDelegate {
        var focused: Binding<Bool>
        var onChange: ((String) -> Void)?
        var onSubmit: (() -> Void)?
        var updating = false
        var raw: String {
            didSet { if raw != oldValue { masked = SubscriptionSourcePresentation.masked(raw) } }
        }
        var masked: String
        init(_ owner: DobbySubscriptionField) {
            focused = owner.$focused
            onChange = owner.onChange
            onSubmit = owner.onSubmit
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
            onSubmit?()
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
        coordinator.onSubmit = onSubmit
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
        coordinator.onSubmit = nil
    }
}
#endif

