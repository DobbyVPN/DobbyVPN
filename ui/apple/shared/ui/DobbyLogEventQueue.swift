import Foundation

/// Presentation snapshots survive the next upload resetting its working fields.
/// Stable identity keeps an existing error’s scroll position on repeated reports.
struct DobbyLogEvent: Identifiable {
    enum Content: Equatable {
        case storage, success(String), failure(String)
        case subscription(String, failed: Bool)
    }
    let id = UUID()
    let content: Content

    var isSubscription: Bool {
        if case .subscription = content { return true }
        return false
    }
}

struct DobbyLogEventQueue {
    private(set) var events: [DobbyLogEvent] = []
    private(set) var currentErrorID: UUID?
    private(set) var currentResultID: UUID?
    private var dismissedErrors = Set<String>()

    private let retainsHistory: Bool

    init(retainsHistory: Bool = true) {
        self.retainsHistory = retainsHistory
    }

    var subscriptionNotice: DobbyLogEvent? { events.first(where: \.isSubscription) }
    private var diagnosticEvents: [DobbyLogEvent] { events.filter { !$0.isSubscription } }

    static var platformDefault: Self {
#if os(iOS)
        Self()
#else
        Self(retainsHistory: false)
#endif
    }

    private var awaitingResult = false

    mutating func beginUpload() {
        dismissedErrors.removeAll()
        awaitingResult = true
    }

    mutating func showFailure(_ message: String) {
        if !retainsHistory { removeCurrentError() }
        guard !message.isEmpty, !dismissedErrors.contains(message) else {
            currentErrorID = nil
            return
        }
        defer { awaitingResult = false }
        guard let index = events.firstIndex(where: { $0.content == .failure(message) }) else {
            currentErrorID = enqueue(.failure(message))
            return
        }
        currentErrorID = events[index].id
        // Only a new attempt changes chronology. Keep the row and its scroll position.
        if awaitingResult && index != events.count - 1 {
            let existing = events.remove(at: index)
            events.append(existing)
        }
    }

    mutating func showSuccess(_ reference: String?) {
        if !retainsHistory { removeCurrentResult() }
        if reference != nil { awaitingResult = false }
        currentResultID = reference.map { enqueue(.success($0)) }
    }

    mutating func showSubscription(_ message: String, failed: Bool) {
        removeSubscription()
        events.append(DobbyLogEvent(content: .subscription(message, failed: failed)))
    }

    mutating func removeSubscription() { events.removeAll(where: \.isSubscription) }

    mutating func showStorageWarning() { enqueue(.storage) }
    mutating func removeStorageWarning() { events.removeAll { $0.content == .storage } }
    mutating func removeCurrentError() { events.removeAll { $0.id == currentErrorID } }
    mutating func removeCurrentResult() { events.removeAll { $0.id == currentResultID } }

    mutating func close(_ event: DobbyLogEvent, suppressFailure: Bool) {
        // During Upload, every visible failure is from before the active attempt.
        if retainsHistory, suppressFailure, case .failure(let message) = event.content { dismissedErrors.insert(message) }
        events.removeAll { $0.id == event.id }
    }

    @discardableResult
    private mutating func enqueue(_ content: DobbyLogEvent.Content) -> UUID {
        let event = DobbyLogEvent(content: content)
        let next = Array(diagnosticEvents.suffix(2)) + [event]
        // Three explicit lines already exceed the regular row at the default font.
        // SwiftUI also reports wrapping after layout at the actual width.
        let long = next.filter { row in
            guard case .failure(let message) = row.content else { return false }
            return message.split(maxSplits: 2, omittingEmptySubsequences: false, whereSeparator: { $0.isNewline }).count > 2
        }
        let retained = long.count >= 2 ? next.suffix(2) : next[...]
        events.removeAll { row in !row.isSubscription && !retained.contains(where: { $0.id == row.id }) }
        events.append(event)
        return event.id
    }

    // Only a complete measurement of the current stack may evict a row.
    // Once reduced to two, even two long messages fit.
    func fitted(to heights: [UUID: CGFloat]) -> Self? {
        let events = diagnosticEvents
        guard events.count == 3,
              events.allSatisfy({ (heights[$0.id] ?? 0) > 0 }),
              // 44 pt action + two 2 pt insets + 1 pt separator, allowing rounding.
              events.filter({ (heights[$0.id] ?? 0) > 49 + 0.5 }).count >= 2 else { return nil }
        var fitted = self
        fitted.events.removeAll { $0.id == events[0].id }
        return fitted
    }
}
