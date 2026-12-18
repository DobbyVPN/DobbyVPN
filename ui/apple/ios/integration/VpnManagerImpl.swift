import NetworkExtension
import Foundation

/// Response codes for a containing app whose VPN profile is missing or was refused.
public enum IOSVPNSetupCode {
    /// No DobbyVPN profile exists yet; the window shows its ordinary first screen.
    public static let notSetUp = "VPN_NOT_SET_UP"
    /// The last setup the user started failed (denied, timed out or another
    /// preference error); only the user's next setup action saves again.
    public static let setupFailed = "VPN_SETUP_FAILED"
}

private enum ProviderReadiness {
    case ready(NETunnelProviderManager)
    case passiveStartDenied
    case passiveStartSuppressed
    case sourceConfigureCanceled
    case stopOwnerUnconfirmed(Error)
    case offline
    case notSetUp(String)
    case setupFailed(String)
    case failed(String)
}

/// A NetworkExtension readiness and message-transport shell.
///
/// This class deliberately has no VPN product state, generation, configured
/// flag, or event sequence. Those values belong to the Go session manager in the
/// packet-tunnel process. The only state retained here is the private
/// readiness state needed to deliver a provider message.
public final class VpnManagerImpl: NSObject {
    public static var dobbyBundleIdentifier = "vpn.dobby.app.tunnel"
    public static var dobbyName = "Dobby_VPN_4"
    static let defaultServerAddress = "Dobby VPN"

    let logs: DobbyLogStore
    let native: IOSNativeVPN
    let condition = NSCondition()
    var vpnManager: NETunnelProviderManager?
    var providerStatus: NEVPNStatus = .invalid
    private var preferenceCoordinator: VPNPreferenceCoordinator?
    var preferences: VPNPreferenceCoordinator {
        condition.lock()
        defer { condition.unlock() }
        if let preferenceCoordinator { return preferenceCoordinator }
        let coordinator = VPNPreferenceCoordinator(
            providerIdentifier: Self.dobbyBundleIdentifier, name: Self.dobbyName,
            serverAddress: Self.defaultServerAddress,
            load: native.load, save: native.save, reload: native.reload, status: native.status,
            bind: { [weak self] manager in
                guard let self else { return }
                self.condition.lock()
                self.vpnManager = manager
                self.providerStatus = self.native.status(manager)
                self.condition.broadcast()
                self.condition.unlock()
            },
            log: { [weak self] level, message in self?.logs.writeLog(level: level, log: message) },
            describeError: diagnosticErrorDescription
        )
        preferenceCoordinator = coordinator
        return coordinator
    }
    private let startIntentLock = NSLock()
    private let passiveStarts = DispatchGroup()
    private var startIntentRevision: UInt64 = 0
    private var pendingStopIntents: Set<UInt64> = []
    private var stoppedWithoutNewStart = false
    private var snapshotReadinessFailureCooldown = IOSReadinessFailureCooldown()
    private var setupFailure: String?
    private var reportedNotSetUp = false
    private var cachedFailureReads = 0

    public var vpnSetupFailure: String? {
        condition.lock()
        defer { condition.unlock() }
        return setupFailure
    }

    public let disconnectHistory = IOSDisconnectHistory(
        userDefaults: UserDefaults(suiteName: appGroupIdentifier) ?? UserDefaults.standard
    )
    private let diagnosticSampler = IOSCommandLogSampler()
    private var observer: NSObjectProtocol?
    private var networkObserver: NSObjectProtocol?

    override public convenience init() {
        self.init(native: IOSNativeVPN())
    }

    init(native: IOSNativeVPN, logs: DobbyLogStore = IOSAppCompositionRoot.logsRepository) {
        self.native = native
        self.logs = logs
        super.init()
        observer = NotificationCenter.default.addObserver(
            forName: .NEVPNStatusDidChange,
            object: nil,
            queue: nil
        ) { [weak self] notification in
            guard let self, let connection = notification.object as? NEVPNConnection else { return }
            self.condition.lock()
            guard let own = self.vpnManager?.connection, own === connection else {
                self.condition.unlock()
                return
            }
            self.providerStatus = connection.status
            if connection.status == .connected {
                self.snapshotReadinessFailureCooldown.clear()
            }
            self.condition.broadcast()
            self.condition.unlock()
            self.observeDisconnect(connection, status: connection.status)
            self.logs.writeLog(
                log: "[NEVPNStatusDidChange] provider status=\(self.statusName(connection.status)) " +
                    "raw=\(connection.status.rawValue)"
            )
        }
        networkObserver = NotificationCenter.default.addObserver(
            forName: IOSNetworkAvailability.didChange, object: nil, queue: nil
        ) { [weak self] _ in
            guard let self else { return }
            self.condition.lock()
            if self.native.networkAvailable() == true { self.snapshotReadinessFailureCooldown.clear() }
            self.condition.broadcast()
            self.condition.unlock()
        }
    }

    private func observeDisconnect(_ connection: NEVPNConnection, status: NEVPNStatus) {
        guard status == .disconnected || status == .invalid,
              let ticket = disconnectHistory.disconnected() else { return }
        logs.writeLog(level: "ERROR", log: "[provider] \(disconnectHistory.message)")
        if #available(iOS 16.0, macOS 13.0, *) {
            connection.fetchLastDisconnectError { [weak self] error in
                guard let self, let error else { return }
                let native = error as NSError
                self.disconnectHistory.receivedReason("\(native.localizedDescription) (\(native.domain) \(native.code))", ticket: ticket)
                self.logs.writeLog(level: "ERROR", log: "[provider] last disconnect reason:\n\(diagnosticErrorDescription(error))")
            }
        }
    }

    deinit {
        if let observer { NotificationCenter.default.removeObserver(observer) }
        if let networkObserver { NotificationCenter.default.removeObserver(networkObserver) }
    }

    /// Sends one command to the provider. Stop starts guarded cleanup without
    /// waiting for preferences, then revalidates before disabling and acknowledging.
    /// `setUpVPN` marks a Snapshot the user started (Continue or Allow VPN):
    /// only it may create the VPN profile and show the iOS permission prompt.
    public func sendProviderMessage(_ messageData: Data, setUpVPN: Bool = false,
                                    runningProviderOnly: Bool = false) -> Data {
        sendProviderMessage(messageData, setUpVPN: setUpVPN,
                            runningProviderOnly: runningProviderOnly, savedConnect: nil)
    }

    func sendSourceConfigure(_ data: Data, admission: IOSSessionShell.ConfigureAdmission) -> Data {
        sendProviderMessage(data, setUpVPN: false, runningProviderOnly: false, savedConnect: nil,
                            configureAdmission: admission)
    }

    var savedConnectRevision: UInt64 { startIntentLock.withLock { startIntentRevision } }

    func sendSavedConnectSnapshot(_ messageData: Data, revision: UInt64,
                                  isCurrent: @escaping @Sendable () -> Bool,
                                  hasCommittedNativeLaunch: @escaping @Sendable () -> Bool,
                                  commitNativeLaunch: @escaping @Sendable () -> Bool) -> Data {
        let preparation = SavedConnect(revision: revision, isCurrent: isCurrent,
                                       hasCommittedNativeLaunch: hasCommittedNativeLaunch, commitNativeLaunch: commitNativeLaunch)
        let response = sendProviderMessage(messageData, setUpVPN: false, runningProviderOnly: false,
                                           savedConnect: preparation)
        guard isCurrent(), savedConnectRevision == revision else {
            return staleSavedConnectResponse(for: messageData)
        }
        return response
    }

    private func staleSavedConnectResponse(for messageData: Data) -> Data {
        transportFailureResponse(for: messageData, code: "PLATFORM_FAILED",
                                 message: "Saved Connect preparation is no longer current.")
    }

    private struct SavedConnect {
        let revision: UInt64
        let isCurrent: @Sendable () -> Bool
        let hasCommittedNativeLaunch: @Sendable () -> Bool
        let commitNativeLaunch: @Sendable () -> Bool
    }

    private func sendProviderMessage(_ messageData: Data, setUpVPN: Bool,
                                     runningProviderOnly: Bool, savedConnect: SavedConnect?,
                                     configureAdmission: IOSSessionShell.ConfigureAdmission? = nil) -> Data {
        guard !messageData.isEmpty else {
            logs.writeLog(level: "ERROR", log: "[provider-message] rejected empty command")
            return Self.transportFailure("INTERNAL", message: "provider command is empty")
        }
        let command = try? IOSProviderCommand.decode(messageData)
        let commandMethod = command?.method
        if let configureAdmission, commandMethod != "Configure" || !configureAdmission.isCurrent() {
            return canceledSourceConfigureResponse(for: messageData)
        }
        if commandMethod == "FlushDiagnostics" {
            return sendToRunningProvider(messageData, timeout: min(1, native.messageTimeout),
                                         inactiveMessage: "No running VPN provider to flush.")
        }
        if commandMethod == IOSProviderCommand.cancelSubscriptionConfigure {
            return sendToRunningProvider(messageData, timeout: min(1, native.messageTimeout),
                                         inactiveMessage: "No running VPN provider to cancel the subscription request.")
        }
        if runningProviderOnly {
            return sendToRunningProvider(messageData, timeout: native.messageTimeout,
                                         inactiveMessage: "The VPN service is unavailable. Try again.")
        }
        let userSetup = setUpVPN && commandMethod == "Snapshot"
        let passiveRevision = commandMethod == "Snapshot" && !userSetup
            ? savedConnect?.revision ?? startIntentLock.withLock { startIntentRevision } : nil
        if let savedConnect, commandMethod != "Snapshot" || !savedConnect.isCurrent()
            || savedConnectRevision != savedConnect.revision {
            return staleSavedConnectResponse(for: messageData)
        }
        let identity = command?.diagnosticIdentity ?? "request_id=unavailable method=unavailable"
        let started = monotonicNow()
        let trace = diagnosticSampler.shouldTrace(method: commandMethod ?? "")
        var stage = "begin"
        traceMessage(trace, "[provider-message] begin \(identity)")
        defer { traceMessage(trace, "[provider-message] end \(identity) stage=\(stage) elapsed=\(monotonicNow() - started)") }
        let useSnapshotReadinessCooldown = passiveRevision != nil && savedConnect == nil && !Thread.isMainThread
        if useSnapshotReadinessCooldown, native.networkAvailable() != false,
           let readinessFailure = cachedSnapshotReadinessFailure() {
            return transportFailureResponse(
                for: messageData,
                code: "PLATFORM_FAILED",
                message: readinessFailure
            )
        }
        let deadline = monotonicNow() + native.messageTimeout
        let cleanupCommand = stopCleanupCommand(for: command)
        let stopIntent = recordProviderStartIntent(method: commandMethod,
                                                  isExplicitStop: (try? cleanupCommand.get()) != nil)
        defer { if let stopIntent { finishStopIntent(stopIntent, suppressPassiveStart: true) } }
        let stopRevision = stopPreferenceRevision(for: cleanupCommand)
        var stopPreferencesHandled = false
        defer { if let revision = stopRevision, !stopPreferencesHandled { disableUnconfirmedStop(revision) } }
        if stopIntent != nil && !Thread.isMainThread {
            // New passive starts are already barred. Drain starts admitted before
            // Stop without holding a lock or occupying the preference queue.
            stage = "passive-start-drain"
            let timeout = remaining(until: deadline) ?? 0
            guard passiveStarts.wait(timeout: .now() + timeout) == .success else {
                return transportFailureResponse(
                    for: messageData, code: "PLATFORM_FAILED",
                    message: "Could not confirm Stop cleanup: an earlier VPN start did not finish before the command deadline."
                )
            }
        }
        stage = "readiness"
        traceMessage(trace, "[provider-message] readiness begin \(identity)")
        logCachedReadinessFailures()
        // Readiness never repairs defaults for Stop or passive Snapshot; native restart cleanup is independent.
        let access: VPNPreferenceAccess = userSetup ? .setUp : commandMethod == "Snapshot" || commandMethod == "Stop" ? .loadOnly : passiveAccess()
        let trigger = userSetup ? "user_setup" : commandMethod ?? "unknown"
        let readinessRequest = ReadinessRequest(
            deadline: deadline, identity: identity, command: command, trace: trace,
            trigger: trigger, access: access, passiveRevision: passiveRevision, savedConnect: savedConnect,
            configureAdmission: configureAdmission
        )
        let readiness = ensureProviderReady(readinessRequest, stage: &stage)
        if case .stopOwnerUnconfirmed = readiness {
            stopPreferencesHandled = true
            if let stopIntent { finishStopIntent(stopIntent, suppressPassiveStart: false) }
        }
        if let rejection = providerReadinessRejection(
            readiness, for: messageData, access: access, recordsCooldown: commandMethod != nil && !Thread.isMainThread,
            diagnostic: (identity, stage, started)
        ) {
            return rejection
        }
        guard case let .ready(readyProvider) = readiness else {
            return transportFailureResponse(for: messageData, code: "PLATFORM_FAILED",
                                            message: "VPN provider readiness was not confirmed.")
        }
        traceMessage(trace, "[provider-message] readiness end \(identity) elapsed=\(monotonicNow() - started)")
        guard let timeout = remaining(until: deadline) else {
            logs.writeLog(level: "ERROR", log: "[provider-message] deadline expired \(identity) stage=\(stage) elapsed=\(monotonicNow() - started)")
            return transportFailureResponse(
                for: messageData,
                code: "PLATFORM_FAILED",
                message: "provider message deadline expired"
            )
        }
        do {
            return try performProviderMessage(commandData: messageData, send: {
                stage = "send"
                traceMessage(trace, "[provider-message] send begin \(identity)")
                let response: Data
                let onDemandFailure: String?
                if let cleanup = try cleanupCommand.get(), let stopRevision, let stopIntent {
                    let cleanupData = try cleanup.encoded()
                    stopPreferencesHandled = true
                    (response, onDemandFailure) = try performGuardedStop(
                        cleanup, data: (original: messageData, cleanup: cleanupData), on: readyProvider,
                        until: deadline, intent: (preferences: stopRevision, start: stopIntent)
                    )
                } else if commandMethod == "Stop" {
                    response = try sendStopOnce(messageData, until: deadline, using: readyProvider)
                    onDemandFailure = nil
                } else if commandMethod == "Start" {
                    // Enqueue the advisory restart preference before dispatch.
                    // Go Start never waits for a native preference callback.
                    preferences.changeOnDemand(true) { [weak self] error in
                        if let error {
                            self?.logs.writeLog(level: "ERROR", log: "[provider] Start could not enable On Demand:\n\(diagnosticErrorDescription(error))")
                        }
                    }
                    response = try sendOnce(messageData, timeout: timeout)
                    onDemandFailure = nil
                } else {
                    response = try sendOnce(messageData, timeout: timeout, configureAdmission: configureAdmission)
                    onDemandFailure = nil
                }
                traceMessage(trace, "[provider-message] send end \(identity) elapsed=\(monotonicNow() - started)")
                if let onDemandFailure {
                    return transportFailureResponse(for: messageData, code: "PLATFORM_FAILED", message: onDemandFailure)
                }
                return response
            }, onFailure: { error in
                logs.writeLog(level: "ERROR", log: "[provider] sendProviderMessage failed \(identity) stage=\(stage) elapsed=\(monotonicNow() - started):\n\(diagnosticErrorDescription(error))")
            })
        } catch {
            logs.writeLog(level: "ERROR", log: "[provider] transport failure response encoding failed \(identity) stage=\(stage) elapsed=\(monotonicNow() - started):\n\(diagnosticErrorDescription(error))")
            return Self.transportFailure("INTERNAL", message: "provider request failed")
        }
    }

    public var subscriptionRefreshProviderReady: Bool {
        runningProvider() != nil
    }

    private func runningProvider() -> NETunnelProviderManager? {
        guard let manager = boundManager(), [.connected, .reasserting].contains(native.status(manager)) else { return nil }
        return manager
    }

    private func sendToRunningProvider(_ messageData: Data, timeout: TimeInterval, inactiveMessage: String) -> Data {
        guard let manager = runningProvider() else {
            return transportFailureResponse(for: messageData, code: "PROVIDER_INACTIVE",
                                            message: inactiveMessage)
        }
        do {
            return try sendOnce(messageData, timeout: timeout, using: manager)
        } catch {
            return transportFailureResponse(for: messageData, code: "PLATFORM_FAILED",
                                            message: diagnosticErrorDescription(error))
        }
    }

    public static func transportFailure(_ code: String, message: String) -> Data {
        let value: [String: Any] = [
            "ok": false,
            "error": ["code": code, "message": message],
        ]
        do {
            return try JSONSerialization.data(withJSONObject: value)
        } catch {
            IOSAppCompositionRoot.logsRepository.writeLog(level: "ERROR",
                log: "[provider] transport failure encoding failed:\n\(diagnosticErrorDescription(error))"
            )
            // No valid response can be encoded. Return no decodable bytes so
            // the caller observes a transport failure rather than success.
            return Data()
        }
    }

    private func transportFailureResponse(for messageData: Data, code: String, message: String) -> Data {
        do {
            let command = try IOSProviderCommand.decode(messageData)
            let envelope = try IOSProviderResponse(
                requestID: command.requestID,
                kind: .transport,
                payload: Self.transportFailure(code, message: message)
            )
            return try envelope.encoded()
        } catch {
            logs.writeLog(level: "ERROR", log: "[provider] transport failure response encoding failed:\n\(diagnosticErrorDescription(error))")
            return Self.transportFailure("INTERNAL", message: "provider request failed")
        }
    }

    private func boundManager() -> NETunnelProviderManager? {
        condition.lock()
        defer { condition.unlock() }
        return vpnManager
    }

    private func sendOnce(_ messageData: Data, timeout: TimeInterval, using manager: NETunnelProviderManager? = nil,
                          configureAdmission: IOSSessionShell.ConfigureAdmission? = nil) throws -> Data {
        guard let manager = manager ?? boundManager() else {
            throw NSError(
                domain: "VpnManagerImpl.sessionapi",
                code: -1,
                userInfo: [NSLocalizedDescriptionKey: "provider session is unavailable"]
            )
        }
        let semaphore = DispatchSemaphore(value: 0)
        let responseLock = NSLock()
        var response: Data?
        guard configureAdmission?.commitConfigure() != false else { return canceledSourceConfigureResponse(for: messageData) }
        try native.send(manager, messageData) { value in
            responseLock.lock()
            response = value
            responseLock.unlock()
            semaphore.signal()
        }
        guard semaphore.wait(timeout: .now() + timeout) == .success else {
            throw NSError(
                domain: "VpnManagerImpl.sessionapi",
                code: -2,
                userInfo: [NSLocalizedDescriptionKey: "provider message timed out"]
            )
        }
        responseLock.lock()
        defer { responseLock.unlock() }
        guard let response else {
            throw NSError(
                domain: "VpnManagerImpl.sessionapi",
                code: -3,
                userInfo: [NSLocalizedDescriptionKey: "provider message completed without a response"]
            )
        }
        return response
    }

    private func canceledSourceConfigureResponse(for data: Data) -> Data {
        transportFailureResponse(for: data, code: "CANCELED", message: "Subscription edit was superseded.")
    }

    private func monotonicNow() -> TimeInterval { ProcessInfo.processInfo.systemUptime }

    /// After a failed setup, polls only load: the next save waits for the user's tap.
    private func passiveAccess() -> VPNPreferenceAccess {
        condition.lock()
        defer { condition.unlock() }
        return setupFailure == nil ? .passive : .loadOnly
    }

    private func canSendWithoutStarting(status: NEVPNStatus, passiveSnapshot: Bool, boundStop: Bool = false) -> Bool {
        status == .connected || (status == .reasserting && (passiveSnapshot || boundStop)) ||
            (status == .connecting && passiveSnapshot)
    }

    private func cachedSnapshotReadinessFailure() -> String? {
        condition.lock()
        if let current = vpnManager {
            providerStatus = native.status(current)
        }
        if canSendWithoutStarting(status: providerStatus, passiveSnapshot: true) {
            snapshotReadinessFailureCooldown.clear()
            condition.unlock()
            return nil
        }
        let failure = snapshotReadinessFailureCooldown.cachedFailure(at: monotonicNow())
        if failure != nil { cachedFailureReads += 1 }
        condition.unlock()
        return failure
    }

    private func logReadiness(_ event: String, status: NEVPNStatus, identity: String, started: TimeInterval) {
        logs.writeLog(log: "[provider-readiness] \(event) \(identity) status=\(statusName(status)) " +
                      "raw=\(status.rawValue) path=\(native.networkAvailable().map(String.init) ?? "unknown") " +
                      "elapsed=\(monotonicNow() - started)")
    }
}

extension VpnManagerImpl {
    private struct ReadinessRequest {
        let deadline: TimeInterval
        let identity: String
        let command: IOSProviderCommand?
        let trace: Bool
        let trigger: String
        let access: VPNPreferenceAccess
        let passiveRevision: UInt64?
        let savedConnect: SavedConnect?
        let configureAdmission: IOSSessionShell.ConfigureAdmission?

        var commandMethod: String? { command?.method }
    }

    private func ensureProviderReady(_ request: ReadinessRequest, stage: inout String) -> ProviderReadiness {
        if Thread.isMainThread {
            // Provider readiness waits must never freeze the UI thread. Refuse
            // a main-thread call if a caller violates that boundary.
            logs.writeLog(level: "ERROR", log: "[provider] readiness check rejected on the main thread")
            return .failed("readiness check rejected on the main thread")
        }
        let readinessStarted = monotonicNow()
        let passiveSnapshot = request.passiveRevision != nil
        if request.trace {
            logReadiness("begin", status: boundManager().map { native.status($0) } ?? .invalid,
                         identity: request.identity, started: readinessStarted)
        }
        // An existing provider can report its authoritative Snapshot during
        // connection/reassertion too. Reuse its exact bound object rather than
        // re-reading preferences or starting another control-only provider.
        condition.lock()
        let boundStopProvider = request.commandMethod == "Stop" ? vpnManager : nil
        if let current = vpnManager {
            providerStatus = native.status(current)
            if canSendWithoutStarting(status: providerStatus, passiveSnapshot: passiveSnapshot,
                                      boundStop: boundStopProvider === current) {
                snapshotReadinessFailureCooldown.clear()
                condition.unlock()
                return .ready(current)
            }
        }
        condition.unlock()
        stage = "preferences"
        let loaded = DispatchSemaphore(value: 0)
        let resultLock = NSLock()
        var loadedManager: VPNPreparedManager?
        var loadError: Error?
        if request.trace { logs.writeLog(log: "[provider-message] preferences begin \(request.identity)") }
        let preferencesStarted = monotonicNow()
        preferences.prepareManager(
            access: request.access == .passive && request.commandMethod != "Snapshot" && request.commandMethod != "Stop"
                ? self.passiveAccess() : request.access,
            trigger: request.trigger) { value, error in
            if let setup = error as? VPNSetupFailure {
                // Record it before the next queued operation reads the access kind.
                self.condition.lock()
                self.setupFailure = setup.localizedDescription
                self.condition.unlock()
            }
            resultLock.lock()
            loadedManager = value
            loadError = error
            resultLock.unlock()
            loaded.signal()
        }
        guard let loadRemaining = remaining(until: request.deadline),
              loaded.wait(timeout: .now() + loadRemaining) == .success else {
            let elapsed = monotonicNow() - preferencesStarted
            switch request.access == .setUp ? .setUp : passiveAccess() {
            case .setUp:
                // Usually the iOS permission prompt is still open. This is the same
                // setup failure as a refusal: the user can tap Allow VPN again.
                logs.writeLog(level: "ERROR",
                              log: "[provider] VPN setup trigger=\(request.trigger) operation=save timed_out=true elapsed=\(elapsed)")
                return .setupFailed("Timed out after \(Int(elapsed.rounded())) s waiting for the VPN configuration to be saved.")
            case .loadOnly:
                // An earlier setup save still holds the preference queue.
                return .notSetUp("preferences busy after a failed setup, elapsed=\(elapsed)")
            case .passive:
                logs.writeLog(level: "ERROR", log: "[provider] timed out loading NetworkExtension preferences")
                return .failed("timed out loading NetworkExtension preferences")
            }
        }
        resultLock.lock()
        let prepared = loadedManager
        let error = loadError
        resultLock.unlock()
        if request.trace && error == nil { logs.writeLog(log: "[provider-message] preferences end \(request.identity)") }
        if let notSetUp = error as? VPNNotSetUp {
            condition.lock()
            // The profile may have been removed in Settings; never keep using it.
            vpnManager = nil
            providerStatus = .invalid
            condition.unlock()
            return .notSetUp(notSetUp.reason)
        }
        if let setup = error as? VPNSetupFailure {
            // The preference operation logged its precise phase and original OS error.
            return .setupFailed(setup.localizedDescription)
        }
        if let error { return .failed(String(reflecting: error)) }
        guard let prepared else {
            logs.writeLog(level: "ERROR", log: "[provider] NetworkExtension manager is unavailable without an error")
            return .failed("NetworkExtension manager is unavailable without an error")
        }
        let current = prepared.manager
        condition.lock()
        // Bind the loaded (or saved and reloaded) object. Never prefer an
        // older in-memory manager after a provider-process restart.
        vpnManager = current
        providerStatus = native.status(current)
        let boundStop = boundStopProvider === current
        if canSendWithoutStarting(status: providerStatus, passiveSnapshot: passiveSnapshot, boundStop: boundStop) {
            snapshotReadinessFailureCooldown.clear()
        }
        let observedStatus = providerStatus
        condition.unlock()
        return waitForProvider(prepared, observed: (status: observedStatus, boundStop: boundStop),
                               request: request, started: readinessStarted, stage: &stage)
    }

    private func waitForProvider(
        _ prepared: VPNPreparedManager, observed: (status: NEVPNStatus, boundStop: Bool),
        request: ReadinessRequest, started readinessStarted: TimeInterval, stage: inout String
    ) -> ProviderReadiness {
        let current = prepared.manager
        let deadline = request.deadline
        let passiveRevision = request.passiveRevision
        let savedConnect = request.savedConnect
        let passiveSnapshot = passiveRevision != nil
        var observedStatus = observed.status
        observeDisconnect(current.connection, status: observedStatus)
        var previousStatus: NEVPNStatus?
        var previousPath: Bool?
        var savedConnectStartAttempted = savedConnect?.hasCommittedNativeLaunch() == true
        while remaining(until: deadline) != nil {
            if request.configureAdmission?.isCurrent() == false { return .sourceConfigureCanceled }
            if let savedConnect, !savedConnect.isCurrent() || savedConnectRevision != savedConnect.revision {
                return .passiveStartDenied
            }
            let path = native.networkAvailable()
            if previousStatus != observedStatus || previousPath != path {
                logReadiness("status", status: observedStatus, identity: request.identity, started: readinessStarted)
                previousStatus = observedStatus
                previousPath = path
            }
            if canSendWithoutStarting(status: observedStatus, passiveSnapshot: passiveSnapshot, boundStop: observed.boundStop) {
                condition.lock()
                snapshotReadinessFailureCooldown.clear()
                condition.unlock()
                return .ready(current)
            }
            if let command = request.command, command.method == "Stop", observedStatus == .reasserting {
                // A reloaded object is only a candidate, even after it was bound.
                do {
                    try confirmStopOwner(command, until: deadline, using: current)
                    return .ready(current)
                } catch {
                    return .stopOwnerUnconfirmed(error)
                }
            }
            if passiveSnapshot && path == false { return .offline }
            switch observedStatus {
            case .disconnecting:
                stage = "disconnect-wait"
            case .connecting, .reasserting:
                stage = "provider-ready-wait"
            default:
                guard prepared.canStart else { return .notSetUp("existing provider stopped before becoming ready") }
                if request.commandMethod == "Stop" {
                    return .failed("Could not confirm Stop cleanup: the VPN provider is not running.")
                }
                if savedConnect != nil && savedConnectStartAttempted {
                    stage = "provider-ready-wait"
                } else {
                    do {
                        stage = "provider-start"
                        observeDisconnect(current.connection, status: observedStatus)
                        if let denial = try startProvider(current, request: request) {
                            return denial
                        }
                        savedConnectStartAttempted = true
                    } catch {
                        logs.writeLog(level: "ERROR", log: "[provider] control-mode start failed:\n\(diagnosticErrorDescription(error))")
                        return .failed(String(reflecting: error))
                    }
                }
            }
            condition.lock()
            providerStatus = native.status(current)
            if !canSendWithoutStarting(status: providerStatus, passiveSnapshot: passiveSnapshot, boundStop: observed.boundStop) {
                condition.wait(until: Date().addingTimeInterval(min(0.1, remaining(until: deadline) ?? 0)))
                providerStatus = native.status(current)
            }
            observedStatus = providerStatus
            condition.unlock()
        }
        logReadiness("deadline", status: observedStatus, identity: request.identity, started: readinessStarted)
        if observedStatus == .disconnecting {
            logs.writeLog(level: "ERROR", log: "[provider] disconnect did not settle before the readiness deadline")
            return .failed("disconnect did not settle before the readiness deadline")
        }
        logs.writeLog(level: "ERROR", log: "[provider] control-mode provider did not reach connected state")
        return .failed("control-mode provider did not reach connected state before the readiness deadline")
    }

    private func remaining(until deadline: TimeInterval) -> TimeInterval? {
        let value = deadline - monotonicNow()
        return value > 0 ? value : nil
    }
}

private extension VpnManagerImpl {
    func recordProviderStartIntent(method: String?, isExplicitStop: Bool) -> UInt64? {
        guard method == "Start" || isExplicitStop else { return nil }
        return startIntentLock.withLock {
            startIntentRevision &+= 1
            if isExplicitStop {
                pendingStopIntents.insert(startIntentRevision)
                return startIntentRevision
            }
            pendingStopIntents.removeAll()
            stoppedWithoutNewStart = false
            return nil
        }
    }

    func finishStopIntent(_ intent: UInt64, suppressPassiveStart: Bool) {
        startIntentLock.withLock {
            // A newer Start owns admission. Its removal of older pending
            // intents prevents a late Stop callback from closing it again.
            if pendingStopIntents.remove(intent) != nil && suppressPassiveStart {
                stoppedWithoutNewStart = true
            }
        }
    }

    private func startProvider(_ provider: NETunnelProviderManager, request: ReadinessRequest) throws -> ProviderReadiness? {
        let savedConnect = request.savedConnect
        let configureAdmission = request.configureAdmission
        if let passiveRevision = request.passiveRevision {
            let denial = startIntentLock.withLock { () -> ProviderReadiness? in
                // Capture before readiness: an old poll cannot reuse a newer Connect's admission.
                guard passiveRevision == startIntentRevision, pendingStopIntents.isEmpty else { return .passiveStartDenied }
                if let savedConnect {
                    guard savedConnect.isCurrent() else { return .passiveStartDenied }
                } else if stoppedWithoutNewStart {
                    return .passiveStartSuppressed
                }
                passiveStarts.enter()
                return nil
            }
            if let denial { return denial }
        } else if configureAdmission != nil {
            passiveStarts.enter()
        }
        // Stop drains starts already handed off. Cancel competes with the handoff under the edit's lock.
        defer { if request.passiveRevision != nil || configureAdmission != nil { passiveStarts.leave() } }
        let options = ["dobby_control_only": NSNumber(value: true)]
        // After the token commits, the native call owns launch. A later Cancel still discards its reply.
        if let savedConnect, !savedConnect.commitNativeLaunch() { return .passiveStartDenied }
        if configureAdmission?.commitNativeLaunch() == false { return .sourceConfigureCanceled }
        try native.start(provider, options)
        return nil
    }

    func stopCleanupCommand(for command: IOSProviderCommand?) -> Result<IOSProviderCommand?, Error> {
        Result {
            guard let command, command.method == "Stop" else { return nil }
            return try command.guardedStopCleanup()
        }
    }

    func stopPreferenceRevision(for cleanup: Result<IOSProviderCommand?, Error>) -> UInt64? {
        guard case let .success(command) = cleanup, command != nil else { return nil }
        return preferences.stopPreferenceRevision()
    }

    func disableUnconfirmedStop(_ revision: UInt64) {
        preferences.disableOnDemand(forStopRevision: revision) { [weak self] error in
            if let error {
                self?.logs.writeLog(level: "ERROR", log: "[provider] Undelivered Stop could not disable On Demand:\n\(diagnosticErrorDescription(error))")
            }
        }
    }

    struct StopOwnerMismatch: Error {}
    struct StopBindingChanged: Error {}

    struct StopOwner: Decodable {
        let sessionID: String
        let generation: UInt64
        let activationID: UInt64

        private enum CodingKeys: String, CodingKey {
            case sessionID = "session_id"
            case generation
            case activationID = "activation_id"
        }

        init(from decoder: Decoder) throws {
            let values = try decoder.container(keyedBy: CodingKeys.self)
            sessionID = try values.decode(String.self, forKey: .sessionID)
            generation = try values.decode(UInt64.self, forKey: .generation)
            if let text = try? values.decode(String.self, forKey: .activationID), let value = UInt64(text) {
                activationID = value
            } else {
                activationID = try values.decodeIfPresent(UInt64.self, forKey: .activationID) ?? 0
            }
        }

        func matches(_ live: Self) -> Bool {
            guard !sessionID.isEmpty, sessionID == live.sessionID, activationID == live.activationID else { return false }
            return activationID != 0 || (generation != 0 && generation == live.generation)
        }
    }

    struct StopOwnerSnapshot: Decodable {
        struct Failure: Decodable {
            let code: String
            let message: String?
        }
        let ok: Bool
        let result: StopOwner?
        let error: Failure?
    }

    func confirmStopOwner(_ command: IOSProviderCommand, until deadline: TimeInterval,
                          using provider: NETunnelProviderManager) throws {
        let owner = try JSONDecoder().decode(StopOwner.self, from: command.params)
        let probeID = "ios-Snapshot-\(UUID().uuidString)"
        let probe = try IOSProviderCommand(method: "Snapshot", requestID: probeID,
                                           params: JSONSerialization.data(withJSONObject: ["session_id": owner.sessionID]))
        // Use the running candidate directly. Readiness must not launch a provider for this probe.
        let response = try sendStopOnce(probe.encoded(), until: deadline, using: provider)
        guard boundManager() === provider else { throw StopBindingChanged() }
        let envelope = try IOSProviderResponse.decode(response, expectedRequestID: probeID)
        let snapshot = try JSONDecoder().decode(StopOwnerSnapshot.self, from: envelope.payload)
        if envelope.kind == .go, !snapshot.ok, snapshot.error?.code == "NOT_FOUND" { throw StopOwnerMismatch() }
        guard envelope.kind == .go, snapshot.ok, let live = snapshot.result else {
            throw NSError(domain: "DobbyVPN.Stop", code: 1, userInfo: [
                NSLocalizedDescriptionKey: snapshot.error?.message ?? "The provider did not confirm the Stop owner."
            ])
        }
        guard owner.matches(live) else { throw StopOwnerMismatch() }
    }

    func stopOwnerFailure(_ error: Error, for data: Data) -> Data {
        let detail: String
        let code: String
        switch error {
        case is StopOwnerMismatch:
            detail = "the VPN owner changed."
            code = "CONFLICT"
        case is StopBindingChanged:
            detail = "the VPN provider binding changed."
            code = "CONFLICT"
        default:
            detail = error.localizedDescription
            code = "PLATFORM_FAILED"
        }
        return transportFailureResponse(for: data, code: code, message: "Could not confirm Stop cleanup: \(detail)")
    }

    func performGuardedStop(_ cleanup: IOSProviderCommand, data: (original: Data, cleanup: Data),
                            on readyProvider: NETunnelProviderManager, until deadline: TimeInterval,
                            intent: (preferences: UInt64, start: UInt64)) throws -> (Data, String?) {
        var validatedProvider: NETunnelProviderManager?
        return try preferences.performStop(until: deadline, preferenceRevision: intent.preferences, authorizeStop: {
            let provider: NETunnelProviderManager
            do {
                provider = try self.revalidatedStopProvider(validatedProvider, fallback: readyProvider,
                                                            command: cleanup, until: deadline)
            } catch {
                self.finishStopIntent(intent.start, suppressPassiveStart: false)
                return (self.stopOwnerFailure(error, for: data.original), false)
            }
            do {
                let result = try self.authorizeCleanupStop(data.cleanup, requestID: cleanup.requestID,
                                                           until: deadline, using: provider)
                if result.1 {
                    validatedProvider = provider
                } else {
                    self.finishStopIntent(intent.start, suppressPassiveStart: false)
                }
                return result
            } catch let error as StopBindingChanged {
                self.finishStopIntent(intent.start, suppressPassiveStart: false)
                return (self.stopOwnerFailure(error, for: data.original), false)
            }
        }, acknowledgeStop: {
            let provider: NETunnelProviderManager
            do {
                provider = try self.revalidatedStopProvider(validatedProvider, fallback: readyProvider,
                                                            command: cleanup, until: deadline)
            } catch {
                self.finishStopIntent(intent.start, suppressPassiveStart: false)
                return self.stopOwnerFailure(error, for: data.original)
            }
            do {
                return try self.sendStopOnce(data.original, until: deadline, using: provider)
            } catch let error as StopBindingChanged {
                self.finishStopIntent(intent.start, suppressPassiveStart: false)
                return self.stopOwnerFailure(error, for: data.original)
            }
        })
    }

    func revalidatedStopProvider(_ previous: NETunnelProviderManager?, fallback: NETunnelProviderManager,
                                command: IOSProviderCommand, until deadline: TimeInterval) throws -> NETunnelProviderManager {
        // The first delivery remains fenced to the original ready provider.
        guard let previous else { return fallback }
        let current = boundManager() ?? previous
        if current !== previous { try confirmStopOwner(command, until: deadline, using: current) }
        return current
    }

    func sendStopOnce(_ data: Data, until deadline: TimeInterval, using provider: NETunnelProviderManager) throws -> Data {
        let status = native.status(provider)
        guard boundManager() === provider else { throw StopBindingChanged() }
        guard [.connected, .reasserting].contains(status) else {
            throw NSError(domain: "DobbyVPN.Stop", code: 2, userInfo: [
                NSLocalizedDescriptionKey: "Could not confirm Stop cleanup: the VPN provider changed or is not running."
            ])
        }
        guard let timeout = remaining(until: deadline) else {
            throw NSError(domain: "DobbyVPN.Stop", code: 3,
                          userInfo: [NSLocalizedDescriptionKey: "Could not confirm Stop cleanup before the command deadline."])
        }
        return try sendOnce(data, timeout: timeout, using: provider)
    }

    func authorizeCleanupStop(_ data: Data, requestID: String, until deadline: TimeInterval,
                              using provider: NETunnelProviderManager) throws -> (Data, Bool) {
        let response = try sendStopOnce(data, until: deadline, using: provider)
        let envelope = try IOSProviderResponse.decode(response, expectedRequestID: requestID)
        let payload = try JSONSerialization.jsonObject(with: envelope.payload) as? [String: Any]
        guard envelope.kind == .go, let accepted = payload?["ok"] as? Bool else {
            let detail = (payload?["error"] as? [String: Any])?["message"] as? String ?? "Provider did not confirm Stop"
            throw NSError(domain: "DobbyVPN.Stop", code: 1, userInfo: [NSLocalizedDescriptionKey: detail])
        }
        if accepted && !(payload?["result"] is [String: Any]) { throw IOSProviderMessageError.malformed }
        return (response, accepted)
    }

    func logCachedReadinessFailures() {
        condition.lock()
        let repeats = cachedFailureReads
        cachedFailureReads = 0
        condition.unlock()
        if repeats > 0 {
            logs.writeLog(log: "[provider-message] cached readiness failure repeats=\(repeats)")
        }
    }
}

private extension VpnManagerImpl {
    func traceMessage(_ enabled: Bool, _ message: @autoclosure () -> String) {
        if enabled { logs.writeLog(log: message()) }
    }

    func providerReadinessRejection(
        _ readiness: ProviderReadiness, for messageData: Data, access: VPNPreferenceAccess, recordsCooldown: Bool,
        diagnostic: (identity: String, stage: String, started: TimeInterval)
    ) -> Data? {
        switch readiness {
        case .ready:
            condition.lock()
            setupFailure = nil
            reportedNotSetUp = false
            condition.unlock()
            return nil
        case .passiveStartDenied:
            // This result belongs to one intent; it must not put a newer
            // explicit Connect or its following polls into failure cooldown.
            return transportFailureResponse(for: messageData, code: "PLATFORM_FAILED",
                                            message: "Passive Snapshot could not start the VPN provider.")
        case .sourceConfigureCanceled:
            return canceledSourceConfigureResponse(for: messageData)
        case .passiveStartSuppressed:
            return transportFailureResponse(for: messageData, code: "PASSIVE_START_SUPPRESSED",
                                            message: "Passive Snapshot deferred while the VPN provider is stopped.")
        case let .stopOwnerUnconfirmed(error):
            return stopOwnerFailure(error, for: messageData)
        case .offline:
            return transportFailureResponse(for: messageData, code: "NO_NETWORK",
                                            message: "No network — showing saved profiles")
        case let .notSetUp(reason):
            condition.lock()
            let failure = setupFailure
            let firstReport = !reportedNotSetUp
            reportedNotSetUp = true
            condition.unlock()
            if firstReport {
                logs.writeLog(log: "[provider-message] VPN not set up \(diagnostic.identity) access=\(access) " +
                              "reason=\(reason) setup_failure_pending=\(failure != nil)")
            }
            if let failure {
                return transportFailureResponse(for: messageData, code: IOSVPNSetupCode.setupFailed, message: failure)
            }
            return transportFailureResponse(for: messageData, code: IOSVPNSetupCode.notSetUp,
                                            message: "DobbyVPN is not set up on this device yet.")
        case let .setupFailed(detail):
            condition.lock()
            setupFailure = detail
            condition.unlock()
            return transportFailureResponse(for: messageData, code: IOSVPNSetupCode.setupFailed, message: detail)
        case let .failed(message):
            guard !message.isEmpty else { return nil }
            logs.writeLog(level: "ERROR", log: "[provider-message] readiness failed \(diagnostic.identity) " +
                          "stage=\(diagnostic.stage) elapsed=\(monotonicNow() - diagnostic.started): \(message)")
            if recordsCooldown {
                condition.lock()
                snapshotReadinessFailureCooldown.recordFailure(message, at: monotonicNow())
                condition.unlock()
            }
            return transportFailureResponse(for: messageData, code: "PLATFORM_FAILED", message: message)
        }
    }
}
