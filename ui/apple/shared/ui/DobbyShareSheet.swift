#if os(iOS)
import SwiftUI
import UIKit

struct DobbyShareSheet: UIViewControllerRepresentable {
    let url: URL?
    var onControllerCreated: () -> Void = {}

    func makeUIViewController(context: Context) -> UIActivityViewController {
        let controller = UIActivityViewController(activityItems: url.map { [$0] } ?? [], applicationActivities: nil)
        onControllerCreated()
        return controller
    }

    func updateUIViewController(_ controller: UIActivityViewController, context: Context) {}
}
#elseif os(macOS)
import AppKit
import SwiftUI

/// Each pending picker owns its export until its selected service completes.
@MainActor
final class DobbyMacSharePresenter: NSObject, @preconcurrency NSSharingServicePickerDelegate, NSSharingServiceDelegate {
    private static var live: [ObjectIdentifier: DobbyMacSharePresenter] = [:]

    let url: URL?
    private let item: Any
    private let reportError: (String) -> Void
    private var picker: NSSharingServicePicker?
    private var service: NSSharingService?
    private var done = false

    init(url: URL, reportError: @escaping (String) -> Void) {
        self.url = url
        self.item = url
        self.reportError = reportError
        super.init()
        Self.live[ObjectIdentifier(self)] = self
    }

    static func present(url: URL, reportError: @escaping (String) -> Void) {
        let presenter = DobbyMacSharePresenter(url: url, reportError: reportError)
        presenter.present(in: (NSApp.keyWindow ?? NSApp.mainWindow)?.contentView)
    }

    func present(in view: NSView?) {
        guard !done else { return }
        guard let view, let window = view.window else {
            reportError("Could not present the logs sharing menu: no app window is available")
            finish()
            return
        }
        let picker = NSSharingServicePicker(items: [item])
        picker.delegate = self
        self.picker = picker
        var point = view.convert(window.mouseLocationOutsideOfEventStream, from: nil)
        if !view.bounds.contains(point) { point = NSPoint(x: view.bounds.midX, y: view.bounds.midY) }
        picker.show(relativeTo: NSRect(x: point.x, y: point.y, width: 1, height: 1), of: view, preferredEdge: .minY)
    }

    private func finish() {
        guard !done else { return }
        done = true
        if let url {
            do { try FileManager.default.removeItem(at: url) } catch { reportError("Could not remove logs export: \(error.localizedDescription)") }
        }
        picker?.delegate = nil
        if service?.delegate === self { service?.delegate = nil }
        picker = nil
        service = nil
        Self.live.removeValue(forKey: ObjectIdentifier(self))
    }

    func sharingServicePicker(_ sharingServicePicker: NSSharingServicePicker, didChoose service: NSSharingService?) {
        guard !done else { return }
        if let service {
            self.service = service
            service.delegate = self
        } else { finish() }
    }

    func sharingService(_ sharingService: NSSharingService, didShareItems items: [Any]) { finish() }

    func sharingService(_ sharingService: NSSharingService, didFailToShareItems items: [Any], error: Error) {
        guard !done else { return }
        reportError(error.localizedDescription)
        finish()
    }
}

#endif

#if os(iOS)
final class DobbyLogTextView: UITextView, UIGestureRecognizerDelegate {
    var onShowMenu: () -> Void = {}
    var onClear: () -> Void = {}
    var onAccessibilityScroll: () -> Void = {}
    var footerClearance: CGFloat = 0
    var onTailExtensionChange: (CGFloat) -> Void = { _ in }
    private var requestedTailExtension: CGFloat = 0
    var preservesReadingPosition = false
    private(set) var isRestoringReadingPosition = false
    private(set) var readingPositionRestoreCount = 0
    private var lastLayoutSize: CGSize?
    private var anchorRecordID: String?
    private var anchorRecordOffset: Int?
    private var recordElements: [String: IOSLogRecordAccessibilityElement] = [:]
    private var anchorViewportY: CGFloat?

    init() {
        let storage = NSTextStorage()
        let layout = NSLayoutManager()
        let container = NSTextContainer(size: .zero)
        storage.addLayoutManager(layout)
        layout.addTextContainer(container)
        super.init(frame: .zero, textContainer: container)
    }

    required init?(coder: NSCoder) {
        super.init(coder: coder)
    }

    func installLogsMenu() {
        let doubleTap = UITapGestureRecognizer(target: self, action: #selector(showLogsMenu(_:)))
        doubleTap.numberOfTapsRequired = 2
        doubleTap.delegate = self
        addGestureRecognizer(doubleTap)
        // Send over… and Upload are buttons under the log, so VoiceOver keeps only the log's own actions.
        accessibilityCustomActions = [
            UIAccessibilityCustomAction(name: "Show log actions") { [weak self] _ in self?.onShowMenu(); return true },
            UIAccessibilityCustomAction(name: "Clear") { [weak self] _ in self?.onClear(); return true },
        ]
    }

    // The double tap opens the logs menu instead of selecting a word; a long press still selects text.
    func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldBeRequiredToFailBy other: UIGestureRecognizer) -> Bool {
        let nativeTap = other as? UITapGestureRecognizer
        let sameView = other.view === self
        return nativeTap != nil && sameView
    }

    @objc private func showLogsMenu(_ gesture: UITapGestureRecognizer) {
        onShowMenu()
    }

    override func draw(_ rect: CGRect) {
        super.draw(rect)
        drawLogHighlights(in: self, dirtyRect: rect)
    }

    override func layoutSubviews() {
        super.layoutSubviews()
        let sizeChanged = lastLayoutSize.map {
            abs($0.width - bounds.width) > 0.5 || abs($0.height - bounds.height) > 0.5
        } ?? false
        lastLayoutSize = bounds.size
        if sizeChanged && preservesReadingPosition {
            restoreReadingPosition()
        }
    }

    func updateFollowingAccessibilityHint(isFollowing: Bool) {
        accessibilityHint = isFollowing
            ? NSLocalizedString("Showing newest entries. Scroll up to pause automatic updates.", comment: "")
            : NSLocalizedString("New entries are held while you read earlier logs. Scroll to the bottom to resume.", comment: "")
    }

    func installAccessibilitySummary() {
        isAccessibilityElement = false
        accessibilityLabel = NSLocalizedString("Connection logs", comment: "")
    }

    private func logRecordAccessibilityElements() -> [IOSLogRecordAccessibilityElement] {
        var visible: [String: IOSLogRecordAccessibilityElement] = [:]
        let elements = visibleIOSLogRecordFragments(in: self).map { fragment in
            let suffix = fragment.isWholeRecord ? "" : ".fragment.\(fragment.offset).\(fragment.length)" +
                (fragment.isFullyVisible ? "" : ".partial")
            let identifier = "logs.record." + fragment.recordID + suffix
            let element = recordElements[identifier] ?? IOSLogRecordAccessibilityElement(accessibilityContainer: self)
            element.logView = self
            element.accessibilityIdentifier = identifier
            element.accessibilityLabel = fragment.text
            element.accessibilityTraits = .staticText
            element.accessibilityFrame = UIAccessibility.convertToScreenCoordinates(fragment.frame, in: self)
            element.accessibilityCustomActions = accessibilityCustomActions
            visible[identifier] = element
            return element
        }
        recordElements = visible
        return elements
    }

    // Every container entry point serves the record elements; UIKit's own
    // paragraph elements lay out the whole text on the main thread per query.
    override var accessibilityElements: [Any]? {
        get { logRecordAccessibilityElements() }
        set { super.accessibilityElements = newValue }
    }

    override func accessibilityElementCount() -> Int { logRecordAccessibilityElements().count }

    override func accessibilityElement(at index: Int) -> Any? {
        let elements = logRecordAccessibilityElements()
        return index >= 0 && index < elements.count ? elements[index] : nil
    }

    override func index(ofAccessibilityElement element: Any) -> Int {
        logRecordAccessibilityElements().firstIndex { $0 === element as AnyObject } ?? NSNotFound
    }

    var accessibilityViewportText: String {
        guard textStorage.length > 0 else { return "" }
        let viewport = CGRect(
            x: contentOffset.x - textContainerInset.left,
            y: contentOffset.y - textContainerInset.top,
            width: bounds.width,
            height: bounds.height
        )
        guard viewport.width > 0, viewport.height > 0 else { return "" }
        let glyphs = layoutManager.glyphRange(forBoundingRect: viewport, in: textContainer)
        let characters = layoutManager.characterRange(forGlyphRange: glyphs, actualGlyphRange: nil)
        guard characters.location < textStorage.length, characters.length > 0 else { return "" }
        let content = textStorage.string as NSString
        // The viewport bounds the text, including partially visible edge lines.
        // Keep complete Unicode graphemes at both edges so scrolling never
        // exposes half a character or makes visible text inaccessible.
        return content.substring(with: content.rangeOfComposedCharacterSequences(for: characters))
    }

    override var accessibilityValue: String? {
        get { accessibilityViewportText }
        set { super.accessibilityValue = newValue }
    }

    override func accessibilityScroll(_ direction: UIAccessibilityScrollDirection) -> Bool {
        let delta: CGFloat
        switch direction {
        case .up: delta = -1
        case .down: delta = 1
        default: return false
        }
        let minimumY = -adjustedContentInset.top
        let maximumY = max(minimumY, contentSize.height - bounds.height + adjustedContentInset.bottom)
        // Overlap pages so wrapped records crossing the edge remain readable.
        let page = max(1, bounds.height - adjustedContentInset.top - adjustedContentInset.bottom) * 0.8
        let nextY = min(max(contentOffset.y + delta * page, minimumY), maximumY)
        guard abs(nextY - contentOffset.y) > 0.5 else { return false }
        setContentOffset(CGPoint(x: contentOffset.x, y: nextY), animated: false)
        onAccessibilityScroll()
        UIAccessibility.post(notification: .pageScrolled, argument: accessibilityViewportText)
        return true
    }

    func updateTailLayout(isFollowing: Bool) {
        let extensionBudget = max(0, footerClearance - 1)
        // Leave one more pixel of separation than the 19 px capture at 3×.
        // Leave the final TextKit line allocation intact.
        let recovery: CGFloat = 88.0 / 3.0
        var bottomInset: CGFloat = 0
        var availableExtension: CGFloat = 0
        if extensionBudget > 0, textStorage.length > 1 {
            layoutManager.ensureLayout(for: textContainer)
            // Exclude the last record delimiter, without altering text storage.
            let glyph = layoutManager.glyphIndexForCharacter(at: textStorage.length - 2)
            let line = layoutManager.lineFragmentRect(forGlyphAt: glyph, effectiveRange: nil)
            let lineBottom = textContainerInset.top + line.maxY
            let blankTail = max(0, contentSize.height - lineBottom)
            let requestedTrim = max(0, recovery - extensionBudget)
            // Preserve a margin under the complete final line allocation,
            // including descenders. A journal that fits stays unchanged.
            if blankTail >= requestedTrim + 1,
               contentSize.height - requestedTrim > bounds.height - requestedTailExtension + extensionBudget + 1 {
                bottomInset = -requestedTrim
                availableExtension = extensionBudget
            }
        }
        if abs(contentInset.bottom - bottomInset) > 0.5 {
            var insets = contentInset
            insets.bottom = bottomInset
            contentInset = insets
        }
        let viewportBottom = contentOffset.y + bounds.height - adjustedContentInset.bottom
        let isAtEnd = viewportBottom >= contentSize.height - 1
        let extensionHeight = isFollowing && isAtEnd ? availableExtension : 0
        guard requestedTailExtension != extensionHeight else { return }
        requestedTailExtension = extensionHeight
        DispatchQueue.main.async { [weak self] in
            guard let self, self.requestedTailExtension == extensionHeight else { return }
            self.onTailExtensionChange(extensionHeight)
        }
    }

    func restoreScrollExtent(to height: CGFloat) {
        guard height.isFinite, height > contentSize.height + 1 else { return }
        contentSize = CGSize(width: contentSize.width, height: height)
    }

    func captureReadingPosition() {
        guard textStorage.length > 0 else { return }
        layoutManager.ensureLayout(for: textContainer)
        let fragments = visibleIOSLogRecordFragments(in: self)
        guard let fragment = fragments.first(where: { $0.isWholeRecord })
                ?? fragments.first(where: { $0.isFullyVisible }) ?? fragments.first,
              let record = logRecordRange(fragment.recordID, in: textStorage) else { return }
        let character = record.location + fragment.offset
        let line = layoutManager.lineFragmentRect(forGlyphAt: layoutManager.glyphIndexForCharacter(at: character), effectiveRange: nil)
        anchorRecordID = fragment.recordID
        anchorRecordOffset = fragment.offset
        anchorViewportY = line.minY + textContainerInset.top - contentOffset.y
    }

    private func restoreReadingPosition() {
        guard let id = anchorRecordID, let offset = anchorRecordOffset,
              let record = logRecordRange(id, in: textStorage), offset >= 0, offset < record.length,
              let viewportY = anchorViewportY, textStorage.length > 0 else { return }
        let character = (textStorage.string as NSString).rangeOfComposedCharacterSequence(at: record.location + offset).location
        layoutManager.ensureLayout(for: textContainer)
        let glyph = layoutManager.glyphIndexForCharacter(at: min(character, textStorage.length - 1))
        let line = layoutManager.lineFragmentRect(forGlyphAt: glyph, effectiveRange: nil)
        // Keep the captured line's partially clipped top position across a size change.
        let minimumAnchorViewportY = -line.height
        let maximumAnchorViewportY = max(0, bounds.height - adjustedContentInset.bottom - line.height)
        let restoredAnchorViewportY = min(max(viewportY, minimumAnchorViewportY), maximumAnchorViewportY)
        let requestedY = line.minY + textContainerInset.top - restoredAnchorViewportY
        let maximumY = max(-adjustedContentInset.top, contentSize.height - bounds.height + adjustedContentInset.bottom)
        let restoredY = min(max(requestedY, -adjustedContentInset.top), maximumY)
        isRestoringReadingPosition = true
        setContentOffset(CGPoint(x: contentOffset.x, y: restoredY), animated: false)
        isRestoringReadingPosition = false
        readingPositionRestoreCount += 1
    }
}

struct DobbyLogView: UIViewRepresentable {
    let entries: [DobbyLogEntry]
    let clear: Int
    var footerClearance: CGFloat = 0
    var onTailExtensionChange: (CGFloat) -> Void = { _ in }
    var onShowMenu: () -> Void = {}
    let onClear: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> UITextView {
        let view = DobbyLogTextView()
        view.isEditable = false
        view.isSelectable = true
        view.backgroundColor = DobbyPalette.surface
        view.textContainerInset = UIEdgeInsets(top: 6, left: 12, bottom: 6, right: 12)
        view.textContainer.lineFragmentPadding = 0
        view.adjustsFontForContentSizeCategory = true
        view.installLogsMenu()
        view.installAccessibilitySummary()
        view.delegate = context.coordinator
        view.accessibilityIdentifier = "Connection logs"
        view.updateFollowingAccessibilityHint(isFollowing: true)
        return view
    }

    func updateUIView(_ view: UITextView, context: Context) {
        let coordinator = context.coordinator
        if let logView = view as? DobbyLogTextView {
            logView.onShowMenu = onShowMenu
            logView.onClear = onClear
            logView.footerClearance = footerClearance
            logView.onTailExtensionChange = onTailExtensionChange
            logView.onAccessibilityScroll = { [weak coordinator, weak logView] in
                guard let logView else { return }
                coordinator?.updateFollowingState(for: logView)
            }
        }
        coordinator.latestEntries = entries
        let cleared = clear != coordinator.lastClear
        if cleared { coordinator.followingState.resetForClear() }
        if coordinator.followingState.isFollowing { coordinator.displayedEntries = entries }
        if let logView = view as? DobbyLogTextView {
            logView.preservesReadingPosition = !coordinator.followingState.isFollowing
            logView.updateFollowingAccessibilityHint(isFollowing: coordinator.followingState.isFollowing)
        }
        let restoreCountBeforeLayout = (view as? DobbyLogTextView)?.readingPositionRestoreCount
        let attributed = logText(coordinator.displayedEntries)
        let text = attributed.string
        coordinator.updating = true
        let offset = view.contentOffset
        let selection = view.selectedRange
        if view.text != text {
            view.attributedText = attributed
            view.selectedRange = NSRange(location: min(selection.location, view.textStorage.length), length: 0)
            if NSMaxRange(selection) <= view.textStorage.length { view.selectedRange = selection }
        }
        view.layoutIfNeeded()
        if let logView = view as? DobbyLogTextView {
            _ = coordinator.effectiveContentHeight(for: logView)
        }
        let layoutRestoredReadingPosition =
            restoreCountBeforeLayout != (view as? DobbyLogTextView)?.readingPositionRestoreCount
        if coordinator.followingState.isFollowing || cleared {
            view.scrollRangeToVisible(NSRange(location: view.textStorage.length, length: 0))
        } else if !layoutRestoredReadingPosition {
            // Keep the captured offset unless layoutSubviews already restored a newer character anchor.
            view.setContentOffset(offset, animated: false)
        }
        (view as? DobbyLogTextView)?.updateTailLayout(isFollowing: coordinator.followingState.isFollowing)
        coordinator.lastClear = clear
        coordinator.updating = false
    }

    final class Coordinator: NSObject, UITextViewDelegate {
        var lastClear = 0
        var followingState = DobbyLogFollowingState()
        var isUserDragging = false
        var updating = false
        var latestEntries: [DobbyLogEntry] = []
        var displayedEntries: [DobbyLogEntry] = []
        private var lastStableContentHeight: CGFloat?

        func scrollViewDidScroll(_ scrollView: UIScrollView) {
            guard scrollView is DobbyLogTextView else { return }
            let gestureActive = isUserDragging || scrollView.isDragging || scrollView.isDecelerating
            guard gestureActive else { return }

            if !updating && (isUserDragging || scrollView.isDecelerating) {
                updateFollowingState(for: scrollView)
            }
        }
        func scrollViewWillBeginDragging(_ scrollView: UIScrollView) {
            guard scrollView is DobbyLogTextView else { return }
            isUserDragging = true
        }
        func scrollViewDidEndDragging(_ scrollView: UIScrollView, willDecelerate decelerate: Bool) {
            guard scrollView is DobbyLogTextView else { return }
            let accepted = isUserDragging && !updating
            isUserDragging = false
            if accepted { updateFollowingState(for: scrollView) }
        }
        func scrollViewDidEndDecelerating(_ scrollView: UIScrollView) {
            guard scrollView is DobbyLogTextView else { return }
            isUserDragging = false
            updateFollowingState(for: scrollView)
        }

        fileprivate func updateFollowingState(for scrollView: UIScrollView) {
            guard let logView = scrollView as? DobbyLogTextView,
                  !logView.isRestoringReadingPosition else { return }
            let contentHeight = effectiveContentHeight(for: logView)
            let atBottom = shouldFollowLogUpdates(
                viewportBottom: scrollView.contentOffset.y + scrollView.bounds.height
                    - scrollView.adjustedContentInset.bottom,
                contentHeight: contentHeight
            )
            let userGestureActive = isUserDragging || scrollView.isDragging
            let resumedFollowing = followingState.update(atBottom: atBottom, gestureActive: userGestureActive)
            logView.preservesReadingPosition = !followingState.isFollowing
            logView.updateFollowingAccessibilityHint(isFollowing: followingState.isFollowing)
            if resumedFollowing { displayLatestEntries(in: logView) }
            if !followingState.isFollowing { logView.captureReadingPosition() }
            logView.updateTailLayout(isFollowing: followingState.isFollowing)
        }

        private func displayLatestEntries(in logView: DobbyLogTextView) {
            displayedEntries = latestEntries
            let attributed = logText(displayedEntries)
            let selection = logView.selectedRange
            updating = true
            if logView.text != attributed.string {
                logView.attributedText = attributed
                logView.selectedRange = NSRange(
                    location: min(selection.location, logView.textStorage.length), length: 0
                )
                if NSMaxRange(selection) <= logView.textStorage.length {
                    logView.selectedRange = selection
                }
            }
            logView.layoutIfNeeded()
            _ = effectiveContentHeight(for: logView)
            logView.scrollRangeToVisible(NSRange(location: logView.textStorage.length, length: 0))
            updating = false
        }

        fileprivate func effectiveContentHeight(for logView: DobbyLogTextView) -> CGFloat {
            let measured = logView.contentSize.height
            let emptyTextHeight = logView.textContainerInset.top + logView.textContainerInset.bottom
            if logView.textStorage.length == 0 || measured > emptyTextHeight + 1 {
                lastStableContentHeight = measured
                return measured
            }
            // UITextView can retain valid TextKit layout while its scroll extent
            // transiently collapses to the text-container insets. Restore the
            // extent from the laid-out text so a real drag can move the reader.
            logView.layoutManager.ensureLayout(for: logView.textContainer)
            let usedRect = logView.layoutManager.usedRect(for: logView.textContainer)
            let extraLineFragment = logView.layoutManager.extraLineFragmentRect
            let layoutHeight = max(usedRect.maxY, extraLineFragment.maxY)
            let restoredHeight = max(lastStableContentHeight ?? measured, ceil(layoutHeight))
            logView.restoreScrollExtent(to: restoredHeight)
            let repaired = logView.contentSize.height
            if repaired > emptyTextHeight + 1 {
                lastStableContentHeight = repaired
                return repaired
            }
            // Keep the last valid height for follow-state calculations if UIKit
            // still reports the collapsed extent after the repair attempt.
            return lastStableContentHeight ?? measured
        }
    }
}
#elseif os(macOS)
final class DobbyLogScrollView: NSScrollView {
    var onWheelStart: (() -> Void)?
    var onWheelEnd: ((Bool) -> Void)?

    override func scrollWheel(with event: NSEvent) {
        let previousOrigin = contentView.bounds.origin
        onWheelStart?()
        super.scrollWheel(with: event)
        onWheelEnd?(previousOrigin != contentView.bounds.origin)
    }
}

struct DobbyLogView: NSViewRepresentable {
    let entries: [DobbyLogEntry]
    @Binding var following: Bool
    let clear: Int
    /// Off while a popup covers the logs, so the text cursor does not show through it.
    let interactive: Bool
    let onClear: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeNSView(context: Context) -> NSScrollView {
        makeLogScroll(coordinator: context.coordinator)
    }

    func makeLogScroll(coordinator: Coordinator) -> NSScrollView {
        let scroll = DobbyLogScrollView()
        scroll.onWheelStart = { [weak coordinator] in coordinator?.beginWheelScrolling() }
        scroll.onWheelEnd = { [weak coordinator, weak scroll] moved in
            guard let coordinator, let scroll else { return }
            coordinator.endWheelScrolling(scroll, moved: moved)
        }
        scroll.hasVerticalScroller = true
        scroll.drawsBackground = false
        let view = DobbyLogTextView(frame: .zero)
        view.autoresizingMask = [.width]
        view.isVerticallyResizable = true
        view.maxSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: CGFloat.greatestFiniteMagnitude)
        view.textContainer?.widthTracksTextView = true
        scroll.documentView = view
        configureLogTextView(view)
        view.delegate = coordinator
        scroll.contentView.postsBoundsChangedNotifications = true
        scroll.contentView.postsFrameChangedNotifications = true
        view.postsFrameChangedNotifications = true
        coordinator.viewportSize = scroll.contentView.bounds.size
        coordinator.observers.append(NotificationCenter.default.addObserver(
            forName: NSScrollView.willStartLiveScrollNotification, object: scroll, queue: .main
        ) { [weak coordinator] _ in
            coordinator?.userScrolling = true
            coordinator?.gestureGeneration += 1
        })
        coordinator.observers.append(NotificationCenter.default.addObserver(
            forName: NSScrollView.didEndLiveScrollNotification, object: scroll, queue: .main
        ) { [weak coordinator, weak scroll] _ in
            guard let coordinator, let scroll else { return }
            coordinator.endUserScrolling(scroll)
        })
        coordinator.observers.append(NotificationCenter.default.addObserver(
            forName: NSView.boundsDidChangeNotification, object: scroll.contentView, queue: .main
        ) { [weak coordinator, weak scroll] _ in
            guard let coordinator, let scroll else { return }
            if coordinator.viewportSizeChanged(scroll) {
                coordinator.scheduleGeometryAlignment(scroll)
                return
            }
            guard !coordinator.updating, coordinator.interacting else { return }
            coordinator.captureUserScroll(scroll)
        })
        for observed in [scroll.contentView, view] {
            coordinator.observers.append(NotificationCenter.default.addObserver(
                forName: NSView.frameDidChangeNotification, object: observed, queue: .main
            ) { [weak coordinator, weak scroll] _ in
                guard let coordinator, let scroll else { return }
                coordinator.scheduleGeometryAlignment(scroll)
            })
        }
        return scroll
    }

    func updateNSView(_ scroll: NSScrollView, context: Context) {
        guard let view = scroll.documentView as? DobbyLogTextView else { return }
        let coordinator = context.coordinator
        view.onClear = { [weak coordinator] in
            coordinator?.resetForClear()
            onClear()
        }
        if view.isSelectable != interactive {
            view.isSelectable = interactive
            view.window?.invalidateCursorRects(for: view)
        }
        coordinator.parent = self
        if clear != coordinator.lastClear {
            coordinator.resetForClear()
        }
        updateLogContent(scroll, coordinator: coordinator)
    }

    func updateLogContent(_ scroll: NSScrollView, coordinator: Coordinator) {
        guard let view = scroll.documentView as? DobbyLogTextView, let storage = view.textStorage else { return }
        guard coordinator.desiredFollowing else { return }
        coordinator.entries = entries
        let attributed: NSAttributedString
        if let cached = coordinator.renderedText, coordinator.renderedEntries == entries {
            attributed = cached
        } else {
            attributed = logText(entries)
            coordinator.renderedEntries = entries
            coordinator.renderedText = attributed
        }
        coordinator.updating = true
        let selection = view.selectedRange()
        if !storage.isEqual(to: attributed) {
            storage.setAttributedString(attributed)
            if NSMaxRange(selection) <= storage.length { view.setSelectedRange(selection) }
        }
        if let container = view.textContainer { view.layoutManager?.ensureLayout(for: container) }
        view.scrollRangeToVisible(NSRange(location: storage.length, length: 0))
        coordinator.lastClear = clear
        coordinator.updating = false
        coordinator.scheduleGeometryAlignment(scroll)
    }

    final class Coordinator: NSObject, NSTextViewDelegate {
        var parent: DobbyLogView
        var lastClear = 0
        var updating = false
        var observers: [NSObjectProtocol] = []
        var userScrolling = false
        private var wheelScrolling = false
        var interacting: Bool { userScrolling || wheelScrolling }
        var entries: [DobbyLogEntry] = []
        // The attributed text built for `renderedEntries`, reused while the
        // entries are unchanged so an idle log view does not rebuild it.
        var renderedEntries: [DobbyLogEntry]?
        var renderedText: NSAttributedString?
        var alignmentQueued = false
        var readingAnchor: MacLogReadingAnchor?
        var viewportSize: CGSize?
        var gestureGeneration = 0
        private var pendingFollowing: Bool?
        private var followChangeQueued = false
        var desiredFollowing: Bool { pendingFollowing ?? parent.following }
        init(_ parent: DobbyLogView) { self.parent = parent }

        func beginWheelScrolling() {
            gestureGeneration += 1
            wheelScrolling = true
        }

        func endWheelScrolling(_ scroll: NSScrollView, moved: Bool) {
            if moved && !updating { captureUserScroll(scroll) }
            wheelScrolling = false
            scheduleGeometryAlignmentAfterGesture(scroll)
        }

        func captureUserScroll(_ scroll: NSScrollView) {
            let atBottom = shouldFollowLogUpdates(
                viewportBottom: scroll.contentView.bounds.maxY,
                contentHeight: scroll.documentView?.bounds.height ?? 0
            )
            observeUserScroll(atBottom: atBottom, anchor: atBottom ? nil : captureMacLogReadingAnchor(scroll))
        }

        func observeUserScroll(atBottom: Bool, anchor: MacLogReadingAnchor?) {
            readingAnchor = atBottom ? nil : anchor
            pendingFollowing = atBottom
            guard !followChangeQueued else { return }
            followChangeQueued = true
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.followChangeQueued = false
                guard let desired = self.pendingFollowing else { return }
                self.pendingFollowing = nil
                if self.parent.following != desired { self.parent.following = desired }
            }
        }

        func resetForClear() {
            pendingFollowing = nil
            readingAnchor = nil
            parent.following = true
        }

        func endUserScrolling(_ scroll: NSScrollView) {
            userScrolling = false
            scheduleGeometryAlignmentAfterGesture(scroll)
        }

        private func scheduleGeometryAlignmentAfterGesture(_ scroll: NSScrollView) {
            // Let any pre-gesture queued alignment retire before scheduling.
            DispatchQueue.main.async { [weak self, weak scroll] in
                guard let self, let scroll else { return }
                self.scheduleGeometryAlignment(scroll)
            }
        }

        func viewportSizeChanged(_ scroll: NSScrollView) -> Bool {
            let size = scroll.contentView.bounds.size
            defer { viewportSize = size }
            guard let previous = viewportSize else { return true }
            return abs(size.width - previous.width) > 0.5 || abs(size.height - previous.height) > 0.5
        }

        func scheduleGeometryAlignment(_ scroll: NSScrollView) {
            if desiredFollowing { scheduleTailAlignment(scroll) }
            else { scheduleReadingPositionRestore(scroll) }
        }

        func scheduleReadingPositionRestore(_ scroll: NSScrollView) {
            guard !updating, !interacting, !desiredFollowing, readingAnchor != nil, !alignmentQueued else { return }
            alignmentQueued = true
            let scheduledGeneration = gestureGeneration
            DispatchQueue.main.async { [weak self, weak scroll] in
                guard let self else { return }
                self.alignmentQueued = false
                guard let scroll, !self.updating, !self.interacting, !self.desiredFollowing,
                      self.gestureGeneration == scheduledGeneration,
                      let anchor = self.readingAnchor else { return }
                _ = restoreMacLogReadingAnchor(anchor, in: scroll)
            }
        }

        func scheduleTailAlignment(_ scroll: NSScrollView) {
            guard !updating, !interacting, desiredFollowing, !alignmentQueued else { return }
            alignmentQueued = true
            let scheduledGeneration = gestureGeneration
            DispatchQueue.main.async { [weak self, weak scroll] in
                guard let self else { return }
                self.alignmentQueued = false
                guard let scroll, !self.updating, !self.interacting, self.desiredFollowing,
                      self.gestureGeneration == scheduledGeneration, let document = scroll.documentView else { return }
                let y = max(0, document.bounds.height - scroll.contentView.bounds.height)
                guard abs(scroll.contentView.bounds.origin.y - y) > 0.5 else { return }
                scroll.contentView.scroll(to: NSPoint(x: 0, y: y))
                scroll.reflectScrolledClipView(scroll.contentView)
            }
        }
        deinit { for observer in observers { NotificationCenter.default.removeObserver(observer) } }
    }
}
// A UTF-16 character identity survives wrapping above the frozen viewport.
struct MacLogReadingAnchor {
    let recordID: String
    let characterOffset: Int
    let viewportY: CGFloat
}

func captureMacLogReadingAnchor(_ scroll: NSScrollView) -> MacLogReadingAnchor? {
    guard let view = scroll.documentView as? NSTextView,
          let storage = view.textStorage, let layout = view.layoutManager else { return nil }
    let fragments = visibleMacLogRecordFragments(in: view)
    guard let fragment = fragments.first(where: { $0.isWholeRecord })
            ?? fragments.first(where: { $0.isFullyVisible }) ?? fragments.first,
          let range = logRecordRange(fragment.recordID, in: storage) else { return nil }
    let character = range.location + fragment.offset
    let glyph = layout.glyphIndexForCharacter(at: character)
    let line = layout.lineFragmentRect(forGlyphAt: glyph, effectiveRange: nil)
    return MacLogReadingAnchor(recordID: fragment.recordID, characterOffset: fragment.offset,
        viewportY: line.minY + view.textContainerOrigin.y - scroll.contentView.bounds.minY)
}

@discardableResult
func restoreMacLogReadingAnchor(_ anchor: MacLogReadingAnchor, in scroll: NSScrollView) -> Bool {
    guard let view = scroll.documentView as? NSTextView, let storage = view.textStorage,
          let layout = view.layoutManager, let container = view.textContainer,
          let range = logRecordRange(anchor.recordID, in: storage),
          anchor.characterOffset >= 0, anchor.characterOffset < range.length else { return false }
    layout.ensureLayout(for: container)
    let character = (storage.string as NSString).rangeOfComposedCharacterSequence(at: range.location + anchor.characterOffset).location
    let glyph = layout.glyphIndexForCharacter(at: character)
    guard glyph < layout.numberOfGlyphs else { return false }
    let line = layout.lineFragmentRect(forGlyphAt: glyph, effectiveRange: nil)
    let maxY = max(0, view.bounds.height - scroll.contentView.bounds.height)
    let y = min(max(line.minY + view.textContainerOrigin.y - anchor.viewportY, 0), maxY)
    guard abs(scroll.contentView.bounds.minY - y) > 0.5 else { return false }
    let previous = scroll.contentView.bounds.origin
    scroll.contentView.scroll(to: NSPoint(x: previous.x, y: y))
    scroll.reflectScrolledClipView(scroll.contentView)
    return abs(scroll.contentView.bounds.origin.y - previous.y) > 0.5
}
#endif

func shouldFollowLogUpdates(viewportBottom: CGFloat, contentHeight: CGFloat) -> Bool {
    viewportBottom >= contentHeight - 24
}

struct DobbyLogFollowingState {
    private(set) var isFollowing = true

    mutating func update(atBottom: Bool, gestureActive: Bool) -> Bool {
        let shouldFollow = atBottom && (isFollowing || !gestureActive)
        let resumedFollowing = !isFollowing && shouldFollow
        isFollowing = shouldFollow
        return resumedFollowing
    }

    mutating func resetForClear() { isFollowing = true }
}

#if os(macOS)
func configureLogTextView(_ view: NSTextView) {
    view.isEditable = false
    view.isSelectable = true
    view.isRichText = true
    view.font = logFont
    view.textColor = DobbyPalette.ink
    view.backgroundColor = DobbyPalette.surface
    view.textContainerInset = NSSize(width: 12, height: 6)
    view.textContainer?.lineFragmentPadding = 0
    view.setAccessibilityIdentifier("Connection logs")
}
#endif

#if os(iOS)
typealias PlatformColor = UIColor
typealias PlatformFont = UIFont
#elseif os(macOS)
typealias PlatformColor = NSColor
typealias PlatformFont = NSFont
#endif

// The palette lives beside the log renderer: the iOS renderer tests compile this file on its own.
enum DobbyPalette {
    static let paper = PlatformColor(red: 0xD9 / 255, green: 0xD2 / 255, blue: 0xC9 / 255, alpha: 1)
    static let ink = PlatformColor(red: 0x14 / 255, green: 0x14 / 255, blue: 0x14 / 255, alpha: 1)
    static let surface = PlatformColor(red: 0xF6 / 255, green: 0xF3 / 255, blue: 0xEE / 255, alpha: 1)
    static let muted = PlatformColor(red: 0x55 / 255, green: 0x50 / 255, blue: 0x4A / 255, alpha: 1)
    static let connected = PlatformColor(red: 0x18 / 255, green: 0x4D / 255, blue: 0x33 / 255, alpha: 1)
    static let warning = PlatformColor(red: 0x70 / 255, green: 0x45 / 255, blue: 0x09 / 255, alpha: 1)
    static let error = PlatformColor(red: 0x87 / 255, green: 0x2F / 255, blue: 0x26 / 255, alpha: 1)
    static let rule = PlatformColor(red: 0xB9 / 255, green: 0xB1 / 255, blue: 0xA6 / 255, alpha: 1)
    static let tray = PlatformColor(red: 0xCC / 255, green: 0xC4 / 255, blue: 0xB9 / 255, alpha: 1)
}

#if os(iOS)
private var logFont: UIFont {
    UIFontMetrics(forTextStyle: .caption1).scaledFont(for: .monospacedSystemFont(ofSize: 11.5, weight: .regular))
}
private var boldLogFont: UIFont {
    UIFontMetrics(forTextStyle: .caption1).scaledFont(for: .monospacedSystemFont(ofSize: 11.5, weight: .bold))
}
#elseif os(macOS)
private let logFont = NSFont.monospacedSystemFont(ofSize: 11, weight: .regular)
private let boldLogFont = NSFont.monospacedSystemFont(ofSize: 11, weight: .bold)
#endif

let logRecordIDKey = NSAttributedString.Key("DobbyLogRecordID")
let logHighlightKey = NSAttributedString.Key("DobbyLogHighlight")

private let logTimeFormat: DateFormatter = {
    let format = DateFormatter()
    format.locale = Locale(identifier: "en_US_POSIX")
    format.dateFormat = "HH:mm:ss"
    return format
}()

let logDisplayEntryLimit = 200
let logDisplayScalarLimit = 32_768
let logDisplayTruncationMarker = "\n[Display truncated; the complete record stays in the log files and in Send over….]"

/// The records the log view draws: at most `logDisplayEntryLimit` records and
/// `logDisplayScalarLimit` message scalars. A newest record longer than the whole
/// budget is cut on a Character boundary inside the budget and marked. The stored
/// record and the files are untouched; the full history stays in the log files
/// and in the `Send over…` export.
func logDisplayEntries(_ entries: [DobbyLogEntry]) -> [DobbyLogEntry] {
    var kept = Array(entries.suffix(logDisplayEntryLimit))
    var scalars = kept.reduce(0) { $0 + $1.message.unicodeScalars.count }
    while scalars > logDisplayScalarLimit, kept.count > 1 {
        scalars -= kept.removeFirst().message.unicodeScalars.count
    }
    guard scalars > logDisplayScalarLimit, let newest = kept.last else { return kept }
    let budget = max(0, logDisplayScalarLimit - logDisplayTruncationMarker.unicodeScalars.count)
    kept[kept.count - 1] = DobbyLogEntry(
        id: newest.id, timestamp: newest.timestamp, level: newest.level, source: newest.source,
        message: logDisplayPrefix(newest.message, scalars: budget) + logDisplayTruncationMarker,
        raw: newest.raw, date: newest.date, highlight: newest.highlight
    )
    return kept
}

/// The longest Character-aligned prefix of `message` that fits in `budget`
/// Unicode scalars, so a combining sequence is never split from its base.
private func logDisplayPrefix(_ message: String, scalars budget: Int) -> String {
    var used = 0
    var end = message.startIndex
    for index in message.indices {
        let character = message[index]
        if used + character.unicodeScalars.count > budget { return String(message[..<end]) }
        used += character.unicodeScalars.count
        end = message.index(after: index)
    }
    return message
}

func logText(_ entries: [DobbyLogEntry]) -> NSAttributedString {
    let output = NSMutableAttributedString(string: "")
    let paragraph = NSMutableParagraphStyle()
    // Extra space goes below each line so a line's text starts at the top of its fragment.
    paragraph.lineSpacing = 3
    for entry in logDisplayEntries(entries) {
        let start = output.length
        let time = entry.date.map(logTimeFormat.string) ?? entry.timestamp
        var prefixLength = 0
        if !time.isEmpty {
            let prefix = time + "  "
            prefixLength = (prefix as NSString).length
            output.append(NSAttributedString(string: prefix, attributes: [
                .font: logFont, .foregroundColor: DobbyPalette.muted, .paragraphStyle: paragraph,
            ]))
        }
        let font: PlatformFont
        let color: PlatformColor
        switch entry.level {
        case "ERROR", "FATAL", "PANIC", "WARN", "WARNING": font = boldLogFont; color = DobbyPalette.ink
        case "DEBUG", "TRACE": font = logFont; color = DobbyPalette.muted
        default: font = logFont; color = DobbyPalette.ink
        }
        output.append(NSAttributedString(string: entry.message + "\n", attributes: [
            .font: font, .foregroundColor: color, .paragraphStyle: paragraph,
        ]))
        let highlight = entry.highlight ?? DobbyLogHighlight.forLevel(entry.level)
        if highlight != .neutral, output.length > start {
            let highlightParagraph = paragraph.mutableCopy() as! NSMutableParagraphStyle
            highlightParagraph.firstLineHeadIndent = logHighlightMetrics(highlight).totalWidth
            let embeddedNewline = (entry.message as NSString).range(of: "\n").location
            let paragraphEnd = embeddedNewline != NSNotFound ? start + prefixLength + embeddedNewline + 1 : output.length
            output.addAttribute(.paragraphStyle, value: highlightParagraph,
                                range: NSRange(location: start, length: paragraphEnd - start))
            output.addAttribute(logHighlightKey, value: highlight, range: NSRange(location: start, length: 1))
        }
        output.addAttribute(logRecordIDKey, value: entry.id,
                            range: NSRange(location: start, length: output.length - start))
    }
    return output
}

private struct LogHighlightMetrics {
    let markerDiameter: CGFloat
    let markerGap: CGFloat
    let labelWidth: CGFloat
    let totalWidth: CGFloat
}

func logHighlightLabel(_ highlight: DobbyLogHighlight) -> String {
    switch highlight {
    case .connected: return "Connected"
    case .warning: return "Warning"
    case .error: return "Error"
    case .neutral: return ""
    }
}

private func logHighlightColor(_ highlight: DobbyLogHighlight) -> PlatformColor {
    switch highlight {
    case .connected: return DobbyPalette.connected
    case .warning: return DobbyPalette.warning
    case .error: return DobbyPalette.error
    case .neutral: return DobbyPalette.muted
    }
}

private func logHighlightLabelSize(_ label: String) -> CGSize {
    (label as NSString).size(withAttributes: [.font: logFont])
}

private func logHighlightMetrics(_ highlight: DobbyLogHighlight) -> LogHighlightMetrics {
    let pointSize = logFont.pointSize
    let markerDiameter = ceil(pointSize * 0.55)
    let markerGap = max(2, ceil(pointSize * 0.35))
    let trailingGap = max(4, ceil(pointSize * 0.45))
    let labelWidth = ceil(logHighlightLabelSize(logHighlightLabel(highlight)).width)
    return LogHighlightMetrics(markerDiameter: markerDiameter, markerGap: markerGap,
                               labelWidth: labelWidth,
                               totalWidth: markerDiameter + markerGap + labelWidth + trailingGap)
}

#if os(iOS)
private func drawLogHighlightLabel(_ label: String, color: PlatformColor, at point: CGPoint) {
    let text = NSAttributedString(string: label, attributes: [.font: logFont, .foregroundColor: color])
    _ = text.draw(at: point)
}

func drawLogHighlights(in view: UITextView, dirtyRect: CGRect) {
    guard let context = UIGraphicsGetCurrentContext(), let storage = view.textStorage,
          let layout = view.layoutManager, let container = view.textContainer else { return }
    drawLogHighlightMarks(layoutManager: layout, textStorage: storage, textContainer: container,
                          containerOrigin: CGPoint(x: view.textContainerInset.left, y: view.textContainerInset.top),
                          visibleRect: view.bounds, dirtyRect: dirtyRect, context: context)
}
#elseif os(macOS)
private func drawLogHighlightLabel(_ label: String, color: PlatformColor, at point: CGPoint) {
    let text = NSAttributedString(string: label, attributes: [.font: logFont, .foregroundColor: color])
    text.draw(at: point)
}

func drawLogHighlights(in view: NSTextView, dirtyRect: CGRect) {
    guard let storage = view.textStorage, let layout = view.layoutManager,
          let container = view.textContainer, let context = NSGraphicsContext.current?.cgContext else { return }
    drawLogHighlightMarks(layoutManager: layout, textStorage: storage, textContainer: container,
                          containerOrigin: view.textContainerOrigin,
                          visibleRect: view.visibleRect, dirtyRect: dirtyRect, context: context)
}
#endif

private func drawLogHighlightMarks(layoutManager: NSLayoutManager, textStorage: NSTextStorage,
                                   textContainer: NSTextContainer, containerOrigin: CGPoint,
                                   visibleRect: CGRect, dirtyRect: CGRect, context: CGContext) {
    let clip = visibleRect.intersection(dirtyRect)
    guard !clip.isNull, !clip.isEmpty, textStorage.length > 0 else { return }
    layoutManager.ensureLayout(for: textContainer)
    var marks: [(Int, DobbyLogHighlight)] = []
    textStorage.enumerateAttribute(logHighlightKey, in: NSRange(location: 0, length: textStorage.length),
                                   options: []) { value, range, _ in
        if let highlight = value as? DobbyLogHighlight, range.location < textStorage.length {
            marks.append((range.location, highlight))
        }
    }
    guard !marks.isEmpty else { return }
    context.saveGState()
    defer { context.restoreGState() }
    context.clip(to: clip)
    for (characterIndex, highlight) in marks {
        let glyphRange = layoutManager.glyphRange(forCharacterRange: NSRange(location: characterIndex, length: 1),
                                                  actualCharacterRange: nil)
        guard glyphRange.length > 0 else { continue }
        let lineRect = layoutManager.lineFragmentRect(forGlyphAt: glyphRange.location, effectiveRange: nil)
        let lineInView = lineRect.offsetBy(dx: containerOrigin.x, dy: containerOrigin.y)
        guard lineInView.intersects(clip) else { continue }
        let firstGlyphRect = layoutManager.boundingRect(forGlyphRange: glyphRange, in: textContainer)
        let midY = (firstGlyphRect.height > 0 ? firstGlyphRect.midY : lineRect.midY) + containerOrigin.y
        let metrics = logHighlightMetrics(highlight)
        let color = logHighlightColor(highlight)
        let markerRect = CGRect(x: containerOrigin.x, y: midY - metrics.markerDiameter / 2,
                                width: metrics.markerDiameter, height: metrics.markerDiameter)
        context.setFillColor(color.cgColor)
        context.fillEllipse(in: markerRect)
        let label = logHighlightLabel(highlight)
        let labelPoint = CGPoint(x: markerRect.maxX + metrics.markerGap,
                                 y: midY - logHighlightLabelSize(label).height / 2)
        drawLogHighlightLabel(label, color: color, at: labelPoint)
    }
}
