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
