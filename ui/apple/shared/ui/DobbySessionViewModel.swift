import Combine
import Foundation
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#else
import IOSIntegration
#endif

enum SubscriptionSourcePresentation {
    static func masked(_ source: String) -> String {
        guard !source.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return "" }
        guard source.rangeOfCharacter(from: .controlCharacters) == nil,
              source.rangeOfCharacter(from: .whitespacesAndNewlines) == nil,
              let components = URLComponents(string: source),
              components.scheme?.lowercased() == "https",
              let host = components.host, !host.isEmpty,
              host.rangeOfCharacter(from: .whitespacesAndNewlines) == nil,
              !host.contains("\\"),
              components.url != nil else { return "…" }
        if let port = components.port, !(0...65535).contains(port) { return "…" }
        let authority = host.contains(":") && !host.hasPrefix("[") ? "[\(host)]" : host
        let port = components.port.flatMap { $0 == 443 ? nil : ":\($0)" } ?? ""
        return "\(authority)\(port)/…"
    }
}

enum DobbySessionErrorOrigin: Equatable {
    case sourceSnapshot
    case pasteValidation
    case other
}

private struct DobbySourceErrorIdentity: Equatable {
    let sessionID: String
    let message: String
}

struct DobbySourceReceipt {
    let revision: Int
    let sessionID: String
    let source: String
    let sequence: Int64
    let typed: Bool
}

struct DobbySourceLoadFailure: Sendable {
    let revision: Int
    let sessionID: String
    let sequence: Int64
    let configured: Bool
    let sourceURL: String
    let digest: String

    init(revision: Int, snapshot: DobbySessionSnapshot) {
        self.revision = revision
        sessionID = snapshot.sessionID
        sequence = snapshot.sequence
        configured = snapshot.configured
        sourceURL = snapshot.sourceURL
        digest = snapshot.digest
    }
}

public enum DobbyProfileStatus: String {
    case connecting, connected, reconnecting, stopping, failed
}

@MainActor
public final class DobbySessionViewModel: ObservableObject {
    @Published public internal(set) var snapshot = DobbySessionSnapshot.empty {
        didSet {
            reconnect.observe(snapshot, busy: busy)
            if let switchConflict, !switchConflict.belongs(to: snapshot) { self.switchConflict = nil }
            observeAutoFailure()
            reconcileSavedProfilesUse()
        }
    }
    @Published var autoFailureNotice = DobbyAutoFailureNotice()
    @Published private(set) var switchConflict: DobbySwitchConflict?
    @Published public internal(set) var savedInventory: DobbySavedInventory?
    private var savedProfilesUseObservation: AnyCancellable?
    var savedProfilesUse: DobbySavedProfilesUse?
    @Published public internal(set) var networkAvailable: Bool?
    @Published var savedInventoryLoading = false
    @Published var savedInventoryError = ""
    var savedInventoryRead = false
    var hasLiveSnapshot = false
    var providerOffline = false
    var onlinePathRevision: UInt64 = 0
    var snapshotRefreshPending = false
    var inventoryLogIdentity = ""

    @Published var pendingSavedSelection: PendingSavedSelection?
    var selectionRevision: UInt64 = 0
    var reconnect = ReconnectStatus() // read by reconnectText(now:) in DobbySessionClient.swift
    @Published public private(set) var busy = false
    @Published public private(set) var error = ""
    @Published public internal(set) var importError = ""
    /// An import link waits here until the user confirms that it may replace the saved subscription.
    @Published public private(set) var pendingImport: String?
    @Published var logEntries: [DobbyLogEntry] = []
    var lastLoggedLogSizeBuckets: String?
    @Published var clearRevision = 0
    @Published public private(set) var logsError = ""
    @Published private var logsShareFeedback: DobbyLogsShareFeedback?
    @Published public private(set) var exportingLogs = false
    /// While true the Upload button reads "Uploading…" and is disabled.
    @Published private(set) var uploading = false
    @Published var autoUploadOutcome: DobbyAutoUploadFeedback?
    @Published var logEventQueue: DobbyLogEventQueue?
    var logEvents: [DobbyLogEvent] { logEventQueue?.events ?? [] }
    @Published var uploadError = "" {
        didSet { logEventQueue?.showFailure(uploadError) }
    }
    @Published var uploadResult: DobbyUploadReference? {
        didSet { logEventQueue?.showSuccess(uploadResult?.reference) }
    }
    private let removeUploadDirectory: (DobbyUploadDirectory) throws -> Void
    var announcedSubscriptionID: UUID?
    let noticeScheduler: any DobbySessionDebounceScheduling
    var subscriptionExpiry: (any DobbySessionScheduledWork)?
    var subscriptionPreflightNoticeSnapshot: DobbySessionSnapshot?
    var announcedUploadReference = ""
    private var activeLogUpload: DobbyLogUploadOperation?
    private static var cleanedUploadDirectories = false

    @Published public var sourceText = "" {
        didSet {
            sourceIsDirty = sourceText != acceptedSource
            reconcileSavedProfilesUse()
        }
    }

    @Published var refreshingSubscription = false
    @Published public internal(set) var loading = false
    @Published public internal(set) var loadError = ""
    @Published var loadErrorInline = false
    @Published private var dismissedFailures = Set<String>()
    let loadWorker = DispatchQueue(label: "com.dobbyvpn.native-ui.configuration")
    var loadInFlight = false
    var loadRevision = 0
    var sourceLoadPreparation: SourceLoadPreparation?
    var passiveSnapshotSuppressed = false
    var manualSubscriptionEditorRevision: Int?
    var pendingLoad: (source: String, automaticOwner: String?, typed: Bool)?
    let debounceScheduler: any DobbySessionDebounceScheduling
    var debounce: (any DobbySessionScheduledWork)?
    var restoredLoad = ""
    var feedbackRecovery: (any DobbySessionScheduledWork)?
    var acceptedSequence: Int64 = 0
    var pendingSourceReceipt: DobbySourceReceipt?
    var sourceLoadFailure: DobbySourceLoadFailure?
    var lastInventoryReadinessObservation: DobbyInventoryReadinessObservation?

    public let client: DobbySessionClient
    let worker = DispatchQueue(label: "com.dobbyvpn.native-ui.session")
    private var timer: Timer?
    var snapshotInFlight = false
    var refreshCommitRevision = 0
    var refreshPresentationRevision = 0
    var editedSubscriptionCancellations: [DobbySubscriptionCancellation] = []
    var pendingSubscriptionConfirmation: PendingSubscriptionConfirmation?
    var liveSubscriptionInventory: DobbySessionSnapshot?
    var pendingSubscriptionAttempt: PendingSubscriptionAttempt?
    var sourceIsDirty = false
    var acceptedSource = ""
    var logsVisible = false
    private var logsInFlight = false
    private var logsRefreshPending = false
    private var logsClearInFlight = false
    private var logsRevision = 0
    private let logViewCache = LogViewCache()
    @Published var disconnectFailure = ""
    var lastFailure = ""
    private var errorOrigin: DobbySessionErrorOrigin?
    private var lastSourceErrorIdentity: DobbySourceErrorIdentity?
    var sourceRejection: (revision: Int, sessionID: String, inventoryDigest: String)?
    var snapshotFailureMessage: String?
    @Published var vpnSetup = DobbyVPNSetupFlow()
    private var diagnosticWriteError = ""
    private enum DiagnosticStorageWarningState { case unreported, pending, dismissed }
    @Published private var diagnosticStorageWarningState = DiagnosticStorageWarningState.unreported
    let logWorker = DispatchQueue(label: "com.dobbyvpn.native-ui.diagnostics")

    public convenience init(client: DobbySessionClient) {
        self.init(client: client, debounceScheduler: SystemSessionDebounceScheduler(), automaticallyPoll: true)
    }

    convenience init(client: DobbySessionClient, automaticallyPoll: Bool) {
        self.init(client: client, debounceScheduler: SystemSessionDebounceScheduler(), automaticallyPoll: automaticallyPoll)
    }

    init(
        client: DobbySessionClient,
        debounceScheduler: any DobbySessionDebounceScheduling,
        automaticallyPoll: Bool = true,
        logEventQueue: DobbyLogEventQueue? = .platformDefault,
        noticeScheduler: (any DobbySessionDebounceScheduling)? = nil,
        savedProfilesUse: DobbySavedProfilesUse? = nil,
        removeUploadDirectory: @escaping (DobbyUploadDirectory) throws -> Void = { try $0.remove() }
    ) {
        self.client = client
        self.debounceScheduler = debounceScheduler
        self.noticeScheduler = noticeScheduler ?? SystemSessionDebounceScheduler()
        self.logEventQueue = logEventQueue
        self.removeUploadDirectory = removeUploadDirectory
        if !Self.cleanedUploadDirectories {
            Self.cleanedUploadDirectories = true
            do { try DobbyUploadDirectory.removeAbandoned() }
            catch { uploadError = "Could not clean abandoned uploads: \(String(reflecting: error))" }
        }
        recordAppStarted()
        recordLogViewSize(logEntries)
        if !uploadError.isEmpty { recordError(uploadError) }
        if let saved = client as? DobbySavedInventoryProviding {
            let use = savedProfilesUse ?? saved.sharedSavedProfilesUse ?? DobbySavedProfilesUse()
            self.savedProfilesUse = use
            savedProfilesUseObservation = use.objectWillChange.sink { [weak self] in self?.objectWillChange.send() }
            bootstrapSavedInventory(saved)
        } else {
            savedInventoryRead = true
            refreshSnapshot()
        }
        if automaticallyPoll {
            timer = Timer.scheduledTimer(withTimeInterval: 0.75, repeats: true) { [weak self] _ in
                Task { @MainActor in self?.refreshForTimerTick() }
            }
        }
    }

    private func reconcileSavedProfilesUse() {
        guard let use = savedProfilesUse else { return }
        let current = displayedInventory.flatMap { inventory -> DobbySavedInventory? in
            guard !inventory.profiles.isEmpty,
                  !snapshot.configured || !inventory.acceptedAt.isEmpty,
                  sourceText.trimmingCharacters(in: .whitespacesAndNewlines) == inventory.sourceURL else { return nil }
            return inventory
        }
        use.observe(current, visibleInSnapshot: current != nil && snapshot.savedProfilesVisible)
    }

    @MainActor
    func refreshForTimerTick() {
        refreshSnapshot()
        if logsVisible { refreshLogs() }
    }

    deinit {
        timer?.invalidate()
        (client as? DobbySavedInventoryProviding)?.setNetworkAvailabilityHandler(nil)
    }

    public var status: String {
        if !error.isEmpty { return "Error" }
        if snapshot.state == "FAILED" { return "Failed" }
        if snapshot.recovering { return "Reconnecting" }
        switch snapshot.state {
        case "CONNECTED": return "Connected"
        case "PROBING", "PREPARING": return "Connecting"
        case "STOPPING": return "Stopping"
        default: return "Disconnected"
        }
    }

    public func dismissError() {
        if importError.isEmpty {
            error = ""
            return
        }
        if error == importError { error = "" }
        importError = ""
    }

    public func paste(_ value: String) {
        resetClosedFailures()
        let source = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard validSubscription(source) else {
            let message = "Paste an HTTPS subscription URL with a host"
            // Closing the popup keeps the error, so a repeated rejection is logged here.
            if error == message { recordError(message) }
            setError(message, origin: .pasteValidation)
            return
        }
        clearError(from: .pasteValidation)
        if source == sourceText && (loading || snapshot.configured && !sourceIsDirty) { return }
        sourceChanged(source, immediate: true)
    }

    func pasteCallback(_ values: [String]) {
        let outcome = values.isEmpty ? "empty" : "dispatch_first"
        recordDiagnostic(
            "Paste callback received; item_count=\(values.count); outcome=\(outcome)",
            event: "ui.paste_callback",
            level: "INFO"
        )
        guard let first = values.first else { return }
        paste(first)
    }

    private var importRevision: UInt64 = 0
    private(set) var parsingImport = false

    public func importLink(_ url: URL) {
        invalidateSubscriptionRefresh()
        importRevision &+= 1
        let revision = importRevision
        parsingImport = true
        let link = url.absoluteString
        worker.async { [weak self, client] in
            let result = Result {
                try DobbyResponse.result(from: client.call("ParseImportLink", parameters: ["link": link]),
                                         as: DobbyImportLink.self)
            }
            Task { @MainActor [weak self] in
                guard let self, self.importRevision == revision else { return }
                self.parsingImport = false
                switch result {
                case let .success(parsed):
                    guard parsed.kind == "import", let source = parsed.source else { return }
                    if !self.importError.isEmpty {
                        if self.error == self.importError { self.setError("", origin: .other) }
                        self.importError = ""
                    }
                    self.pendingImport = source
                case let .failure(failure):
                    self.importError = failure.localizedDescription
                    self.setError(failure.localizedDescription, origin: .other)
                }
            }
        }
    }

    public func retryLoad() {
        resetClosedFailures()
        sourceChanged(sourceText, immediate: true)
    }

    public func reportLogsError(_ message: String) {
        logsError = message
        if !message.isEmpty { recordError(message) }
    }

    public func performPrimaryAction(_ index: Int? = nil) {
        guard canAct(index) else { return }
        if let pending = pendingSavedSelection, index == nil || pending.index == index {
            stop()
            return
        }
        if canUseSavedSelection {
            guard let inventory = displayedInventory else { return }
            if sourceIsDirty && hasCurrentSourceRejection {
                debounce?.cancel()
                debounce = nil
                loadRevision += 1
                pendingLoad = nil
                sourceLoadPreparation?.cancel()
                sourceLoadPreparation = nil
                markSourceAccepted(inventory.sourceURL)
            }
            cancelSavedSelection()
            let preparation = (client as? DobbySavedConnectPreparing).map {
                SavedConnectPreparation(request: $0.savedConnectSnapshotRequest())
            }
            pendingSavedSelection = PendingSavedSelection(source: inventory.sourceURL, digest: inventory.digest,
                                                          index: index, revision: selectionRevision,
                                                          preparation: preparation)
            requestVPNSetup()
            if !inventoryIsOffline {
                if preparation != nil && snapshotInFlight { snapshotRefreshPending = true }
                else { refreshSnapshot() }
            }
            return
        }
        if protectedRetryState, index == nil { retryActiveSelection(); return }
        if isStopTarget(index) { stop(); return }
        performCommand(index: index, stopping: false)
    }

    public func retryActiveSelection() {
        guard canRetryActiveSelection else { return }
        performCommand(index: nil, stopping: false, retrying: true)
    }

    public func stop() {
        cancelPreparedSourceLoad()
        guard canStop else { return }
        if pendingSavedSelection != nil {
            cancelSavedSelection()
            if !networkCanBeStopped && !hasUnacknowledgedTerminalFailure { return }
        }
        performCommand(index: nil, stopping: true)
    }

    func performCommand(index: Int?, stopping: Bool, retrying: Bool = false) {
        reconnect.userActed()
        autoFailureNotice = DobbyAutoFailureNotice()
        switchConflict = nil
        if stopping { acknowledgeDisplayedTransportFailure() } else { resetClosedFailures() }
        busy = true
        setError("", origin: .other)
        let current = snapshot
        let client = client
        worker.async { [weak self, client] in
            let outcome = Result<UInt64?, Error> {
                if stopping {
                    var parameters: [String: Any] = ["session_id": current.sessionID, "generation": current.generation]
                    if let activationID = current.activationID, activationID > 0 { parameters["activation_id"] = activationID }
                    try DobbyResponse.check(client.call("Stop", parameters: parameters))
                } else if retrying {
                    let latest = try DobbyResponse.result(from: client.call("Snapshot", parameters: ["session_id": current.sessionID]), as: DobbySessionSnapshot.self)
                    guard latest.canRetry, latest.vpnActive, latest.state == "FAILED",
                          latest.generation == current.generation, latest.activeDigest == current.activeDigest,
                          latest.activeMode == current.activeMode, latest.activeIndex == current.activeIndex else {
                        throw NSError(domain: "DobbyVPN.Session", code: 1, userInfo: [NSLocalizedDescriptionKey: "Connection changed before Retry. Refresh and try again."])
                    }
                    let reply = client.call("Start", parameters: [
                        "session_id": current.sessionID, "expected_sequence": latest.sequence,
                        "mode": current.activeMode, "index": current.activeIndex,
                        "digest": current.activeDigest,
                    ])
                    try DobbyResponse.check(reply)
                    if current.activeMode == "AUTO_SELECT", let activation = DobbyAutoStartReceipt.activation(in: reply),
                       activation > (latest.activationID ?? 0) { return activation }
                } else {
                    let reply = client.call("Start", parameters: [
                        "session_id": current.sessionID, "expected_sequence": current.sequence,
                        "mode": index == nil ? "AUTO_SELECT" : "PROFILE_INDEX", "index": index ?? 0,
                        "digest": current.digest, "replace_current": true,
                    ])
                    try DobbyResponse.check(reply)
                    if index == nil { return DobbyAutoStartReceipt.activation(in: reply) }
                }
                return nil
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.busy = false
                switch outcome {
                case let .success(activation?):
                    let digest = retrying ? current.activeDigest : current.digest
                    self.autoFailureNotice = DobbyAutoFailureNotice(sessionID: current.sessionID, activation: activation,
                                                                   providerDigest: digest)
                    self.observeAutoFailure()
                case .success(nil): break
                case let .failure(failure):
                    if index != nil, let conflict = DobbySwitchConflict(failure, from: current) {
                        if conflict.belongs(to: self.snapshot) { self.switchConflict = conflict }
                        self.recordError(conflict.message)
                    } else if DobbyVPNSetupFlow.report(failure, client: client) == nil {
                        let message = failure.localizedDescription
                        self.dismissedFailures.remove(message)
                        self.setError(message, origin: .other)
                    }
                }
                self.refreshSnapshot()
            }
        }
    }

    func setError(
        _ message: String,
        origin: DobbySessionErrorOrigin,
        record: Bool = true,
        preservingSnapshotFailure: Bool = false
    ) {
        if !preservingSnapshotFailure { snapshotFailureMessage = nil }
        if error == message {
            if message.isEmpty {
                errorOrigin = nil
            } else if origin == .other || errorOrigin == nil {
                // Source observations must not take ownership of an identical unrelated banner.
                errorOrigin = origin
            }
            return
        }
        errorOrigin = message.isEmpty ? nil : origin
        error = message
        if record && !message.isEmpty { recordError(message) }
    }

    func clearError(from origin: DobbySessionErrorOrigin) {
        guard errorOrigin == origin else { return }
        setError("", origin: origin)
    }

    func clearSnapshotFailure() {
        guard let failure = snapshotFailureMessage else { return }
        snapshotFailureMessage = nil
        guard errorOrigin == .other, error == failure else { return }
        setError("", origin: .other)
    }

    func observeSourceError(_ message: String, sessionID: String) {
        guard !message.isEmpty else {
            lastSourceErrorIdentity = nil
            if !sourceIsDirty { clearError(from: .sourceSnapshot) }
            return
        }

        let identity = DobbySourceErrorIdentity(sessionID: sessionID, message: message)
        if lastSourceErrorIdentity != identity {
            lastSourceErrorIdentity = identity
            recordError("Source snapshot error for session \(sessionID): \(message)")
        }
        guard !sourceIsDirty else { return }
        setError(message, origin: .sourceSnapshot, record: false)
    }

    public func setLogsVisible(_ visible: Bool) {
        logsVisible = visible
        if visible { refreshLogs() }
    }

    public func refreshLogs() {
        guard !logsInFlight else { logsRefreshPending = true; return }
        logsInFlight = true
        logsRefreshPending = false
        let revision = logsRevision
        let paths = client.diagnosticPaths
        let boundary = client.uiDiagnosticPath.appendingPathExtension("view")
        let cache = logViewCache
        logWorker.async { [weak self, cache] in
            let result = cache.preview(paths: paths, boundary: boundary)
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.logsInFlight = false
                if revision == self.logsRevision && !self.logsClearInFlight {
                    // Publish only real changes so an idle log view is not redrawn.
                    if self.logEntries != result.entries { self.logEntries = result.entries }
                    self.recordLogViewSize(logDisplayEntries(result.entries))
                    let logsError = [result.error, self.diagnosticWriteError].filter { !$0.isEmpty }.joined(separator: "\n")
                    if self.logsError != logsError { self.logsError = logsError }
                } else {
                    self.logsRefreshPending = true
                }
                if self.logsRefreshPending && !self.logsClearInFlight {
                    self.refreshLogs()
                }
            }
        }
    }

    public func clearLogs() {
        logsRevision += 1
        let revision = logsRevision
        logsClearInFlight = true
        logsRefreshPending = true
        let paths = client.diagnosticPaths
        let boundary = client.uiDiagnosticPath.appendingPathExtension("view")
        logWorker.async { [weak self] in
            let result = Result { try clearDiagnosticView(paths: paths, boundary: boundary) }
            Task { @MainActor [weak self] in
                guard let self, revision == self.logsRevision else { return }
                self.logsClearInFlight = false
                switch result {
                case .success:
                    self.logEntries = []
                    self.clearRevision += 1
                    self.recordAppStarted()
                case let .failure(error): self.reportLogsError(error.localizedDescription)
                }
                self.refreshLogs()
            }
        }
    }
}

extension DobbySessionViewModel {
    func closeLogEvent(_ event: DobbyLogEvent) {
        guard logEvents.contains(where: { $0.id == event.id }) else { return }
        if event.content == .storage {
            dismissDiagnosticStorageWarning()
            return
        }
        if event.isSubscription {
            pendingSubscriptionConfirmation?.showConfirmedNotice = false
            clearSubscriptionNotice()
            return
        }
        logEventQueue?.close(event, suppressFailure: !uploading)
        if event.id == logEventQueue?.currentErrorID { uploadError = "" }
        if event.id == logEventQueue?.currentResultID { uploadResult = nil }
    }

    var showsDiagnosticStorageWarning: Bool {
        if let logEventQueue, !logEventQueue.events.contains(where: { $0.content == .storage }) { return false }
        return diagnosticStorageWarningState == .pending && visibleFailure.isEmpty
    }

    func reportUIDiagnosticStorageFull() {
        // Keep dismissal for this model's lifetime, including failures from Close's own writes.
        guard diagnosticStorageWarningState == .unreported else { return }
        diagnosticStorageWarningState = .pending
        logEventQueue?.showStorageWarning()
    }

    func dismissDiagnosticStorageWarning() {
        diagnosticStorageWarningState = .dismissed
        logEventQueue?.removeStorageWarning()
    }

    /// A failed UI-log append is surfaced beside the other log-view failures.
    func reportUIDiagnosticFailure(_ failure: String) {
        diagnosticWriteError = failure
        logsError = failure
    }
}

extension DobbySessionViewModel {
    private var autoUploadInventory: DobbySessionSnapshot { liveSubscriptionInventory ?? snapshot }

    private var autoCardUploadTarget: DobbyAutoUploadTarget? {
        guard showsAutoFailureDialog, hasLiveSnapshot, !inventoryIsOffline, let target = autoFailureNotice.uploadTarget,
              target.matches(autoUploadInventory) else { return nil }
        return target
    }

    func logUploadAction(inDialog: Bool) -> DobbyLogUploadAction {
        guard inDialog else {
            return DobbyLogUploadAction(available: showsLogUploadButton, sending: uploading, perform: startLogsUpload)
        }
        let target = autoCardUploadTarget
        let sending = target != nil && activeLogUpload?.card == target?.owner
        return DobbyLogUploadAction(available: target != nil && (!uploading || sending), sending: sending) { [weak self] in
            if let target { self?.startLogsUpload(from: target) }
        }
    }

    func startLogsUpload() { startLogsUpload(from: nil) }

    private func startLogsUpload(from target: DobbyAutoUploadTarget?) {
        guard activeLogUpload == nil else { return }
        if let target {
            guard autoCardUploadTarget == target else { return }
        } else if !snapshot.logsUploadAvailable { return }
        let client = client
        let sessionID = target?.owner.sessionID ?? snapshot.sessionID
        let digest = target?.digest ?? snapshot.digest
        let writeError = diagnosticWriteError
        let operation = DobbyLogUploadOperation(card: target?.owner)
        activeLogUpload = operation
        logEventQueue?.beginUpload()
        uploadError = ""
        uploadResult = nil
        autoUploadOutcome = nil
        uploading = true
        Task { [weak self] in
            guard let self else { return }
            var directory: DobbyUploadDirectory?
            var result: DobbyUploadReference?
            var failure = ""
            defer {
                if let directory {
                    do { try self.removeUploadDirectory(directory) }
                    catch {
                        let cleanup = "Could not remove upload temporary: \(String(reflecting: error))"
                        failure = failure.isEmpty ? cleanup : failure + "\n" + cleanup
                        self.recordError(cleanup)
                    }
                }
                self.completeLogUpload(operation, result: result, failure: failure)
            }
            do {
                let dir = try DobbyUploadDirectory()
                directory = dir
                let file = dir.url.appendingPathComponent("archive.gz")
                let header = "DobbyVPN \(client.version)\nSource commit: \(client.sourceCommit)\nCaptured: \(ISO8601DateFormatter().string(from: Date()))\n\n" + writeError
                // Preparation follows archive creation so the accepted size is
                // the exact bytes. A failed flush aborts before capture.
                let issues = try await Task.detached {
                    do { try client.flushDiagnostics() }
                    catch { throw DobbyClientError.diagnostics("Backend diagnostic flush failed: \(String(reflecting: error))") }
                    return try exportDiagnostics(paths: client.diagnosticPaths, to: file, header: header)
                }.value
                guard issues.isEmpty else { throw DobbyClientError.diagnostics(issues) }
                let size = try FileManager.default.attributesOfItem(atPath: file.path)[.size] as? NSNumber
                let archiveBytes = size?.int64Value ?? 0
                let preparation = try await self.prepareLogUpload(client: client, sessionID: sessionID, digest: digest,
                                                                  archiveBytes: archiveBytes, target: target)
                try await uploadDiagnostics(preparation, file: file)
                guard self.activeLogUpload == operation else { return }
                let confirmed = DobbyUploadReference(reference: preparation.reference, completed: Date(), provider: preparation.provider)
                result = confirmed
                #if os(macOS)
                // dobby-cli shows the latest upload from this file. The upload already
                // succeeded; failing to save the reference must not be reported as a failed upload.
                do { try DobbyLatestUploadFile.write(confirmed, forLog: client.uiDiagnosticPath) }
                catch { self.recordError("Could not save latest upload reference: \(String(reflecting: error))") }
                #endif
            } catch {
                // Codes and technical details go to diagnostics only. "Didn't finish":
                // after a lost response the logs may already be on the server.
                self.recordError("Log upload failed: \(error.localizedDescription)")
                if let refusal = error as? DobbyUploadRefusal {
                    failure = target == nil ? refusal.appleMessage : refusal.autoMessage
                } else {
                    failure = "Log upload didn't finish. Try again, or use Share."
                }
            }
        }
    }

    func completeLogUpload(_ operation: DobbyLogUploadOperation, result: DobbyUploadReference?, failure: String) {
        guard activeLogUpload == operation else { return }
        defer {
            activeLogUpload = nil
            uploading = false
        }
        if let card = operation.card {
            if let result { recordUploadResult(result) }
            guard card == autoFailureNotice.uploadFeedbackOwner else { return }
            autoUploadOutcome = DobbyAutoUploadFeedback(operation: operation, result: result, error: failure)
        } else {
            if let result { finishUpload(result) }
            if !failure.isEmpty { uploadError = failure }
        }
    }

    private func prepareLogUpload(client: DobbySessionClient, sessionID: String, digest: String,
                                  archiveBytes: Int64, target: DobbyAutoUploadTarget?) async throws -> DobbyUploadPreparation {
        do {
            if let target { try await revalidateAutoUpload(target, client: client) }
            let prepared = try await Task.detached { () throws -> DobbyUploadPreparation in
                // The backend checks the same digest against the loaded inventory under its lock.
                let parameters: [String: Any] = ["session_id": sessionID, "digest": digest, "archive_bytes": archiveBytes]
                let reply = target == nil ? client.call("PrepareLogUpload", parameters: parameters)
                    : client.callOnRunningProvider("PrepareLogUpload", parameters: parameters)
                do {
                    return try DobbyResponse.result(from: reply, as: DobbyUploadPreparation.self)
                } catch let DobbyClientError.command(code, message) {
                    throw DobbyUploadRefusal(code: code, message: message)
                }
            }.value
            if let target, autoCardUploadTarget != target { throw DobbyUploadRefusal.unconfirmedAutoRecipient }
            return prepared
        } catch {
            guard let target else { throw error }
            let refusal = (error as? DobbyUploadRefusal) ?? DobbyUploadRefusal.unconfirmedAutoRecipient
            if !refusal.allowsAutoSendRetry || autoCardUploadTarget != target {
                autoFailureNotice.revokeUpload(for: target)
            }
            throw refusal
        }
    }

    private func revalidateAutoUpload(_ target: DobbyAutoUploadTarget, client: DobbySessionClient) async throws {
        guard autoCardUploadTarget == target else { throw DobbyUploadRefusal.unconfirmedAutoRecipient }
        let fresh = try await Task.detached {
            let reply = client.callOnRunningProvider("Snapshot", parameters: ["session_id": target.owner.sessionID])
            return try DobbyResponse.result(from: reply, as: DobbySessionSnapshot.self)
        }.value
        guard autoCardUploadTarget == target, fresh.sequence >= autoUploadInventory.sequence,
              target.matches(fresh) else { throw DobbyUploadRefusal.unconfirmedAutoRecipient }
    }

    var logsShareError: String { logsShareError(inDialog: false) }

    func logsShareError(inDialog: Bool) -> String {
        guard let feedback = logsShareFeedback, feedback.belongs(to: autoFailureNotice) else { return "" }
        if inDialog && (feedback.card == nil || !autoFailureNotice.isOpen) { return "" }
        return feedback.error
    }

    public func prepareLogsExport(completion: @escaping @MainActor (URL) -> Void) {
        prepareLogsExport(fromCard: nil) { completion($0.url) }
    }

    func prepareLogsExport(fromCard card: DobbyAutoFailureNotice.Owner?, completion: @escaping @MainActor (DobbyLogsExport) -> Void) {
        guard !exportingLogs else { return }
        if let card, !autoFailureNotice.isOpen || card != autoFailureNotice.owner { return }
        let feedback = DobbyLogsShareFeedback(card: card)
        exportingLogs = true
        logsShareFeedback = feedback
        let client = client
        let writeError = diagnosticWriteError
        let reportError: @MainActor (String) -> Void = { [weak self] message in
            self?.setLogsShareError(message, exportID: feedback.id)
            if !message.isEmpty { self?.recordError(message) }
        }
        logWorker.async { [weak self, client] in
            let url = FileManager.default.temporaryDirectory
                .appendingPathComponent("DobbyVPN-logs-\(feedback.id.uuidString).gz")
            do {
                let issues = try exportLocalDiagnostics(client: client, to: url, writeError: writeError)
                Task { @MainActor [weak self] in
                    self?.exportingLogs = false
                    self?.setLogsShareError(issues, exportID: feedback.id)
                    completion(DobbyLogsExport(url: url, reportError: reportError))
                }
            } catch {
                let message = String(reflecting: error)
                Task { @MainActor [weak self] in
                    self?.exportingLogs = false
                    reportError(message)
                }
            }
        }
    }

    private func setLogsShareError(_ message: String, exportID: UUID) {
        guard let feedback = logsShareFeedback, feedback.id == exportID, feedback.belongs(to: autoFailureNotice) else { return }
        logsShareFeedback?.error = message
    }
}

extension DobbySessionViewModel {
    func markSourceAccepted(_ source: String) {
        clearSourceFeedback()
        acceptedSource = source
        sourceIsDirty = false
        sourceText = source
    }

    private var connected: Bool { snapshot.primaryAction == "STOP" }

    public var mainActionTitle: String {
        if vpnPermissionNeeded { return "Allow VPN" }
        if pendingSavedSelection != nil { return "Cancel" }
        if protectedRetryState { return busy ? "Retrying…" : "Retry" }
        if !networkCanBeStopped { return busy ? "Connecting…" : "Auto connect" }
        if snapshot.state == "CONNECTED" && snapshot.pendingTarget == nil { return "Disconnect" }
        if snapshot.state == "STOPPING" { return "Stopping…" }
        return busy ? "Stopping…" : "Stop"
    }

    public var mainActionEnabled: Bool {
        canRetryVPNSetup || canRetryActiveSelection ||
            ((pendingSavedSelection != nil || networkCanBeStopped) && canStop) || canAct()
    }

    public func mainAction() {
        if vpnPermissionNeeded { retryVPNSetup() }
        else if protectedRetryState { retryActiveSelection() }
        else if pendingSavedSelection != nil || networkCanBeStopped { stop() }
        else { performPrimaryAction() }
    }

    public func profileStatus(_ index: Int) -> DobbyProfileStatus? {
        guard snapshot.activeDigest == snapshot.digest else { return nil }
        let target = sessionStatus == .failed ? snapshot.failureProfile ?? snapshot.activeProfile : snapshot.activeProfile
        let active = target.map { $0.index == index }
            ?? (snapshot.activeMode == "PROFILE_INDEX" && snapshot.activeIndex == index)
        return active ? sessionStatus : nil
    }

    public func profileActionTitle(_ index: Int) -> String {
        let title = actionTitle(index)
        return profileStatus(index) == .connecting || title == "Stop" ? "Connecting…" : title
    }

    /// A running connection or unacknowledged failure from a replaced subscription.
    public var orphanProfile: DobbyProfile? {
        guard snapshot.activeDigest != snapshot.digest else { return nil }
        if sessionStatus == .failed { return snapshot.failureProfile ?? snapshot.activeProfile }
        return connected ? snapshot.activeProfile : nil
    }

    public var sessionStatus: DobbyProfileStatus? {
        if snapshot.recovering { return .reconnecting }
        switch snapshot.state {
        case "CONNECTED": return .connected
        case "PROBING", "PREPARING": return .connecting
        case "STOPPING": return .stopping
        default: return snapshot.lastFailure == nil || snapshot.failureAcknowledged ? nil : .failed
        }
    }

    var rowFailureReason: String? {
        guard sessionStatus == .failed, let failure = snapshot.lastFailure else { return nil }
        return "\(failure.message) (\(failure.code))"
    }

    func profileDetails(_ profile: DobbyProfile, status: DobbyProfileStatus?, orphan: Bool = false) -> [String?] {
        let protocolName: String?
        switch profile.protocolName {
        case "": protocolName = nil
        case "OUTLINE": protocolName = "Outline"
        case "XRAY": protocolName = "Xray"
        case "TRUST_TUNNEL": protocolName = "TrustTunnel"
        case "MIERU": protocolName = "Mieru"
        default: protocolName = profile.protocolName
        }
        return [protocolName, status?.rawValue, status == .failed ? rowFailureReason : nil,
                orphan ? "not in subscription" : nil]
    }

    private func failures(includingSelectionFailure: Bool = true) -> [String] {
        var seen = Set<String>()
        let snapshotFailure = includingSelectionFailure || !snapshot.isSelectionFailure
            ? snapshot.lastFailure.map { "\($0.message) (\($0.code))" } ?? "" : ""
        return [importError, loadErrorInline ? "" : loadError, disconnectFailure, error, snapshotFailure, logsError]
            .filter { !$0.isEmpty && seen.insert($0).inserted }
    }

    public var failureDetail: String { failures().first ?? "" }

    public var visibleFailure: String {
        failures(includingSelectionFailure: false).first { !dismissedFailures.contains($0) } ?? ""
    }

    /// Import guidance is cleared; other failures stay set while their cause persists, so polling cannot reopen them.
    public func closeFailure() {
        let shown = visibleFailure
        let branch = shown.isEmpty ? "none" : shown == importError ? "import" : shown == loadError ? "load" : "retained"
        let scalarCount = shown.unicodeScalars.count
        recordDiagnostic("phase=requested branch=\(branch) scalar_count=\(scalarCount) visible_before=\(!shown.isEmpty)",
                         event: "ui.error_close", level: "DEBUG")
        if !shown.isEmpty {
            if shown == disconnectFailure, let observer = client as? DobbyDisconnectObserving {
                observer.acknowledgeDisconnect(shown)
                disconnectFailure = observer.disconnectFailure
            } else if shown == importError {
                dismissError()
            } else {
                dismissedFailures.insert(shown)
            }
        }
        recordDiagnostic("phase=completed branch=\(branch) scalar_count=\(scalarCount) " +
                         "same_failure_retained=\(!shown.isEmpty && failures().contains(shown)) " +
                         "same_failure_visible=\(!shown.isEmpty && visibleFailure == shown) visible_after=\(!visibleFailure.isEmpty)",
                         event: "ui.error_close", level: "DEBUG")
    }

    private func acknowledgeDisplayedTransportFailure() {
        guard let failure = snapshot.lastFailure else { return }
        let message = "\(failure.message) (\(failure.code))"
        if visibleFailure == message { dismissedFailures.insert(message) }
    }

    /// A new attempt shows its failure again, even when it repeats one the user closed.
    private func resetClosedFailures() {
        if !dismissedFailures.isEmpty { dismissedFailures = [] }
    }

    func pruneClosedFailures() {
        let current = Set(failures())
        if !dismissedFailures.isSubset(of: current) { dismissedFailures.formIntersection(current) }
    }
}

extension DobbySessionViewModel {
    public var vpnNotSetUp: Bool { vpnSetup.notSetUp }
    public var vpnSetupExplanationVisible: Bool { vpnSetup.explanationVisible }
    /// The denied (or timed-out) setup shown inline; its detail is only behind Copy.
    public var vpnPermissionNeeded: Bool { snapshot.sessionID.isEmpty && vpnSetup.failure != nil }
    public var vpnSetupFailureDetail: String { vpnSetup.failure ?? "" }
    public var canRetryVPNSetup: Bool { snapshot.sessionID.isEmpty && vpnSetup.canRetry }

    /// "Allow VPN": after a refusal only this tap saves again.
    public func retryVPNSetup() {
        guard canRetryVPNSetup else { return }
        recordDiagnostic("VPN setup retried by the user", event: "vpn.setup", level: "INFO")
        startVPNSetup()
    }

    /// "Continue" on the explanation: the save that shows the iOS permission prompt.
    public func continueVPNSetup() {
        guard updateVPNSetup({ $0.dismissExplanation() }) else { return }
        recordDiagnostic("VPN setup continued after the explanation", event: "vpn.setup", level: "INFO")
        startVPNSetup()
    }

    func requestVPNSetup() {
        if updateVPNSetup({ $0.request() }) { recordDiagnostic("VPN setup explanation shown", event: "vpn.setup", level: "INFO") }
    }

    private func startVPNSetup() {
        resetClosedFailures()
        if snapshotInFlight {
            updateVPNSetup { $0.retryPending = true }
        } else {
            refreshSnapshot(retryingVPNSetup: true)
        }
    }

    /// Publishes only real changes, so polling does not redraw the window.
    @discardableResult
    func updateVPNSetup<T>(_ change: (inout DobbyVPNSetupFlow) -> T) -> T {
        var value = vpnSetup
        let result = change(&value)
        if value != vpnSetup { vpnSetup = value }
        return result
    }
}

func validSubscription(_ value: String) -> Bool {
    guard let url = URLComponents(string: value) else { return false }
    return url.scheme?.lowercased() == "https" && !(url.host ?? "").isEmpty
}

private struct DobbyImportLink: Decodable {
    let kind: String
    let source: String?
}

extension DobbySessionViewModel {
    public func confirmImport() {
        importRevision &+= 1
        parsingImport = false
        guard let source = pendingImport else { return }
        pendingImport = nil
        paste(source)
    }

    public func cancelImport() { importRevision &+= 1; parsingImport = false; pendingImport = nil }

    func recordErrorCopy(_ observation: ErrorCopyObservation) {
        let accepted = observation.accepted.map { String($0) } ?? "unavailable"
        recordDiagnostic(
            "phase=\(observation.phase) unicode_scalars=\(observation.scalarCount) " +
            "utf8_bytes=\(observation.utf8Count) pasteboard_change_count=\(observation.changeCount) accepted=\(accepted)",
            event: "ui.error_copy", level: "DEBUG"
        )
    }
}
