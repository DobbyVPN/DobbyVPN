#if os(macOS)
import AppKit
import Combine
import SwiftUI

/// What the menu bar sock shows and what its menu does. Connect is the window's
/// main button and Stop is the window's Stop, so the menu has no start path of its own.
@MainActor
struct DobbyMenuBarState {
    enum Sock: Equatable { case connected, busy, off, failed }

    let sock: Sock
    let statusLine: String
    let actionTitle: String
    let actionEnabled: Bool
    private let action: () -> Void

    init(model: DobbySessionViewModel, approval: DobbySystemApprovalMonitor) {
        if model.busy {
            sock = .busy
        } else {
            switch model.sessionStatus {
            case .connected: sock = .connected
            case .connecting, .reconnecting, .stopping: sock = .busy
            case .failed: sock = .failed
            case nil: sock = model.error.isEmpty ? .off : .failed
            }
        }
        statusLine = model.snapshot.activeProfile.map { "\(model.status) — \($0.name)" } ?? model.status
        if model.networkCanBeStopped {
            actionTitle = "Stop"
            actionEnabled = model.canStop
            action = model.stop
        } else {
            let main = DobbyMainButtonState(model: model, approval: approval)
            actionTitle = "Connect"
            actionEnabled = main.enabled
            action = main.perform
        }
    }

    func perform() { action() }
}

/// The sock in the menu bar while the app runs: the state at a glance and
/// Connect or Stop one click away. Closing the window keeps it; Quit removes it.
@MainActor
public final class DobbyMenuBar: NSObject, NSMenuDelegate {
    private let model: DobbySessionViewModel
    private let approval: DobbySystemApprovalMonitor
    let menu = NSMenu()
    private var statusItem: NSStatusItem?
    private var shownSock: DobbyMenuBarState.Sock?
    private var observation: AnyCancellable?
    private var openMenuPoll: Timer?
    private let statusLine = NSMenuItem(title: "", action: nil, keyEquivalent: "")
    private lazy var actionItem = item("", #selector(performAction(_:)), id: "menubar.action")

    public init(model: DobbySessionViewModel) {
        self.model = model
        approval = DobbySystemApprovalMonitor(client: model.client)
        super.init()
        menu.autoenablesItems = false
        menu.delegate = self
        statusLine.isEnabled = false
        statusLine.setAccessibilityIdentifier("menubar.status")
        menu.addItem(statusLine)
        menu.addItem(.separator())
        menu.addItem(actionItem)
        menu.addItem(item("Open DobbyVPN", #selector(openWindow), id: "menubar.open"))
        menu.addItem(.separator())
        menu.addItem(item("Quit DobbyVPN", #selector(quit), id: "menubar.quit"))
        // The model announces a change before making it, so the icon and an open menu read it a turn later.
        // The main queue also runs while a menu is open; RunLoop.main in its default mode does not.
        observation = model.objectWillChange.receive(on: DispatchQueue.main).sink { [weak self] _ in
            guard let self else { return }
            if self.openMenuPoll != nil { self.refreshItems() }
            self.refreshIcon()
        }
    }

    var state: DobbyMenuBarState { DobbyMenuBarState(model: model, approval: approval) }

    public func install() {
        guard statusItem == nil else { return }
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        item.menu = menu
        item.button?.setAccessibilityIdentifier("menubar.sock")
        statusItem = item
        refreshIcon()
    }

    private func refreshIcon() {
        guard let button = statusItem?.button else { return }
        let state = self.state
        let label = "DobbyVPN: \(state.statusLine)"
        if button.toolTip != label {
            button.toolTip = label
            button.setAccessibilityLabel(label)
        }
        guard state.sock != shownSock else { return }
        shownSock = state.sock
        button.image = Self.image(state.sock)
        // Connecting and stopping show the solid sock dimmed.
        button.appearsDisabled = state.sock == .busy
    }

    public func menuNeedsUpdate(_ menu: NSMenu) {
        approval.refresh()
        refreshItems()
    }

    /// While the menu is open it follows a session that connects or stops and the system approval.
    /// The model's and the approval monitor's own polls pause while a menu tracks, so this one runs in the common modes.
    public func menuWillOpen(_ menu: NSMenu) {
        let poll = Timer(timeInterval: 0.75, target: self, selector: #selector(pollWhileOpen), userInfo: nil, repeats: true)
        RunLoop.main.add(poll, forMode: .common)
        openMenuPoll = poll
    }

    @objc private func pollWhileOpen() {
        approval.refresh()
        refreshItems()
        model.refreshSnapshot()
    }

    /// After closing, the items keep what the user saw, so the chosen title can be checked.
    public func menuDidClose(_ menu: NSMenu) {
        openMenuPoll?.invalidate()
        openMenuPoll = nil
    }

    private func refreshItems() {
        let state = self.state
        if statusLine.title != state.statusLine { statusLine.title = state.statusLine }
        if actionItem.title != state.actionTitle { actionItem.title = state.actionTitle }
        if actionItem.isEnabled != state.actionEnabled { actionItem.isEnabled = state.actionEnabled }
    }

    private func item(_ title: String, _ action: Selector, id: String) -> NSMenuItem {
        let item = NSMenuItem(title: title, action: action, keyEquivalent: "")
        item.target = self
        item.setAccessibilityIdentifier(id)
        return item
    }

    /// Acts only if the state still offers what the user chose: Connect must not become Stop.
    @objc private func performAction(_ sender: NSMenuItem) {
        approval.refresh()
        let state = self.state
        guard state.actionEnabled, state.actionTitle == sender.title else { return }
        state.perform()
    }

    @objc private func openWindow() {
        NSApp.activate(ignoringOtherApps: true)
        if let window = NSApp.windows.first(where: { !($0 is NSPanel) && $0.canBecomeMain && ($0.isVisible || $0.isMiniaturized) }) {
            if window.isMiniaturized { window.deminiaturize(nil) }
            window.makeKeyAndOrderFront(nil)
        } else {
            // The window was closed: reopening the running app makes SwiftUI create it, as a Dock click does.
            NSWorkspace.shared.openApplication(at: Bundle.main.bundleURL, configuration: NSWorkspace.OpenConfiguration())
        }
    }

    @objc private func quit() { NSApp.terminate(nil) }

    /// The app's sock (`SockIcon`) as a template image, so macOS tints it for light and dark menu bars.
    static func image(_ sock: DobbyMenuBarState.Sock) -> NSImage {
        let image = NSImage(size: NSSize(width: 14.4, height: 18), flipped: true) { rect in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            context.scaleBy(x: rect.width / 40, y: rect.height / 50)
            context.setFillColor(.black)
            context.setStrokeColor(.black)
            context.setLineCap(.round)
            switch sock {
            case .connected, .busy:
                context.addPath(SockIcon.sock.cgPath)
                context.fillPath()
                context.setBlendMode(.clear)
                context.setLineWidth(2.5)
                context.addPath(SockIcon.stripes.cgPath)
                context.strokePath()
            case .off:
                context.setLineWidth(3)
                context.addPath(SockIcon.sock.cgPath)
                context.strokePath()
                context.setLineWidth(2.5)
                context.addPath(SockIcon.stripes.cgPath)
                context.strokePath()
            case .failed:
                context.setLineWidth(3)
                context.setLineDash(phase: 0, lengths: [3.2, 2.8])
                context.addPath(SockIcon.sock.cgPath)
                context.strokePath()
                context.setLineDash(phase: 0, lengths: [])
                context.addPath(SockIcon.hole.cgPath)
                context.fillPath()
                context.setLineWidth(1.5)
                context.addPath(SockIcon.rays.cgPath)
                context.strokePath()
            }
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = "DobbyVPN"
        return image
    }
}
#endif
