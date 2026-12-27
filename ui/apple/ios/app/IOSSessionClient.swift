import Foundation
import IOSIntegration
import DobbyVPNRuntime
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#endif

final class IOSSessionClient: DobbyDisconnectObserving, DobbySavedInventoryProviding,
    DobbyEditedSubscriptionClient, DobbySavedConnectPreparing, DobbySourceConfigureClient, @unchecked Sendable {
    @MainActor private static let savedProfilesUse = DobbySavedProfilesUse()
    @MainActor var sharedSavedProfilesUse: DobbySavedProfilesUse? { Self.savedProfilesUse }

    private let shell = IOSAppCompositionRoot.sessionShell
    private let networkLock = NSLock()
    private var networkHandler: (@Sendable () -> Void)?
    private var networkObserver: NSObjectProtocol?

    init() {
        networkObserver = NotificationCenter.default.addObserver(
            forName: IOSNetworkAvailability.didChange, object: nil, queue: nil
        ) { [weak self] _ in
            guard let self else { return }
            self.networkLock.lock()
            let handler = self.networkHandler
            self.networkLock.unlock()
            handler?()
        }
    }

    deinit {
        if let networkObserver { NotificationCenter.default.removeObserver(networkObserver) }
    }

    var networkAvailable: Bool? { IOSNetworkAvailability.shared.available }

    func setNetworkAvailabilityHandler(_ handler: (@Sendable () -> Void)?) {
        networkLock.lock()
        networkHandler = handler
        networkLock.unlock()
    }

    func readSavedInventory() throws -> DobbySavedInventory? {
        let repository = DobbyConfigsRepositoryImpl.shared
        let record = try repository.loadAcceptedRecord()
        if record.isEmpty {
            let source = repository.getConnectionURL()
            return source.isEmpty ? nil : DobbySavedInventory(
                sourceURL: source, digest: "", profiles: [], acceptedAt: ""
            )
        }
        return try DobbyResponse.result(
            from: DobbyvpnInspectAcceptedConfiguration(record), as: DobbySavedInventory.self
        )
    }

    private let history = IOSAppCompositionRoot.vpnManager.disconnectHistory
    var disconnectFailure: String { history.message }
    func beginSnapshotObservation() -> UInt64 { history.begin("Snapshot") }
    func observedSnapshot(_ snapshot: DobbySessionSnapshot, ticket: UInt64) {
        history.observedSnapshot(ticket, state: snapshot.state, recovering: snapshot.recovering)
        let path = IOSAppCompositionRoot.sharedLogPath("provider-run.json")
        if let previous = (try? IOSProviderRunRecord.load(from: path))?.unexpectedPreviousLaunch {
            history.observedReplacement(of: previous)
        }
    }
    func acknowledgeDisconnect(_ message: String) { history.acknowledge(message) }

    func savedConnectSnapshotRequest() -> DobbySavedConnectSnapshot {
        let revision = shell.savedConnectRevision
        return { [self] isCurrent, hasCommittedNativeLaunch, commitNativeLaunch in
            shell.savedConnectSnapshot(revision: revision, isCurrent: isCurrent,
                                       hasCommittedNativeLaunch: hasCommittedNativeLaunch, commitNativeLaunch: commitNativeLaunch)
        }
    }

    func setUpVPNSnapshot() -> String {
        shell.call(method: "Snapshot", parameters: ["session_id": ""], setUpVPN: true)
    }

    var diagnosticPaths: [URL] { IOSAppCompositionRoot.diagnosticPaths() }
    var uiDiagnosticPath: URL { IOSAppCompositionRoot.goLogFilePath() }
    var version: String {
        Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "Unknown"
    }
    var sourceCommit: String {
        Bundle.main.infoDictionary?["DobbySourceCommit"] as? String ?? "N/A"
    }

    func flushDiagnostics() throws {
        do {
            try DobbyResponse.check(shell.call(method: "FlushDiagnostics", parameters: [:]))
        } catch DobbyClientError.command(code: "PROVIDER_INACTIVE", message: _) {
            // Existing diagnostic files are available without starting the provider.
        }
    }

    func call(_ method: String, parameters: [String: Any]) -> String {
        call(method, parameters: parameters, runningProviderOnly: false)
    }

    func configureSource(_ parameters: [String: Any], admission: any DobbySourceConfigureAdmission) -> String {
        call("Configure", parameters: parameters, runningProviderOnly: false,
             configureAdmission: IOSSessionShell.ConfigureAdmission(
                isCurrent: { admission.isCurrent }, commitNativeLaunch: { admission.commitNativeLaunch() },
                commitConfigure: { admission.commitConfigure() }))
    }

    var subscriptionRefreshProviderReady: Bool {
        IOSAppCompositionRoot.vpnManager.subscriptionRefreshProviderReady
    }

    func callOnRunningProvider(_ method: String, parameters: [String: Any]) -> String {
        call(method, parameters: parameters, runningProviderOnly: true)
    }

    func callForSubscriptionRefresh(_ method: String, parameters: [String: Any]) -> String {
        callOnRunningProvider(method, parameters: parameters)
    }

    func prepareEditedSubscription(cancellation: DobbySubscriptionCancellation) -> DobbyPreparedSubscriptionRefresh {
        var negotiation = IOSSubscriptionConfigureNegotiation()
        let snapshot = shell.call(method: "Snapshot", parameters: ["session_id": ""], runningProviderOnly: true,
                                  subscriptionRequestID: negotiation.requestID, observedResponse: { negotiation.observe($0) })
        let negotiatedID = negotiation.reservedID
        if let negotiatedID {
            let revoke: @Sendable () -> Void = { [self] in
                DispatchQueue.global(qos: .userInitiated).async {
                    _ = self.shell.call(method: IOSProviderCommand.cancelSubscriptionConfigure, parameters: [:],
                                        runningProviderOnly: true, subscriptionRequestID: negotiatedID)
                }
            }
            if !cancellation.installInterrupt(revoke) { revoke() }
        }
        return DobbyPreparedSubscriptionRefresh(snapshot: snapshot) { [self] parameters in
            if cancellation.isCanceled {
                return #"{"ok":false,"error":{"code":"CANCELED","message":"Subscription refresh was superseded."}}"#
            }
            return call("Configure", parameters: parameters, runningProviderOnly: true,
                        subscriptionRequestID: negotiatedID, observedResponse: {
                if $0.kind == .go { cancellation.removeInterrupt() }
            })
        }
    }

    func configureEditedSubscription(parameters: [String: Any], cancellation: DobbySubscriptionCancellation) -> String {
        callForSubscriptionRefresh("Configure", parameters: parameters)
    }

    private func call(_ method: String, parameters: [String: Any], runningProviderOnly: Bool,
                      subscriptionRequestID: String? = nil, observedResponse: ((IOSProviderResponse) -> Void)? = nil,
                      configureAdmission: IOSSessionShell.ConfigureAdmission? = nil) -> String {
        if method == "ParseImportLink" {
            return DobbyvpnParseImportLink(parameters["link"] as? String ?? "")
        }
        let ticket = history.begin(method)
        // Only a user operation is an attempt. A Snapshot poll or a diagnostics
        // flush must neither mint nor record an operation identity, otherwise it
        // would replace the provider's current teardown identity.
        guard IOSProviderCommand.isLifecycleCommand(method) else {
            let response = shell.call(method: method, parameters: parameters, runningProviderOnly: runningProviderOnly)
            return response
        }
        // One user command is one attempt. The same identity crosses the
        // provider boundary, so app and provider stage records of this command
        // join; the reply's generation joins the Go engine records.
        let attempt = DiagnosticsAttempt.reset()
        let operation = method == "Stop" ? "cancel" : "connect"
        let store = DobbyLogStore(path: IOSAppCompositionRoot.goLogFilePath())
        let started = DiagnosticFiles.monotonicNow()
        store.writeStage(operation: operation, stage: "command", role: "ios-app", phase: "begin",
                         attemptID: attempt, fields: ["command": method])
        let response = shell.call(method: method, parameters: parameters, attemptID: attempt,
                                  runningProviderOnly: runningProviderOnly, subscriptionRequestID: subscriptionRequestID,
                                  observedResponse: observedResponse, configureAdmission: configureAdmission)
        if method == "Start", (try? DobbyResponse.check(response)) != nil { history.acceptedStart(ticket) }
        let succeeded = (try? DobbyResponse.check(response)) != nil
        var fields: [String: Any] = ["command": method]
        if let generation = Self.generation(in: response) { fields["generation"] = generation }
        store.writeStage(operation: operation, stage: "command", role: "ios-app", phase: "end",
                         attemptID: attempt, fields: fields,
                         result: succeeded ? "ok" : "failed",
                         elapsedMs: DiagnosticFiles.elapsedMs(since: started))
        return response
    }

    /// The generation a reply reports, when it carries one.
    static func generation(in reply: String) -> Int64? {
        guard let data = reply.data(using: .utf8),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        if let value = object["generation"] as? Int64 { return value }
        if let value = object["generation"] as? Int { return Int64(value) }
        if let result = object["result"] as? [String: Any] {
            if let value = result["generation"] as? Int64 { return value }
            if let value = result["generation"] as? Int { return Int64(value) }
        }
        return nil
    }
}
