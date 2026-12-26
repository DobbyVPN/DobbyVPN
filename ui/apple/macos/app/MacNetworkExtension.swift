import Foundation
import Network
import NetworkExtension
import Security
import SystemExtensions

private let tunnelID = "vpn.dobby.desktop.PacketTunnel"
private let protectionID = "vpn.dobby.desktop.Protection"

private let preferenceDiagnostics = MacDesktopSessionClient()

private func recordPreference(_ message: String, fields: [String: Any] = [:], level: String = "INFO") {
    do {
        try preferenceDiagnostics.appendDiagnostic(message, event: "macos.network-extension",
                                                    level: level, source: "macos-preferences", fields: fields)
    } catch {
        NSLog("DobbyVPN preference diagnostic write failed: %@", String(reflecting: error))
    }
}

private func hostError(_ message: String) -> NSError {
    NSError(domain: "vpn.dobby.desktop", code: 1, userInfo: [NSLocalizedDescriptionKey: message])
}

enum MacPendingApproval: String {
    case systemExtension = "system_extension"
    case contentFilter = "content_filter"
}

@MainActor
final class ExtensionRequest: NSObject, OSSystemExtensionRequestDelegate {
    private var completion: CheckedContinuation<Void, Error>?
    private var inventoryCompletion: CheckedContinuation<Bool, Error>?
    private let approval: MacExtensionApproval
    private let submitRequest: (OSSystemExtensionRequest) -> Void
    private let reportApproval: (MacPendingApproval?) -> Void

    /// Tests replace the system submission and the approval record's location.
    init(approval: MacExtensionApproval? = nil,
         submitRequest: @escaping (OSSystemExtensionRequest) -> Void = { OSSystemExtensionManager.shared.submitRequest($0) },
         reportApproval: @escaping (MacPendingApproval?) -> Void = { _ in }) {
        self.approval = approval ?? MacExtensionApproval(uiLogPath: preferenceDiagnostics.uiDiagnosticPath)
        self.submitRequest = submitRequest
        self.reportApproval = reportApproval
    }

    func requiresDeactivation(_ id: String) async throws -> Bool {
        let request = OSSystemExtensionRequest.propertiesRequest(forExtensionWithIdentifier: id, queue: .main)
        request.delegate = self
        return try await withCheckedThrowingContinuation { continuation in
            inventoryCompletion = continuation
            submitRequest(request)
        }
    }

    func submit(_ id: String, remove: Bool = false) async throws {
        recordPreference("Requesting system extension change", fields: ["identifier": id, "remove": remove])
        let request = remove
            ? OSSystemExtensionRequest.deactivationRequest(forExtensionWithIdentifier: id, queue: .main)
            : OSSystemExtensionRequest.activationRequest(forExtensionWithIdentifier: id, queue: .main)
        request.delegate = self
        try await withCheckedThrowingContinuation { continuation in
            completion = continuation
            submitRequest(request)
        }
    }
    nonisolated func requestNeedsUserApproval(_ request: OSSystemExtensionRequest) {
        recordPreference("Waiting for System Settings approval", fields: ["identifier": request.identifier])
        NSLog("DobbyVPN needs System Settings approval for %@", request.identifier)
        // The window shows the approval step while this request waits (#586).
        MainActor.assumeIsolated {
            approval.begin(identifier: request.identifier)
            reportApproval(.systemExtension)
        }
    }
    nonisolated func request(_ request: OSSystemExtensionRequest, actionForReplacingExtension existing: OSSystemExtensionProperties,
                             withExtension replacement: OSSystemExtensionProperties) -> OSSystemExtensionRequest.ReplacementAction { .replace }
    nonisolated func request(_ request: OSSystemExtensionRequest, didFinishWithResult result: OSSystemExtensionRequest.Result) {
        MainActor.assumeIsolated {
            approval.end()
            reportApproval(nil)
            if result == .completed { completion?.resume() }
            else { completion?.resume(throwing: hostError("Restart the Mac to finish the system extension request")) }
            completion = nil
        }
    }
    nonisolated func request(_ request: OSSystemExtensionRequest, didFailWithError error: Error) {
        MainActor.assumeIsolated {
            approval.end()
            reportApproval(nil)
            completion?.resume(throwing: error)
            completion = nil
            inventoryCompletion?.resume(throwing: error)
            inventoryCompletion = nil
        }
    }
    nonisolated func request(_ request: OSSystemExtensionRequest, foundProperties properties: [OSSystemExtensionProperties]) {
        // Completed deactivations can remain listed until the next reboot.
        let requiresRemoval = properties.contains { !$0.isUninstalling }
        Task { @MainActor in
            inventoryCompletion?.resume(returning: requiresRemoval)
            inventoryCompletion = nil
        }
    }
}

@MainActor
enum MacNetworkExtension {
    static func reportPendingApproval(_ approval: MacPendingApproval?) {
        let record: String
        switch approval {
        case .systemExtension?: record = "{\"pending_approval\":{\"kind\":\"system_extension\"}}\n"
        case .contentFilter?: record = "{\"pending_approval\":{\"kind\":\"content_filter\"}}\n"
        case nil: record = "{\"pending_approval\":null}\n"
        }
        FileHandle.standardOutput.write(Data(record.utf8))
    }

    static func run(_ args: [String]) -> Never {
        // The preference command runs alongside the user-facing app. Keep it
        // off the window server so its exit cannot replace the window identity.
        Task { @MainActor in
            do {
                if let operation = args.first, operation != "status" {
                    recordPreference("Starting Network Extension operation", fields: ["operation": operation])
                }
                try await perform(args)
                if let operation = args.first, operation != "status" {
                    recordPreference("Completed Network Extension operation", fields: ["operation": operation])
                }
                exit(EXIT_SUCCESS)
            } catch {
                let error = error as NSError
                recordPreference("Network Extension operation failed", fields: [
                    "operation": args.first ?? "", "domain": error.domain, "code": error.code,
                    "error": error.localizedDescription,
                ], level: "ERROR")
                FileHandle.standardError.write(Data("\(error.domain) \(error.code) \(error.localizedDescription)\n".utf8))
                exit(EXIT_FAILURE)
            }
        }
        // Network Extension delivers VPN status changes through the main run
        // loop. Keep that loop alive without registering another window app.
        RunLoop.main.add(Port(), forMode: .default)
        RunLoop.main.run()
        FileHandle.standardError.write(Data("Network Extension command run loop ended before completion\n".utf8))
        exit(EXIT_FAILURE)
    }

    private static func ownedVPN() async throws -> NETunnelProviderManager? {
        try await NETunnelProviderManager.loadAllFromPreferences().first {
            ($0.protocolConfiguration as? NETunnelProviderProtocol)?.providerBundleIdentifier == tunnelID
        }
    }

    private static func filter() async throws -> NEFilterManager {
        let filter = NEFilterManager.shared()
        try await filter.loadFromPreferences()
        return filter
    }

    private static func owned(_ filter: NEFilterManager) -> Bool {
        filter.providerConfiguration?.filterPacketProviderBundleIdentifier == protectionID
    }

    // Register before asking the OS to change state. Read status on the main
    // actor after each notification, including those queued during the request.
    private static func transition(_ connection: NEVPNConnection, start: Bool) async throws {
        let (updates, continuation) = AsyncStream<Void>.makeStream()
        let token = NotificationCenter.default.addObserver(forName: .NEVPNStatusDidChange,
            object: connection, queue: .main) { _ in continuation.yield(()) }
        defer {
            NotificationCenter.default.removeObserver(token)
            continuation.finish()
        }
        let terminal: [NEVPNStatus] = [.disconnected, .invalid]
        recordPreference("Requested VPN connection transition", fields: ["start": start, "status": connection.status.rawValue])
        if start {
            if connection.status == .connected { return }
            try connection.startVPNTunnel()
        } else {
            if terminal.contains(connection.status) { return }
            if connection.status != .disconnecting { connection.stopVPNTunnel() }
        }
        if start && connection.status == .connected || !start && terminal.contains(connection.status) { return }
        for await _ in updates {
            let status = connection.status
            recordPreference("Observed VPN connection status", fields: ["start": start, "status": status.rawValue])
            if start && status == .connected || !start && terminal.contains(status) { return }
            if start && terminal.contains(status) {
                if #available(macOS 13.0, *) {
                    try await connection.fetchLastDisconnectError()
                }
                throw hostError("Packet tunnel stopped before activation")
            }
        }
        throw hostError("Packet tunnel status observation ended")
    }

    // Recovery can begin while the physical interface is still down. macOS
    // rejects a tunnel start in that interval, before the provider can run.
    private static func waitForNetworkPath() async throws {
        let queue = DispatchQueue(label: "vpn.dobby.desktop.reconnect-path")
        var observation = 0
        while true {
            try Task.checkCancellation()
            observation += 1
            let monitor = NWPathMonitor()
            let (statuses, continuation) = AsyncStream<Network.NWPath.Status>.makeStream()
            let refresh = DispatchSource.makeTimerSource(queue: queue)
            // End only this observation. A silent or outdated monitor must not
            // hide a usable path, and a fresh observation can still be offline.
            // Finishing the stream also rejects subsequently queued updates.
            refresh.schedule(deadline: .now() + .seconds(60), leeway: .seconds(5))
            refresh.setEventHandler { continuation.finish() }
            monitor.pathUpdateHandler = { continuation.yield($0.status) }
            recordPreference("Waiting for network path before packet tunnel recovery",
                             fields: ["observation": observation])
            monitor.start(queue: queue)
            refresh.activate()
            defer {
                continuation.finish()
                refresh.cancel()
                monitor.cancel()
            }
            for await status in statuses {
                recordPreference("Observed network path before packet tunnel recovery",
                                 fields: ["observation": observation, "path_status": String(describing: status)])
                // A later monitor update can revoke readiness before the main actor drains this event.
                if status == .satisfied && monitor.currentPath.status == .satisfied { return }
            }
        }
    }

    private static func waitForStartupNetworkPath(budget: UInt64) async throws {
        let monitor = NWPathMonitor()
        let (paths, updates) = AsyncStream<Network.NWPath.Status>.makeStream(bufferingPolicy: .bufferingNewest(1))
        monitor.pathUpdateHandler = { updates.yield($0.status) }
        monitor.start(queue: DispatchQueue(label: "vpn.dobby.desktop.startup-path"))
        defer {
            monitor.cancel()
            updates.finish()
        }
        try await waitForStartupPath(paths, budget: budget)
    }

    static func waitForStartupPath(_ paths: AsyncStream<Network.NWPath.Status>, budget: UInt64) async throws {
        try await withThrowingTaskGroup(of: Void.self) { group in
            group.addTask {
                for await status in paths {
                    if status == .satisfied { return }
                }
                try Task.checkCancellation()
                throw hostError("Network path observation ended during automatic startup")
            }
            group.addTask {
                try await Task.sleep(nanoseconds: budget)
                throw hostError("Network path was unavailable during automatic startup")
            }
            defer { group.cancelAll() }
            _ = try await group.next()
        }
    }

    // A reply authorizes a single native operation. The service decides if
    // and when to continue. Keep preferences and the armed filter in place.
    static func requestStartupDecision(
        _ error: NSError, remaining: UInt64,
        input: FileHandle = .standardInput, output: FileHandle = .standardOutput
    ) async throws -> Bool {
        let (deadline, overflow) = DispatchTime.now().uptimeNanoseconds.addingReportingOverflow(remaining)
        guard !overflow, remaining > 0 else { return false }
        try Task.checkCancellation()
        let details: [String: Any] = [
            "domain": error.domain, "code": error.code, "remaining_ns": remaining,
        ]
        var record = try JSONSerialization.data(withJSONObject: ["startup_failure": details])
        record.append(10)
        try output.write(contentsOf: record)
        // A missing service response must never strand the preference helper.
        // This is the only reader of the dedicated command pipe.
        var descriptor = pollfd(fd: input.fileDescriptor, events: Int16(POLLIN), revents: 0)
        while true {
            try Task.checkCancellation()
            let current = DispatchTime.now().uptimeNanoseconds
            guard current < deadline else { return false }
            let ready = poll(&descriptor, 1, 0)
            if ready != 0 {
                guard ready > 0, descriptor.revents & Int16(POLLIN) != 0 else { return false }
                return try input.read(upToCount: 1) == Data([0x31])
            }
            try await Task.sleep(nanoseconds: min(20_000_000, deadline - current))
        }
    }

    static func startRestoredTunnel(
        budget: UInt64,
        waitForPath: (UInt64) async throws -> Void,
        authorize: (NSError, UInt64) async throws -> Bool = { try await requestStartupDecision($0, remaining: $1) },
        now: () -> UInt64 = { DispatchTime.now().uptimeNanoseconds },
        start: @MainActor () async throws -> Void
    ) async throws {
        let (deadline, overflow) = now().addingReportingOverflow(budget)
        guard !overflow else { throw hostError("Invalid startup budget") }
        // Admission expires even while waiting for the service. An admitted
        // transition can complete after the deadline.
        func admit() async throws {
            try Task.checkCancellation()
            let current = now()
            guard current < deadline else { throw hostError("Network path was unavailable during automatic startup") }
            try await waitForPath(deadline - current)
            try Task.checkCancellation()
            guard now() < deadline else { throw hostError("Network path was unavailable during automatic startup") }
        }
        try await admit()
        do {
            try await start()
        } catch {
            try Task.checkCancellation()
            let failedAt = now()
            guard failedAt < deadline,
                  try await authorize(error as NSError, deadline - failedAt) else { throw error }
            try await admit()
            try await start()
        }
        try Task.checkCancellation()
    }

    static func connect(
        _ args: [String],
        waitForPath: (UInt64) async throws -> Void,
        prepare: ([String: String]) async throws -> (@MainActor () async throws -> Void)
    ) async throws {
        let budget = args.count == 6 && args[4] == "startup-restore" ? UInt64(args[5]) : nil
        guard args.first == "connect", args.count == 4 || (budget ?? 0) > 0,
              args[1].count == 32, args[1].allSatisfy(\.isHexDigit), !args[2].isEmpty,
              UInt64(args[3]) != nil else { throw hostError("Invalid network generation") }
        let start = try await prepare(["connection": args[1], "session": args[2], "generation": args[3]])
        if let budget {
            try await startRestoredTunnel(budget: budget, waitForPath: waitForPath, start: start)
        } else {
            try await start()
        }
    }

    private static func saveVPN(_ vpn: NETunnelProviderManager, configuration: [String: String]?) async throws {
        let proto = NETunnelProviderProtocol()
        proto.providerBundleIdentifier = tunnelID
        proto.serverAddress = "DobbyVPN"
        proto.includeAllNetworks = true
        proto.excludeLocalNetworks = false
        if #available(macOS 13.3, *) {
            proto.excludeAPNs = false
            proto.excludeCellularServices = false
        }
        if #available(macOS 14.4, *) { proto.excludeDeviceCommunication = false }
        proto.providerConfiguration = configuration
        vpn.protocolConfiguration = proto
        vpn.localizedDescription = "DobbyVPN"
        vpn.isEnabled = true
        var fields: [String: Any] = [:]
        fields["session_id"] = configuration?["session"]
        fields["generation"] = configuration?["generation"]
        recordPreference("Saving packet tunnel preferences", fields: fields)
        try await vpn.saveToPreferences()
        try await vpn.loadFromPreferences()
    }

    /// Each extension waits for its own approval; Connect continues with the next one.
    static func activateExtensions(_ request: ExtensionRequest? = nil) async throws {
        let request = request ?? ExtensionRequest()
        for id in [protectionID, tunnelID] { try await request.submit(id) }
    }

    static func saveContentFilter(installing: Bool, reportApproval: (MacPendingApproval?) -> Void,
                                  save: () async throws -> Void) async rethrows {
        if installing { reportApproval(.contentFilter) }
        defer { if installing { reportApproval(nil) } }
        try await save()
    }

    private static func arm(reportApproval: (MacPendingApproval?) -> Void = { _ in }) async throws {
        let guardManager = try await filter()
        if let current = guardManager.providerConfiguration, current.filterPacketProviderBundleIdentifier != protectionID {
            throw hostError("A different content filter owns these preferences")
        }
        let installing = !owned(guardManager)
        if !owned(guardManager) || !guardManager.isEnabled {
            let config = NEFilterProviderConfiguration()
            config.filterPackets = true
            config.filterSockets = false
            config.filterPacketProviderBundleIdentifier = protectionID
            guardManager.localizedDescription = "DobbyVPN traffic protection"
            guardManager.providerConfiguration = config
            guardManager.isEnabled = true
            recordPreference("Saving enabled content filter preferences")
            try await saveContentFilter(installing: installing, reportApproval: reportApproval) {
                try await guardManager.saveToPreferences()
            }
            recordPreference("Saved enabled content filter preferences")
        }
    }

    private static func perform(_ args: [String]) async throws {
        switch args.first {
        case "status":
            let manager = try await filter()
            print(owned(manager) && manager.isEnabled ? "armed" : "idle")
        case "arm":
            // A cold restore, including an active upgrade from the PF client,
            // can be the first use of both system extensions and the VPN
            // configuration. Finish those approvals before enabling the filter.
            try await activateExtensions()
            if try await ownedVPN() == nil {
                try await saveVPN(NETunnelProviderManager(), configuration: nil)
            }
            try await arm()
        case "disarm":
            let manager = try await filter()
            if owned(manager) && manager.isEnabled {
                manager.isEnabled = false
                try await manager.saveToPreferences()
            }
            // A backend that restarted before loading its subscription can
            // have no connection key while its previous packet tunnel is live.
            if let vpn = try await ownedVPN() {
                try await transition(vpn.connection, start: false)
            }
        case "stop":
            guard args.count == 2 else { throw hostError("Missing connection identity") }
            if let vpn = try await ownedVPN(),
               let config = (vpn.protocolConfiguration as? NETunnelProviderProtocol)?.providerConfiguration,
               config["connection"] as? String == args[1] {
                try await transition(vpn.connection, start: false)
            }
        case "uninstall":
            let vpn = try await ownedVPN()
            let manager = try await filter()
            // A diagnostic app without installation entitlements cannot have
            // activated extensions. Leave an existing signed installation to
            // its entitled host if its preferences are present.
            guard let task = SecTaskCreateFromSelf(nil),
                  SecTaskCopyValueForEntitlement(task, "com.apple.developer.system-extension.install" as CFString, nil) as? Bool == true else {
                if vpn != nil || owned(manager) { throw hostError("Use the signed DobbyVPN installer to remove the existing protected configuration") }
                return
            }
            // Uninstall is an explicit release of protection. Restore direct
            // traffic before waiting for the tunnel to finish disconnecting.
            if owned(manager) { try await manager.removeFromPreferences() }
            if let vpn {
                try await transition(vpn.connection, start: false)
                try await vpn.removeFromPreferences()
            }
            for id in [protectionID, tunnelID] {
                do {
                    let request = ExtensionRequest()
                    let requiresRemoval = try await request.requiresDeactivation(id)
                    recordPreference("Checked system extension removal state", fields: [
                        "identifier": id, "requires_removal": requiresRemoval,
                    ])
                    if requiresRemoval { try await request.submit(id, remove: true) }
                }
                catch let error as NSError where error.domain == OSSystemExtensionErrorDomain &&
                    error.code == OSSystemExtensionError.Code.extensionNotFound.rawValue { continue }
            }
        case "connect":
            try await connect(args, waitForPath: waitForStartupNetworkPath) { configuration in
                let reporter: (MacPendingApproval?) -> Void = { reportPendingApproval($0) }
                try await activateExtensions(ExtensionRequest(reportApproval: reporter))
                let vpn = try await ownedVPN() ?? NETunnelProviderManager()
                try await transition(vpn.connection, start: false)
                try await saveVPN(vpn, configuration: configuration)
                // Both preference approvals precede traffic interruption. The
                // packet provider waits for the independently running filter.
                try await arm(reportApproval: reporter)
                return { try await transition(vpn.connection, start: true) }
            }
        case "reconnect":
            guard args.count == 2, let vpn = try await ownedVPN(),
                  (vpn.protocolConfiguration as? NETunnelProviderProtocol)?.providerConfiguration?["connection"] as? String == args[1]
            else { throw hostError("Desktop network generation has retired") }
            let guardManager = try await filter()
            guard owned(guardManager), guardManager.isEnabled else { throw hostError("Independent traffic protection is unavailable") }
            // The control service confirmed this provider's socket disappeared.
            // macOS can still report connected or disconnecting for that process.
            try await transition(vpn.connection, start: false)
            try await waitForNetworkPath()
            try Task.checkCancellation()
            try await transition(vpn.connection, start: true)
        default: throw hostError("Unknown Network Extension operation")
        }
    }
}
