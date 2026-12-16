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
