import NetworkExtension
import DobbyVPNRuntime
import os
import IOSIntegration
import Foundation
import Darwin
import SystemConfiguration
import Network

private enum GomobileProviderSessionClient {
    static func call(method: String, operationID: String, params: Data, rawConfiguration: Data?, pathRevision: Int64?) -> Data {
        let bytes = rawConfiguration ?? Data()
        let hasConfiguration = rawConfiguration != nil
        if let pathRevision {
            let response = DobbyvpnCallSessionJSONOnSubscriptionPath(operationID, method, params, bytes, hasConfiguration, pathRevision)
            return Data(response.utf8)
        }
        return Data(DobbyvpnCallSessionJSON(operationID, method, params, bytes, hasConfiguration).utf8)
    }
}

// gomobile emits both an Objective-C protocol and a proxy class with the
// same name. Swift imports the protocol as `DobbyvpnPlatformCallbacksProtocol`
// to disambiguate it from the proxy class; conforming to the class name would
// be interpreted as illegal multiple class inheritance on Simulator builds.
/// Go snapshots are authoritative; callbacks synchronize native tunnel state.
private final class IOSPlatformCallbacks: NSObject, DobbyvpnPlatformCallbacksProtocol {
    private let acquireHandler: (_ sessionID: String?, _ generation: Int64, _ dnsServersJSON: String?) -> String
    private let releaseHandler: (_ sessionID: String?, _ generation: Int64, _ timeoutMillis: Int64) -> String
    private let networkHandler: (_ sessionID: String?, _ generation: Int64) -> String
    private let protectHandler: (_ sessionID: String?, _ generation: Int64, _ fd: Int32) -> Bool
    private let stateHandler: (
        _ sessionID: String?,
        _ generation: Int64,
        _ state: String?,
        _ failureCode: String?
    ) -> Void

    init(
        acquireHandler: @escaping (_ sessionID: String?, _ generation: Int64, _ dnsServersJSON: String?) -> String,
        releaseHandler: @escaping (_ sessionID: String?, _ generation: Int64, _ timeoutMillis: Int64) -> String,
        networkHandler: @escaping (_ sessionID: String?, _ generation: Int64) -> String,
        protectHandler: @escaping (_ sessionID: String?, _ generation: Int64, _ fd: Int32) -> Bool,
        stateHandler: @escaping (
            _ sessionID: String?,
            _ generation: Int64,
            _ state: String?,
            _ failureCode: String?
        ) -> Void
    ) {
        self.acquireHandler = acquireHandler
        self.releaseHandler = releaseHandler
        self.networkHandler = networkHandler
        self.protectHandler = protectHandler
        self.stateHandler = stateHandler
        super.init()
    }

    func acquireTunnel(_ sessionID: String?, generation: Int64, dnsServersJSON: String?) -> String {
        acquireHandler(sessionID, generation, dnsServersJSON)
    }

    func releaseTunnel(_ sessionID: String?, generation: Int64, fd: Int32, timeoutMillis: Int64) -> String {
        // Go owns and closes the duplicated descriptor before this callback.
        // The callback remains synchronous so OS routes are removed before Go
        // can publish cleanup-complete IDLE.
        return releaseHandler(sessionID, generation, timeoutMillis)
    }

    func protectSocket(_ sessionID: String?, generation: Int64, fd: Int32) -> Bool {
        // BSD sockets opened by the packet tunnel provider are excluded from
        // its own tunnel by NetworkExtension. This callback remains in the
        // shared platform contract; iOS has no additional socket option.
        return protectHandler(sessionID, generation, fd)
    }

    func underlyingNetwork(_ sessionID: String?, generation: Int64) -> String {
        networkHandler(sessionID, generation)
    }

    func publishState(
        _ sessionID: String?,
        generation: Int64,
        state: String?,
        failureCode: String?
    ) {
        stateHandler(sessionID, generation, state, failureCode)
    }

    func loadActivation() -> String {
        SharedKeychainSecretStore.shared.string(for: SharedKeychainSecretStore.activationKey) ?? ""
    }

    func saveActivation(_ value: String?) -> Bool {
        guard let value else { return false }
        return SharedKeychainSecretStore.shared.set(value, for: SharedKeychainSecretStore.activationKey)
    }

    func loadAcceptedRecord(_ errorPointer: NSErrorPointer) -> String {
        do {
            return try DobbyConfigsRepositoryImpl.shared.loadAcceptedRecord()
        } catch {
            errorPointer?.pointee = error as NSError
            return ""
        }
    }

    func saveAcceptedRecord(_ value: String?) throws {
        guard let value else { throw CocoaError(.fileWriteInvalidFileName) }
        try DobbyConfigsRepositoryImpl.shared.saveAcceptedRecord(value)
    }

    func clearAcceptedRecord() throws {
        try DobbyConfigsRepositoryImpl.shared.clearAcceptedRecord()
    }

    func loadSourceURL() -> String {
        DobbyConfigsRepositoryImpl.shared.getConnectionURL()
    }

    func saveSourceURL(_ value: String?) -> Bool {
        guard let value else { return false }
        return DobbyConfigsRepositoryImpl.shared.setConnectionURL(connectionURL: value)
    }

    func clearSourceURL() -> Bool {
        DobbyConfigsRepositoryImpl.shared.clearConnectionURL()
    }
}

class PacketTunnelProvider: NEPacketTunnelProvider {
    private let commandDiagnosticSampler = IOSCommandLogSampler()
    private let launchId = UUID().uuidString
    private let resourceQueue = DispatchQueue(label: "vpn.dobby.provider-resources")
    private var resourceTimer: DispatchSourceTimer?
    private var pressureSource: DispatchSourceMemoryPressure?
    private var systemPressure = IOSFlowPressure.normal
    private var resourceOwner: (session: String, generation: Int64)?
    private var resourceAsleep = false
    private var resourceInterval = DispatchTimeInterval.milliseconds(250)
    private var resourceRecord: IOSProviderRunRecord?
    private var savedResourcePeak: UInt64 = 0
    private var savedAdmission = ""
    private var lastResourceWrite: TimeInterval = 0
    private var resourcePath: URL { IOSAppCompositionRoot.sharedLogPath("provider-run.json") }
    let tunnelId = UUID().uuidString

    // The containing app writes opaque configuration bytes to this shared
    // encrypted Keychain mailbox before asking NetworkExtension to start; the
    // provider is the only process that hands them to Go's configuration parser.

    private let loggerError = DobbyvpnInitLoggerError(IOSAppCompositionRoot.goLogFilePath().path)
    lazy var logs = DobbyLogStore(path: IOSAppCompositionRoot.goLogFilePath(), enabled: loggerError.isEmpty)
    private let secrets = SharedKeychainSecretStore.shared
    private let commandGate = IOSProviderCommandGate()
    let commandQueue = DispatchQueue(label: "vpn.dobby.app.tunnel.session-command", attributes: .concurrent)
    let settingsQueue = DispatchQueue(label: "vpn.dobby.app.tunnel.settings")
    var callbackBridge: AnyObject?
    private func registerPlatform() throws {
        let bridge = IOSPlatformCallbacks(
            acquireHandler: { sessionID, generation, dnsServersJSON in
                self.acquireTunnel(sessionID: sessionID, generation: generation, dnsServersJSON: dnsServersJSON)
            },
            releaseHandler: { sessionID, generation, timeoutMillis in
                self.releaseTunnel(sessionID: sessionID, generation: generation, timeoutMillis: timeoutMillis)
            },
            networkHandler: { sessionID, generation in
                self.underlyingNetwork(sessionID: sessionID, generation: generation)
            },
            protectHandler: { sessionID, generation, fd in
                self.settingsQueue.sync {
                    fd >= 0 && self.networkSession == sessionID && self.networkGeneration == generation
                }
            },
            stateHandler: { sessionID, generation, state, failureCode in
                self.handleGoPublishedState(sessionID: sessionID, generation: generation, state: state, failureCode: failureCode)
            }
        )
        let failure = DobbyvpnRegisterSessionPlatform(bridge)
        guard failure.isEmpty else { throw sessionError(failure) }
        callbackBridge = bridge
    }
    lazy var settingsOwner = TunnelSettingsOwner { [weak self] level, message in
        self?.logs.writeLog(level: level, log: message)
    }

    var pathMonitor: Network.NWPathMonitor?
    var lastPathSignature: String?
    var lastFlowPath: String?
    let physicalPathLock = NSLock()
    var physicalPath: Network.NWPath?
    let subscriptionPath = IOSSubscriptionPathGate<ObjectIdentifier, Network.NWPath>()
    private static let subscriptionPathTimeout: TimeInterval = 2
    var physicalRevision: UInt64 = 0
    var networkSession: String?
    var networkGeneration: Int64 = -1

    private func fixedCString<T>(_ value: inout T) -> String {
        withUnsafePointer(to: &value) { pointer in
            pointer.withMemoryRebound(to: CChar.self, capacity: MemoryLayout<T>.size) { cString in
                String(cString: cString)
            }
        }
    }

    private func logSystemInfo(osVersionString: String) {
        let processInfo = ProcessInfo.processInfo
        var sysname = "unknown"
        var release = "unknown"
        var version = "unknown"
        var machine = "unknown"

        var uts = utsname()
        if uname(&uts) == 0 {
            var utsSysname = uts.sysname
            var utsRelease = uts.release
            var utsVersion = uts.version
            var utsMachine = uts.machine
            sysname = fixedCString(&utsSysname)
            release = fixedCString(&utsRelease)
            version = fixedCString(&utsVersion)
            machine = fixedCString(&utsMachine)
        } else {
            let code = errno
            logs.writeLog(level: "WARN",
                log: "[tunnel:\(tunnelId)] uname failed errno=\(code) error=\(String(cString: strerror(code)))"
            )
        }

        logs.writeLog(
            log: "[tunnel:\(tunnelId)] OS platform=iOS osVersion=\(osVersionString) " +
                "osDescription=\(processInfo.operatingSystemVersionString) " +
                "process=\(processInfo.processName) kernel=\(sysname) " +
                "kernelRelease=\(release) kernelVersion=\(version) " +
                "machine=\(machine)"
        )
    }

    func logInterfacesDetailed(label: String) {
        logs.writeLog(log: "[Interfaces] ========== INTERFACES: \(label) ==========")
        var ifaddrPtr: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&ifaddrPtr) == 0, let first = ifaddrPtr else {
            let code = errno
            logs.writeLog(level: "WARN",
                log: "[Interfaces] getifaddrs failed errno=\(code) error=\(String(cString: strerror(code)))"
            )
            logs.writeLog(log: "[Interfaces] ========== INTERFACES: END_\(label) ==========")
            return
        }
        defer {
            freeifaddrs(ifaddrPtr)
            logs.writeLog(log: "[Interfaces] ========== INTERFACES: END_\(label) ==========")
        }

        var ptr: UnsafeMutablePointer<ifaddrs>? = first
        var count = 0
        while let current = ptr {
            count += 1
            let name = String(cString: current.pointee.ifa_name)
            let flags = current.pointee.ifa_flags
            let family = current.pointee.ifa_addr?.pointee.sa_family
            let familyDescription = family.map { String($0) } ?? "nil"
            let address = addressDescription(current.pointee.ifa_addr)
            logs.writeLog(
                log: "[DEBUG][Interfaces] \(label) name=\(name) family=\(familyDescription) " +
                    "flags=0x\(String(flags, radix: 16)) address=\(address)"
            )
            ptr = current.pointee.ifa_next
        }
        if count == 0 {
            logs.writeLog(log: "[DEBUG][Interfaces] \(label) no interfaces visible")
        }
    }

    private func addressDescription(_ addr: UnsafePointer<sockaddr>?) -> String {
        guard let addr else { return "nil" }
        var host = [CChar](repeating: 0, count: Int(NI_MAXHOST))
        let length: socklen_t
        switch Int32(addr.pointee.sa_family) {
        case AF_INET:
            length = socklen_t(MemoryLayout<sockaddr_in>.size)
        case AF_INET6:
            length = socklen_t(MemoryLayout<sockaddr_in6>.size)
        default:
            return "family=\(addr.pointee.sa_family)"
        }
        if getnameinfo(addr, length, &host, socklen_t(host.count), nil, 0, NI_NUMERICHOST) == 0 {
            return String(cString: host)
        }
        return "family=\(addr.pointee.sa_family) getnameinfoErr=\(errno)"
    }

    private func physicalFootprint() -> (UInt64?, kern_return_t) {
        var info = task_vm_info_data_t()
        var count = mach_msg_type_number_t(MemoryLayout.size(ofValue: info) / MemoryLayout<integer_t>.size)
        let capacity = Int(count)
        let result = withUnsafeMutablePointer(to: &info) { ptr in
            ptr.withMemoryRebound(to: integer_t.self, capacity: capacity) {
                task_info(mach_task_self_, task_flavor_t(TASK_VM_INFO), $0, &count)
            }
        }
        return (result == KERN_SUCCESS ? info.phys_footprint : nil, result)
    }

    func logResources(_ event: String) {
        let (bytes, result) = physicalFootprint()
        let footprint = bytes.map(String.init) ?? "unavailable(mach=\(result))"
        logs.writeLog(log: "[tunnel:\(tunnelId)] resources event=\(event) footprint_bytes=\(footprint) \(DobbyvpnResourceDiagnostics())")
    }

    @discardableResult
    private func persistResources() -> Bool {
        guard let resourceRecord else { return false }
        defer { lastResourceWrite = ProcessInfo.processInfo.systemUptime }
        do {
            try resourceRecord.save(to: resourcePath)
            savedResourcePeak = resourceRecord.peakBytes
            return true
        } catch {
            logs.writeLog(level: "ERROR", log: "[tunnel] resource checkpoint failed: \(error)")
            return false
        }
    }

    private func beginResourceRecord() {
        resourceQueue.sync {
            resourceAsleep = false
            do {
                let previous = try IOSProviderRunRecord.load(from: resourcePath)
                if let previous, previous.launchID != launchId, previous.protected {
                    logs.writeLog(level: "WARN", log: "[tunnel] unexpected previous launch=\(previous.launchID) " +
                                  "peak_footprint_bytes=\(previous.peakBytes) \(previous.peakResources) " +
                                  "latest=[\(previous.latestResources ?? "")]")
                }
                resourceRecord = IOSProviderRunRecord(launchID: launchId, replacing: previous)
            } catch {
                logs.writeLog(level: "ERROR", log: "[tunnel] resource checkpoint read failed: \(error)")
                resourceRecord = IOSProviderRunRecord(launchID: launchId, replacing: nil)
            }
            persistResources()
        }
    }

    func recordProtection(_ protected: Bool, sessionID: String? = nil, generation: Int64 = 0) {
        resourceQueue.sync {
            guard resourceRecord?.protected != protected, resourceRecord != nil else { return }
            resourceRecord?.protected = protected
            if protected, let sessionID {
                resourceOwner = (sessionID, generation)
                systemPressure = .normal
                let source = DispatchSource.makeMemoryPressureSource(eventMask: [.normal, .warning, .critical], queue: resourceQueue)
                source.setEventHandler { [weak self] in
                    guard let self, self.resourceOwner?.session == sessionID,
                          self.resourceOwner?.generation == generation,
                          let source = self.pressureSource else { return }
                    let events = source.data
                    self.systemPressure = events.contains(.critical) ? .critical : events.contains(.warning) ? .warning : .normal
                    self.sampleResourcePeak()
                }
                pressureSource = source
                source.resume()
            } else {
                pressureSource?.cancel()
                pressureSource = nil
                resourceOwner = nil
            }
            updateResourceTimer()
            persistResources()
        }
    }

    private func updateResourceTimer() {
        guard resourceOwner != nil, !resourceAsleep else {
            resourceTimer?.cancel()
            resourceTimer = nil
            return
        }
        guard resourceTimer == nil else { return }
        let timer = DispatchSource.makeTimerSource(queue: resourceQueue)
        resourceInterval = .milliseconds(250)
        timer.schedule(deadline: .now(), repeating: resourceInterval, leeway: .milliseconds(50))
        timer.setEventHandler { [weak self] in self?.sampleResourcePeak() }
        resourceTimer = timer
        timer.resume()
    }

    func retirePhysicalPathFlows(revision: UInt64) {
        let attempt = DobbyvpnActiveFlowGeneration()
        guard attempt > 0, let owner = resourceQueue.sync(execute: { resourceOwner }) else { return }
        commandQueue.async {
            _ = DobbyvpnCloseFlowsForPath(owner.session, owner.generation, attempt, Int64(clamping: revision))
        }
    }

    private func sampleResourcePeak() {
        guard var record = resourceRecord, record.protected, let owner = resourceOwner else { return }
        let pressure = IOSFlowPressure.effective(system: systemPressure, availableBytes: UInt64(os_proc_available_memory()))
        _ = DobbyvpnSetFlowPressure(owner.session, owner.generation, pressure.rawValue)
        let resources = DobbyvpnResourceDiagnostics()
        let idle = resources.contains(" activeTCP=0 ") && resources.contains(" activeUDP=0 ")
        let interval: DispatchTimeInterval = pressure == .normal && idle ? .seconds(2) : .milliseconds(250)
        if interval != resourceInterval {
            resourceInterval = interval
            resourceTimer?.schedule(deadline: .now() + interval, repeating: interval, leeway: .milliseconds(50))
        }
        if let bytes = physicalFootprint().0, bytes > record.peakBytes {
            record.peakBytes = bytes
            record.peakResources = resources
        }
        // TCP admission counters keep changing after the footprint peak, so the
        // latest sample is kept too and saved when those counters change.
        record.latestResources = resources
        resourceRecord = record
        let admission = resources.range(of: " admitActiveTCP=").map { String(resources[$0.lowerBound...]) } ?? ""
        let elapsed = ProcessInfo.processInfo.systemUptime - lastResourceWrite
        let peakChanged = record.peakBytes > savedResourcePeak &&
            (elapsed >= 1 || record.peakBytes - savedResourcePeak >= 4 * 1024 * 1024)
        // A failed save keeps the old value, so the counters are retried later.
        if peakChanged || (admission != savedAdmission && elapsed >= 1), persistResources() {
            savedAdmission = admission
        }
    }

    override func startTunnel(options: [String: NSObject]?) async throws {
        do {
            guard loggerError.isEmpty else { throw sessionError("LOGGER_INITIALIZATION_FAILED: \(loggerError)") }
            let tid = UInt64(pthread_mach_thread_np(pthread_self()))
            let osVersion = ProcessInfo.processInfo.operatingSystemVersion
            let osVersionString = "\(osVersion.majorVersion).\(osVersion.minorVersion).\(osVersion.patchVersion)"
            let optionKeys = options?.keys.sorted().joined(separator: ",") ?? "(none)"
            logSystemInfo(osVersionString: osVersionString)
            logs.writeLog(log: "[Interfaces] iOS version: \(osVersionString)")
            logs.writeLog(log: "[tunnel:\(tunnelId)] startTunnel tid=\(tid) launchId=\(launchId) optionKeys=\(optionKeys)")
            logResources("activation")
            logInterfacesDetailed(label: "BEFORE_VPN_TUNNEL")

            // Initialize diagnostics before retaining OS callbacks. A failed
            // logger must not leave a callback cycle owning a rejected provider.
            try registerPlatform()
            commandGate.finishRegistration(.success(()))
        } catch {
            commandGate.finishRegistration(.failure(error))
            throw error
        }
        beginResourceRecord()
        logs.writeLog(log: "[tunnel:\(tunnelId)] control mode ready; waiting for session command")
        startPathLogging()
        logInitialNetworkPath(timeout: 1.0)
        logs.writeLog(log: "service_logger_init result=success state=ready")
        logs.writeLog(log: "[tunnel:\(tunnelId)] control-mode logger ready")
        if (options?["dobby_control_only"] as? NSNumber)?.boolValue != true {
            // System Settings and On Demand supply no app-only control flag.
            // Go owns loading, selection, retries and the protected failure state.
            let reply = DobbyvpnRestoreSession()
            guard let data = reply.data(using: .utf8),
                  let result = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  result["ok"] as? Bool == true else {
                logs.writeLog(level: "ERROR", log: "[tunnel:\(tunnelId)] automatic startup failed: \(reply)")
                await teardownForStop(reason: "automatic startup failed", completionHandler: {})
                throw sessionError(reply)
            }
            logs.writeLog(log: "[tunnel:\(tunnelId)] automatic startup acquired protection: \(reply)")
        }
    }

    private func sessionError(_ code: String) -> NSError {
        NSError(
            domain: "PacketTunnelProvider.sessionapi",
            code: -7,
            userInfo: [NSLocalizedDescriptionKey: code]
        )
    }

    deinit {
        commandGate.finishRegistration(.failure(sessionError("provider released before platform registration")))
    }

    override func stopTunnel(with reason: NEProviderStopReason, completionHandler: @escaping () -> Void) {
        commandGate.finishRegistration(.failure(sessionError("provider stopped before platform registration")))
        logResources("stop")
        // The app's Stop adopted its attempt before calling the provider; an OS
        // stop keeps the identity of the attempt whose resources are released.
        let operationID = DiagnosticsAttempt.current
        logs.writeLog(log: "[tunnel] stopTunnel teardown=begin operation_id=\(operationID) reason=\(reason)")
        Task {
            await teardownForStop(
                reason: "stopTunnel(\(reason))", operationID: operationID,
                completionHandler: completionHandler
            )
        }
    }

    override func cancelTunnelWithError(_ error: Error?) {
        if let error {
            logs.writeLog(log: "[tunnel:\(tunnelId)] cancelTunnelWithError: \(String(reflecting: error))")
        } else {
            logs.writeLog(log: "[tunnel:\(tunnelId)] cancelTunnelWithError: nil")
        }
        super.cancelTunnelWithError(error)
    }

    override func sleep(completionHandler: @escaping () -> Void) {
        resourceQueue.sync {
            resourceAsleep = true
            updateResourceTimer()
            persistResources()
        }
        logs.writeLog(log: "[tunnel:\(tunnelId)] sleep()")
        completionHandler()
    }

    override func wake() {
        resourceQueue.async { [weak self] in
            guard let self else { return }
            self.resourceAsleep = false
            self.updateResourceTimer()
        }
        logs.writeLog(log: "[tunnel:\(tunnelId)] wake()")
    }

    override func handleAppMessage(_ messageData: Data, completionHandler: ((Data?) -> Void)?) {
        let command = try? IOSProviderCommand.decode(messageData)
        let identity = command?.diagnosticIdentity ?? "request_id=unavailable method=unavailable"
        let trace = commandDiagnosticSampler.shouldTrace(method: command?.method ?? "")
        if trace { logs.writeLog(log: "[tunnel:\(tunnelId)] provider command queued \(identity)") }
        commandGate.submit { [weak self] startupError in
            guard let self else { completionHandler?(nil); return }
            self.commandQueue.async { [weak self] in
                guard let self else { completionHandler?(nil); return }
                if let startupError {
                    do {
                        guard let command else { throw IOSProviderMessageError.malformed }
                        let response = try IOSProviderResponse(
                            requestID: command.requestID, kind: .transport,
                            payload: VpnManagerImpl.transportFailure(
                                "PLATFORM_FAILED", message: diagnosticErrorDescription(startupError)
                            )
                        )
                        completionHandler?(try response.encoded())
                    } catch {
                        completionHandler?(VpnManagerImpl.transportFailure("INTERNAL", message: "provider request failed"))
                    }
                    return
                }
                if trace && command?.method == "Snapshot" { self.logResources("snapshot") }
                completionHandler?(self.dispatchAfterSubscriptionPath(messageData, command: command, trace: trace))
            }
        }
    }

    private func dispatchAfterSubscriptionPath(_ messageData: Data, command: IOSProviderCommand?, trace: Bool) -> Data {
        subscriptionPath.dispatch(command, timeout: Self.subscriptionPathTimeout, send: { revision in
            dispatchProviderCommand(messageData, trace: trace, pathRevision: revision)
        }, pathUnavailable: {
            VpnManagerImpl.transportFailure("PROVIDER_INACTIVE", message: "The VPN service is unavailable. Try again.")
        })
    }

    private func dispatchProviderCommand(_ messageData: Data, trace: Bool, pathRevision: Int64?) -> Data {
        IOSProviderCommandHandler.dispatch(
            messageData, trace: trace, tunnelID: tunnelId,
            adoptAttempt: { DiagnosticsAttempt.adopt($0) },
            recordStage: { phase, result, elapsedMs, attemptID, method in
                self.logs.writeStage(
                    operation: method == "Stop" ? "cancel" : "connect",
                    stage: "command", role: "ios-tunnel", phase: phase,
                    attemptID: attemptID, fields: ["command": method],
                    result: result, elapsedMs: elapsedMs)
            },
            loadMailbox: { self.secrets.data(for: SharedKeychainSecretStore.sessionConfigurationMailboxKey) },
            callGo: { method, operationID, params, configuration in
                GomobileProviderSessionClient.call(method: method, operationID: operationID, params: params,
                                                   rawConfiguration: configuration, pathRevision: pathRevision)
            },
            subscription: IOSSubscriptionConfigureOperations(
                reserve: { DobbyvpnReserveSubscriptionConfigure($0) },
                cancel: { DobbyvpnCancelSubscriptionConfigure($0) },
                configure: { requestID, operationID, params, configuration in
                    guard let pathRevision else {
                        return VpnManagerImpl.transportFailure("CONFLICT", message: "The network changed. Try again.")
                    }
                    return Data(DobbyvpnCallReservedSubscriptionConfigure(requestID, operationID, params,
                                                                          configuration, pathRevision).utf8)
                }
            ),
            failure: { VpnManagerImpl.transportFailure($0, message: $1) },
            log: { level, message in _ = self.logs.writeLog(level: level, log: message) }
        )
    }
}
