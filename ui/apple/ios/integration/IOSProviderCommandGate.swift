import Foundation

/// Holds app commands until the provider has attached its saved source store.
public final class IOSProviderCommandGate {
    private let lock = NSLock()
    private var registration: Result<Void, Error>?
    private var pending: [(Error?) -> Void] = []

    public init() {}

    public func submit(_ completion: @escaping (Error?) -> Void) {
        lock.lock()
        guard let registration else {
            pending.append(completion)
            lock.unlock()
            return
        }
        lock.unlock()
        switch registration {
        case .success: completion(nil)
        case let .failure(error): completion(error)
        }
    }

    public func finishRegistration(_ result: Result<Void, Error>) {
        lock.lock()
        guard registration == nil else {
            lock.unlock()
            return
        }
        registration = result
        let completions = pending
        pending = []
        lock.unlock()
        let error: Error?
        switch result {
        case .success: error = nil
        case let .failure(failure): error = failure
        }
        for completion in completions { completion(error) }
    }
}

/// Holds only manual subscription commands until that provider has observed a path.
public final class IOSSubscriptionPathGate<Monitor: Equatable, Path: Equatable> {
    private let lock = NSLock()
    private var monitor: Monitor?
    private var firstPath = IOSSubscriptionPathGate.pendingSignal()
    private var observation: (path: Path, revision: Int64)?
    private var stopped = false

    public init() {}

    deinit { releaseUnobservedPath() }

    public func start(monitor: Monitor, invalidatePrevious: () -> Void) {
        lock.lock()
        defer { lock.unlock() }
        if self.monitor != nil { invalidatePrevious() }
        if self.monitor != nil || stopped {
            releaseUnobservedPath()
            firstPath = Self.pendingSignal()
            observation = nil
            stopped = false
        }
        self.monitor = monitor
    }

    /// Calls the owner while holding the path lock, so the baseline and its
    /// Go revision become visible together.
    public func observe(monitor: Monitor, path: Path, revision: (Bool) -> Int64) {
        lock.lock()
        defer { lock.unlock() }
        guard self.monitor == monitor, observation?.path != path else { return }
        let previouslyObserved = observation != nil
        let stamp = revision(previouslyObserved)
        observation = (path, stamp)
        if !previouslyObserved { firstPath.leave() }
    }

    public func dispatch(_ command: IOSProviderCommand?, timeout: TimeInterval,
                         send: (Int64?) -> Data, pathUnavailable: () -> Data) -> Data {
        guard let command, command.requiresSubscriptionPath else { return send(nil) }
        guard let revision = waitForRevision(timeout: timeout) else {
            let failure = pathUnavailable()
            return (try? IOSProviderResponse(requestID: command.requestID, kind: .transport, payload: failure).encoded())
                ?? failure
        }
        return send(revision)
    }

    public func waitForRevision(timeout: TimeInterval) -> Int64? {
        lock.lock()
        let signal = firstPath
        lock.unlock()

        guard signal.wait(timeout: .now() + timeout) == .success else { return nil }
        lock.lock()
        defer { lock.unlock() }
        guard !stopped, firstPath === signal else { return nil }
        return observation?.revision
    }

    public func stop(invalidate: () -> Void) {
        lock.lock()
        defer { lock.unlock() }
        guard !stopped else { return }
        invalidate()
        releaseUnobservedPath()
        monitor = nil
        observation = nil
        stopped = true
    }

    private static func pendingSignal() -> DispatchGroup {
        let signal = DispatchGroup()
        signal.enter()
        return signal
    }

    private func releaseUnobservedPath() {
        if observation == nil && !stopped { firstPath.leave() }
    }
}
