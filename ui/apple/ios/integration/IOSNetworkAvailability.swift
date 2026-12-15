import Foundation
import Network

/// The containing app's physical path, independent of provider startup.
public final class IOSNetworkAvailability: @unchecked Sendable {
    public static let shared = IOSNetworkAvailability()
    public static let didChange = Notification.Name("DobbyNetworkAvailabilityDidChange")

    private let monitor = NWPathMonitor()
    private let queue = DispatchQueue(label: "vpn.dobby.app.network-availability")
    private let lock = NSLock()
    private var observation: Bool?

    public var available: Bool? {
        lock.lock()
        defer { lock.unlock() }
        return observation
    }

    private init() {
        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let available = path.status == .satisfied
            self.lock.lock()
            let changed = self.observation != available
            self.observation = available
            self.lock.unlock()
            guard changed else { return }
            IOSAppCompositionRoot.logsRepository.writeLog(
                log: "[network-availability] status=\(path.status) available=\(available)"
            )
            NotificationCenter.default.post(name: Self.didChange, object: self)
        }
        monitor.start(queue: queue)
    }

    deinit { monitor.cancel() }
}
