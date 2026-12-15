import Foundation

/// Presentation snapshots survive the next upload resetting its working fields.
/// Stable identity keeps an existing error’s scroll position on repeated reports.
struct DobbyLogEvent: Identifiable {
    enum Content: Equatable {
        case storage, success(String), failure(String)
    }
    let id = UUID()
    let content: Content
}

struct DobbyLogEventQueue {
    private(set) var events: [DobbyLogEvent] = []
    private(set) var currentErrorID: UUID?
    private(set) var currentResultID: UUID?
    private var dismissedErrors = Set<String>()

    static var platformDefault: Self? {
#if os(iOS)
        Self()
#else
        nil
#endif
    }

    mutating func beginUpload() { dismissedErrors.removeAll() }

    mutating func showFailure(_ message: String) {
        guard !message.isEmpty, !dismissedErrors.contains(message) else {
            currentErrorID = nil
            return
        }
        currentErrorID = events.first { $0.content == .failure(message) }?.id ?? enqueue(.failure(message))
    }

    mutating func showSuccess(_ reference: String?) {
        currentResultID = reference.map { enqueue(.success($0)) }
    }

    mutating func showStorageWarning() { enqueue(.storage) }
    mutating func removeStorageWarning() { events.removeAll { $0.content == .storage } }
    mutating func removeCurrentError() { events.removeAll { $0.id == currentErrorID } }
    mutating func removeCurrentResult() { events.removeAll { $0.id == currentResultID } }

    mutating func close(_ event: DobbyLogEvent, suppressFailure: Bool) {
        // During Upload, every visible failure is from before the active attempt.
        if suppressFailure, case .failure(let message) = event.content { dismissedErrors.insert(message) }
        events.removeAll { $0.id == event.id }
    }

    @discardableResult
    private mutating func enqueue(_ content: DobbyLogEvent.Content) -> UUID {
        let event = DobbyLogEvent(content: content)
        let next = Array(events.suffix(2)) + [event]
        // Three explicit lines already exceed the regular row at the default font.
        // SwiftUI also reports wrapping after layout at the actual width.
        let long = next.filter { row in
            guard case .failure(let message) = row.content else { return false }
            return message.split(maxSplits: 2, omittingEmptySubsequences: false, whereSeparator: { $0.isNewline }).count > 2
        }
        events = long.count >= 2 ? Array(next.suffix(2)) : next
        return event.id
    }

    // Only a complete measurement of the current stack may evict a row.
    // Once reduced to two, even two long messages fit.
    func fitted(to heights: [UUID: CGFloat]) -> Self? {
        guard events.count == 3,
              events.allSatisfy({ (heights[$0.id] ?? 0) > 0 }),
              // 44 pt action + two 2 pt insets + 1 pt separator, allowing rounding.
              events.filter({ (heights[$0.id] ?? 0) > 49 + 0.5 }).count >= 2 else { return nil }
        var fitted = self
        fitted.events.removeFirst()
        return fitted
    }
}
