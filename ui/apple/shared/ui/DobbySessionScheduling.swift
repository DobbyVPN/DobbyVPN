import Combine
import Foundation

@MainActor
protocol DobbySessionScheduledWork: AnyObject {
    func cancel()
}

@MainActor
protocol DobbySessionDebounceScheduling {
    func schedule(afterNanoseconds delay: UInt64, action: @escaping @MainActor () -> Void) -> any DobbySessionScheduledWork
}

@MainActor
private final class TaskScheduledWork: DobbySessionScheduledWork {
    var task: Task<Void, Never>?

    func cancel() { task?.cancel() }
}

@MainActor
struct SystemSessionDebounceScheduler: DobbySessionDebounceScheduling {
    func schedule(afterNanoseconds delay: UInt64, action: @escaping @MainActor () -> Void) -> any DobbySessionScheduledWork {
        let work = TaskScheduledWork()
        work.task = Task {
            do { try await Task.sleep(nanoseconds: delay) } catch { return }
            guard !Task.isCancelled else { return }
            action()
        }
        return work
    }
}

@MainActor
final class DobbyCopyConfirmation: ObservableObject {
    @Published private(set) var isCopied = false
    private let scheduler: any DobbySessionDebounceScheduling
    private var resetWork: (any DobbySessionScheduledWork)?
    private var revision: UInt64 = 0

    init(scheduler: (any DobbySessionDebounceScheduling)? = nil) {
        self.scheduler = scheduler ?? SystemSessionDebounceScheduler()
    }

    func observe(_ observation: ErrorCopyObservation) {
        guard observation.phase == "completed", observation.accepted != false else { return }
        show()
    }

    func performCopy(_ write: () -> Bool, announce: () -> Void) {
        guard write() else {
            reset()
            return
        }
        show()
        announce()
    }

    private func show() {
        resetWork?.cancel()
        revision &+= 1
        let currentRevision = revision
        isCopied = true
        resetWork = scheduler.schedule(afterNanoseconds: 2_000_000_000) { [weak self] in
            guard let self, self.revision == currentRevision else { return }
            self.isCopied = false
            self.resetWork = nil
        }
    }

    func reset() {
        revision &+= 1
        resetWork?.cancel()
        resetWork = nil
        isCopied = false
    }
}

typealias DobbyErrorCopyConfirmation = DobbyCopyConfirmation

enum DobbyNoticeDismissal {
    case success, passiveWarning, manual

    var delayNanoseconds: UInt64? {
        switch self {
        case .success: return 5_000_000_000
        case .passiveWarning: return 10_000_000_000
        case .manual: return nil
        }
    }
}

/// Tracks the iOS copy displayed when an authoritative provider snapshot is
/// unavailable. Keep elapsed time and a visible notice for a return to the
/// same local record. Only the provider controls its own configured snapshot.
@MainActor
public final class DobbySavedProfilesUse: ObservableObject {
    @Published private(set) var visible = false
    private var inventory: DobbySavedInventory?
    private var scheduled: (any DobbySessionScheduledWork)?
    private var owner = UUID()
    private let scheduler: any DobbySessionDebounceScheduling

    public convenience init() {
        self.init(scheduler: SystemSessionDebounceScheduler())
    }

    init(scheduler: any DobbySessionDebounceScheduling) {
        self.scheduler = scheduler
    }

    func observe(_ current: DobbySavedInventory?, visibleInSnapshot: Bool) {
        let previousDate = inventory?.acceptedAt ?? ""
        let currentDate = current?.acceptedAt ?? ""
        let replacedRecord = !previousDate.isEmpty && !currentDate.isEmpty && previousDate != currentDate
        if current?.sourceURL != inventory?.sourceURL || current?.digest != inventory?.digest || replacedRecord {
            scheduled?.cancel()
            owner = UUID()
            visible = false
            if current != nil && !visibleInSnapshot {
                let currentOwner = owner
                scheduled = scheduler.schedule(afterNanoseconds: 30_000_000_000) { [weak self] in
                    guard let self, self.owner == currentOwner else { return }
                    self.visible = true
                }
            }
        }
        inventory = current
        if visibleInSnapshot && !visible {
            scheduled?.cancel()
            visible = true
        }
    }
}
