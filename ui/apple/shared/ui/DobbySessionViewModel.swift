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
    case other
}

private struct DobbySourceErrorIdentity: Equatable {
    let sessionID: String
    let message: String
}

public enum DobbyProfileStatus: String {
    case connecting, connected, reconnecting, stopping, failed
}

@MainActor
public final class DobbySessionViewModel: ObservableObject {
    @Published public internal(set) var snapshot = DobbySessionSnapshot.empty { didSet { reconnect.observe(snapshot, busy: busy) } }
    @Published public internal(set) var savedInventory: DobbySavedInventory?
    @Published public internal(set) var networkAvailable: Bool?
    @Published var savedInventoryLoading = false
    @Published var savedInventoryError = ""
    var savedInventoryRead = false
    var hasLiveSnapshot = false
    var providerOffline = false
    var snapshotRefreshPending = false
    var inventoryLogIdentity = ""
    struct PendingSavedSelection {
        let source: String
        let digest: String
        let index: Int?
        let revision: UInt64
    }
    @Published var pendingSavedSelection: PendingSavedSelection?
    var selectionRevision: UInt64 = 0
    var reconnect = ReconnectStatus() // read by reconnectText(now:) in DobbySessionClient.swift
    @Published public private(set) var busy = false
    @Published public private(set) var error = ""
    @Published public private(set) var importError = ""
    /// An import link waits here until the user confirms that it may replace the saved subscription.
    @Published public private(set) var pendingImport: String?
    @Published var logEntries: [DobbyLogEntry] = []
    var lastLoggedLogSizeBuckets: String?
    @Published var clearRevision = 0
    @Published public private(set) var logsError = ""
    @Published public private(set) var exportingLogs = false
    /// While true the Upload button reads "Uploading…" and is disabled.
    @Published private(set) var uploading = false
    @Published private var logEventQueue: DobbyLogEventQueue?
    var logEvents: [DobbyLogEvent] { logEventQueue?.events ?? [] }
    @Published var uploadError = "" {
        didSet { logEventQueue?.showFailure(uploadError) }
    }
    @Published var uploadResult: DobbyUploadReference? {
        didSet { logEventQueue?.showSuccess(uploadResult?.reference) }
    }
    private let removeUploadDirectory: (DobbyUploadDirectory) throws -> Void
    private var announcedSubscriptionID: UUID?
    private let noticeScheduler: any DobbySessionDebounceScheduling
    private var subscriptionExpiry: (any DobbySessionScheduledWork)?
    var announcedUploadReference = ""
    private var uploadTask: Task<Void, Never>?
    private static var cleanedUploadDirectories = false

    @Published public var sourceText = "" {
        didSet {
            sourceIsDirty = sourceText != acceptedSource
        }
    }

    @Published private(set) var refreshingSubscription = false
    @Published public private(set) var loading = false
    @Published public private(set) var loadError = ""
    @Published private var dismissedFailures = Set<String>()
    private let loadWorker = DispatchQueue(label: "com.dobbyvpn.native-ui.configuration")
    private var loadInFlight = false
    var loadRevision = 0
    var pendingLoad: (source: String, automaticOwner: String?)?
    private let debounceScheduler: any DobbySessionDebounceScheduling
    private var debounce: (any DobbySessionScheduledWork)?
    var restoredLoad = ""
    var acceptedSequence: Int64 = 0

    public let client: DobbySessionClient
    let worker = DispatchQueue(label: "com.dobbyvpn.native-ui.session")
    private var timer: Timer?
    var snapshotInFlight = false
    var refreshCommitRevision = 0
    private var pendingSubscriptionConfirmation: PendingSubscriptionConfirmation?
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

    public var inventoryReady: Bool {
        snapshot.configured && snapshot.sequence >= acceptedSequence && !sourceIsDirty && !loading && (loadError.isEmpty || snapshot.sourceURL == sourceText)
    }

    var protectedRetryState: Bool {
        snapshot.state == "FAILED" && snapshot.vpnActive && snapshot.canRetry && snapshot.primaryAction == "RETRY"
    }

    public var canRetryActiveSelection: Bool {
        !busy && !snapshot.sessionID.isEmpty && protectedRetryState
    }

    var networkCanBeStopped: Bool {
        snapshot.vpnActive || snapshot.primaryAction == "STOP"
    }

    public var hasUnacknowledgedTerminalFailure: Bool {
        snapshot.generation > 0 && snapshot.lastFailure != nil && !snapshot.failureAcknowledged &&
            snapshot.cleanupComplete && !snapshot.vpnActive &&
            (snapshot.state == "IDLE" || snapshot.state == "FAILED")
    }

    public var canStop: Bool {
        pendingSavedSelection != nil ||
            (!busy && !snapshot.sessionID.isEmpty && (networkCanBeStopped || hasUnacknowledgedTerminalFailure))
    }

    public func isStopTarget(_ index: Int?) -> Bool {
        if let pending = snapshot.pendingTarget {
            return pending.digest == snapshot.digest && (index == nil ? pending.mode == "AUTO_SELECT" : pending.mode == "PROFILE_INDEX" && pending.index == index)
        }
        guard snapshot.primaryAction == "STOP" else { return false }
        if index == nil { return snapshot.activeMode == "AUTO_SELECT" && snapshot.activeDigest == snapshot.digest }
        guard snapshot.activeDigest == snapshot.digest else { return false }
        return snapshot.state == "CONNECTED" ? snapshot.activeProfile?.index == index : snapshot.activeMode == "PROFILE_INDEX" && snapshot.activeIndex == index
    }

    public func actionTitle(_ index: Int? = nil) -> String {
        if let pending = pendingSavedSelection, index == nil || pending.index == index { return "Cancel" }
        if isStopTarget(index) { return snapshot.state == "CONNECTED" && snapshot.pendingTarget == nil ? "Connected" : "Stop" }
        return index == nil ? "Auto connect" : snapshot.state == "CONNECTED" && snapshot.pendingTarget == nil ? "Switch" : "Connect"
    }

    public func canAct(_ index: Int? = nil) -> Bool {
        if let pending = pendingSavedSelection, index == nil || pending.index == index { return true }
        if canUseSavedSelection {
            return index == nil || displayedInventory?.profiles.contains(where: { $0.index == index }) == true
        }
        guard !busy, !snapshot.sessionID.isEmpty else { return false }
        if isStopTarget(index) { return true }
        if protectedRetryState { return index == nil && canRetryActiveSelection }
        return inventoryReady && (snapshot.primaryAction == "START" || snapshot.canSwitch)
    }

    public func dismissError() {
        if importError.isEmpty {
            error = ""
            return
        }
        if error == importError { error = "" }
        importError = ""
    }

    public func sourceChanged(_ value: String, immediate: Bool = false) {
        scheduleSourceLoad(value, immediate: immediate, automaticOwner: nil)
    }

    public func paste(_ value: String) {
        resetClosedFailures()
        let source = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard validSubscription(source) else {
            let message = "Paste an HTTPS subscription URL with a host"
            // Closing the popup keeps the error, so a repeated rejection is logged here.
            if error == message { recordError(message) }
            setError(message, origin: .other)
            return
        }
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

    func loadNext() {
        guard !loadInFlight, let (source, automaticOwner) = pendingLoad, !snapshot.sessionID.isEmpty else { return }
        pendingLoad = nil
        loadInFlight = true
        loading = true
        let revision = loadRevision
        let client = client
        loadWorker.async { [weak self, client] in
            let result = Result { () -> Int64? in
                let current = try DobbyResponse.result(from: client.call("Snapshot", parameters: ["session_id": ""]), as: DobbySessionSnapshot.self)
                if let automaticOwner, current.sessionID != automaticOwner || current.serviceRestorePending || current.configured {
                    // Recheck the live owner before loading its saved source. Configure supersedes its restore.
                    return nil
                }
                let response = client.call("Configure", parameters: [
                    "session_id": current.sessionID, "expected_sequence": current.sequence, "source": source,
                ])
                return try DobbyResponse.result(from: response, as: ConfigurationReceipt.self).sequence
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.loadInFlight = false
                self.loading = false
                if revision == self.loadRevision {
                    switch result {
                    case let .success(sequence?):
                        self.acceptedSequence = sequence
                        self.markSourceAccepted(source)
                    case .success(nil):
                        self.sourceIsDirty = false
                    case let .failure(failure) where automaticOwner != nil && self.isOfflineSnapshotFailure(failure):
                        self.sourceIsDirty = false
                        if self.pendingLoad == nil { self.pendingLoad = (source, automaticOwner) }
                        self.observeSnapshotFailure(failure)
                    case let .failure(failure) where DobbyVPNSetupFlow.report(failure, client: client) != nil:
                        // The VPN profile is gone; keep the subscription until setup succeeds.
                        if self.pendingLoad == nil { self.pendingLoad = (source, automaticOwner) }
                    case let .failure(failure):
                        if automaticOwner != nil { self.sourceIsDirty = false }
                        let accepted = self.snapshot.sourceURL
                        let sameSource = self.snapshot.configured && !accepted.isEmpty && accepted == source
                        if sameSource { self.sourceIsDirty = false }
                        let owner = self.snapshot.configured && !sameSource && !accepted.isEmpty
                            ? " Showing profiles from the previously accepted subscription." : ""
                        let detail = DobbyDiagnosticRedaction.redact(failure.localizedDescription)
                        self.loadError = "Could not load the subscription link: \(detail).\(owner)"
                    }
                }
                self.refreshSnapshot()
                self.loadNext()
            }
        }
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
            selectionRevision &+= 1
            pendingSavedSelection = PendingSavedSelection(source: inventory.sourceURL, digest: inventory.digest,
                                                          index: index, revision: selectionRevision)
            requestVPNSetup()
            if !inventoryIsOffline { refreshSnapshot() }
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
        guard canStop else { return }
        if pendingSavedSelection != nil {
            cancelSavedSelection()
            if !networkCanBeStopped && !hasUnacknowledgedTerminalFailure { return }
        }
        performCommand(index: nil, stopping: true)
    }

    func performCommand(index: Int?, stopping: Bool, retrying: Bool = false) {
        reconnect.userActed()
        if stopping { acknowledgeDisplayedTransportFailure() } else { resetClosedFailures() }
        busy = true
        setError("", origin: .other)
        let current = snapshot
        let client = client
        worker.async { [weak self, client] in
            let outcome = Result {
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
                    try DobbyResponse.check(client.call("Start", parameters: [
                        "session_id": current.sessionID, "expected_sequence": latest.sequence,
                        "mode": current.activeMode, "index": current.activeIndex,
                        "digest": current.activeDigest,
                    ]))
                } else {
                    try DobbyResponse.check(client.call("Start", parameters: [
                        "session_id": current.sessionID, "expected_sequence": current.sequence,
                        "mode": index == nil ? "AUTO_SELECT" : "PROFILE_INDEX", "index": index ?? 0,
                        "digest": current.digest, "replace_current": true,
                    ]))
                }
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.busy = false
                if case let .failure(failure) = outcome, DobbyVPNSetupFlow.report(failure, client: client) == nil {
                    let message = failure.localizedDescription
                    self.dismissedFailures.remove(message)
                    self.setError(message, origin: .other)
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
    func scheduleSourceLoad(_ value: String, immediate: Bool, automaticOwner: String?) {
        if !immediate && value == sourceText { return }
        if refreshingSubscription && value == sourceText { return }
        clearSubscriptionNotice()
        if automaticOwner == nil { cancelSavedSelection() }
        sourceText = value
        sourceIsDirty = true
        if automaticOwner == nil {
            importError = ""
            setError("", origin: .other)
        }
        loadError = ""
        // Typing only forgets the closed failures it cleared; a persistent one must not reopen on every keystroke.
        pruneClosedFailures()
        loadRevision += 1
        pendingLoad = nil
        debounce?.cancel()
        debounce = nil
        let source = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard validSubscription(source) else { return }
        let revision = loadRevision
        let enqueueLoad: @MainActor () -> Void = { [weak self] in
            guard let self, revision == self.loadRevision else { return }
            self.debounce = nil
            self.pendingLoad = (source, automaticOwner)
            // A subscription entered before setup is the user action that starts it.
            self.requestVPNSetup()
            self.loadNext()
        }
        if immediate {
            enqueueLoad()
        } else {
            debounce = debounceScheduler.schedule(afterNanoseconds: 400_000_000, action: enqueueLoad)
        }
    }
}

extension DobbySessionViewModel {
    func fitLogEvents(_ heights: [UUID: CGFloat]) {
        if let fitted = logEventQueue?.fitted(to: heights) { logEventQueue = fitted }
    }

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

    func removeCurrentErrorNotice() { logEventQueue?.removeCurrentError() }
    func removeCurrentResultNotice() { logEventQueue?.removeCurrentResult() }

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

/// An upload preparation the backend refused with a message meant for the user.
struct DobbyUploadRefusal: LocalizedError, Sendable {
    let code: String
    let message: String
    var errorDescription: String? { "\(message) (\(code))" }

    var appleMessage: String {
        // The shared refusal has no reason field. Match these two complete
        // messages so another CONFLICT keeps its own guidance.
        switch (code, message) {
        case ("NOT_CONFIGURED", "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or export logs to share them."):
            return "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later, or use Send over… to share them."
        case ("CONFLICT", "Log upload isn't available for this configuration. Export logs to share them."):
            return "Log upload isn't available for this configuration. Use Send over… to share them."
        default:
            return message
        }
    }
}

extension DobbySessionViewModel {
    var showsLogUploadButton: Bool { uploading || snapshot.logsUploadAvailable }

    func startLogsUpload() {
        guard uploadTask == nil, snapshot.logsUploadAvailable else { return }
        let client = client
        let sessionID = snapshot.sessionID
        let digest = snapshot.digest
        let writeError = diagnosticWriteError
        logEventQueue?.beginUpload()
        uploadError = ""
        uploadResult = nil
        uploading = true
        uploadTask = Task { [weak self] in
            guard let self else { return }
            var directory: DobbyUploadDirectory?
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
                if !failure.isEmpty { self.uploadError = failure }
                self.uploadTask = nil
                self.uploading = false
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
                let preparation = try await Task.detached { () throws -> DobbyUploadPreparation in
                    do {
                        return try DobbyResponse.result(from: client.call("PrepareLogUpload", parameters: [
                            "session_id": sessionID, "digest": digest, "archive_bytes": archiveBytes,
                        ]), as: DobbyUploadPreparation.self)
                    } catch let DobbyClientError.command(code, message) where code == "CONFLICT" || code == "NOT_CONFIGURED" {
                        // The backend words these refusals for the user.
                        throw DobbyUploadRefusal(code: code, message: message)
                    }
                }.value
                try await uploadDiagnostics(preparation, file: file)
                let result = DobbyUploadReference(reference: preparation.reference, completed: Date(), provider: preparation.provider)
                self.finishUpload(result)
                #if os(macOS)
                // dobby-cli shows the latest upload from this file. The upload already
                // succeeded; failing to save the reference must not be reported as a failed upload.
                do { try DobbyLatestUploadFile.write(result, forLog: client.uiDiagnosticPath) }
                catch { self.recordError("Could not save latest upload reference: \(String(reflecting: error))") }
                #endif
            } catch {
                // Codes and technical details go to diagnostics only. "Didn't finish":
                // after a lost response the logs may already be on the server.
                self.recordError("Log upload failed: \(error.localizedDescription)")
                failure = (error as? DobbyUploadRefusal)?.appleMessage
                    ?? "Log upload didn't finish. Try again, or use Send over… to share them."
            }
        }
    }

    public func prepareLogsExport(completion: @escaping @MainActor (URL) -> Void) {
        guard !exportingLogs else { return }
        exportingLogs = true
        let client = client
        let writeError = diagnosticWriteError
        logWorker.async { [weak self, client] in
            let url = FileManager.default.temporaryDirectory
                .appendingPathComponent("DobbyVPN-logs-\(UUID().uuidString).gz")
            do {
                let issues = try exportLocalDiagnostics(client: client, to: url, writeError: writeError)
                Task { @MainActor [weak self] in
                    self?.exportingLogs = false
                    self?.logsError = issues
                    completion(url)
                }
            } catch {
                let message = String(reflecting: error)
                Task { @MainActor [weak self] in
                    self?.exportingLogs = false
                    self?.reportLogsError(message)
                }
            }
        }
    }
}

extension DobbySessionViewModel {
    func markSourceAccepted(_ source: String) {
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

    private var failures: [String] {
        var seen = Set<String>()
        return [importError, loadError, disconnectFailure, error, snapshot.lastFailure.map { "\($0.message) (\($0.code))" } ?? "", logsError]
            .filter { !$0.isEmpty && seen.insert($0).inserted }
    }

    public var failureDetail: String { failures.first ?? "" }

    public var visibleFailure: String {
        failures.first { !dismissedFailures.contains($0) } ?? ""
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
                         "same_failure_retained=\(!shown.isEmpty && failures.contains(shown)) " +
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
        let current = Set(failures)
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

    private func isOfflineSnapshotFailure(_ failure: Error) -> Bool {
        guard client is DobbyVPNSetupProviding,
              case DobbyClientError.command(code: "NO_NETWORK", message: _) = failure else { return false }
        return true
    }

    func observeSnapshotFailure(_ failure: Error) {
        rememberInventory(snapshot)
        snapshot = .empty
        if isOfflineSnapshotFailure(failure) {
            providerOffline = true
            clearSnapshotFailure()
            recordInventoryState()
            return
        }
        guard let report = DobbyVPNSetupFlow.report(failure, client: client) else {
            updateVPNSetup { $0.ready() }
            snapshotFailureMessage = failure.localizedDescription
            setError(failure.localizedDescription, origin: .other, preservingSnapshotFailure: true)
            return
        }
        if let newFailure = updateVPNSetup({ $0.observe(report) }) { recordError("VPN setup failed: \(newFailure)") }
        // An earlier transport error no longer describes this state.
        clearSnapshotFailure()
        if report == .notSetUp && (pendingLoad != nil || pendingSavedSelection != nil) { requestVPNSetup() }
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

private struct SubscriptionReceipt: Decodable {
    let digest: String
    let sequence: Int64
}

private struct PendingSubscriptionConfirmation {
    let owner: DobbySessionSnapshot
    var revision: Int
    let source: String
    let receipt: SubscriptionReceipt?
    // A verified result can be shown even if a concurrent poll advanced the
    // snapshot before the intermediate warning could be displayed.
    var showConfirmedNotice = true
}

private extension DobbySessionSnapshot {
    var allowsSubscriptionRefresh: Bool {
        !sessionID.isEmpty && !vpnActive && !recovering && !serviceRestorePending &&
        cleanupComplete && pendingTarget == nil && !canSwitch && nextRetryAt == nil &&
        (primaryAction == "START" || (state == "IDLE" && primaryAction == "NONE")) &&
        ["IDLE", "CONFIGURED", "STOPPED", "FAILED"].contains(state)
    }

    func sameRefreshOwner(as other: Self) -> Bool {
        allowsSubscriptionRefresh && other.allowsSubscriptionRefresh &&
        sessionID == other.sessionID && generation == other.generation &&
        networkGeneration == other.networkGeneration
    }

    func sameInventory(as other: Self) -> Bool {
        sequence == other.sequence && configured == other.configured && digest == other.digest &&
        sourceURL.utf8.elementsEqual(other.sourceURL.utf8)
    }
}

extension DobbySessionViewModel {
    var subscriptionNotice: DobbyLogEvent? { logEventQueue?.subscriptionNotice }

    func announceSubscription(audible: Bool, post: (String) -> Void) {
        guard audible, visibleFailure.isEmpty, pendingImport == nil, !vpnSetupExplanationVisible,
              let event = subscriptionNotice, event.id != announcedSubscriptionID,
              case .subscription(let message, _) = event.content else { return }
        announcedSubscriptionID = event.id
        post(message)
    }

    private func cancelSubscriptionExpiry() {
        subscriptionExpiry?.cancel()
        subscriptionExpiry = nil
    }

    func clearSubscriptionNotice() {
        cancelSubscriptionExpiry()
        logEventQueue?.removeSubscription()
    }

    private var subscriptionURL: String { sourceText.trimmingCharacters(in: .whitespacesAndNewlines) }

    var showsSubscriptionRefresh: Bool {
        canRefreshSubscription || (refreshingSubscription && snapshot.allowsSubscriptionRefresh)
    }

    var canRefreshSubscription: Bool {
        guard snapshot.allowsSubscriptionRefresh, snapshot.sequence >= acceptedSequence,
              !busy, !loading, !loadInFlight, pendingLoad == nil, !parsingImport, pendingImport == nil,
              pendingSavedSelection == nil,
              validSubscription(subscriptionURL) else { return false }
        let acceptedURL = snapshot.configured && snapshot.sourceURL.utf8.elementsEqual(subscriptionURL.utf8)
        return !acceptedURL || (snapshot.primaryAction == "START" && !snapshot.digest.isEmpty)
    }

    func invalidateSubscriptionRefresh() {
        if refreshingSubscription { loadRevision &+= 1 }
    }

    /// The service owns the accepted URL. A typed but unaccepted URL still uses Configure.
    func refreshSubscription() {
        guard canRefreshSubscription else { return }
        let source = subscriptionURL
        let owner = snapshot
        let refresh = owner.configured && owner.sourceURL.utf8.elementsEqual(source.utf8)
        debounce?.cancel()
        debounce = nil
        let previousRevision = loadRevision
        loadRevision &+= 1
        let revision = loadRevision
        if pendingSubscriptionConfirmation?.revision == previousRevision,
           pendingSubscriptionConfirmation?.source.utf8.elementsEqual(source.utf8) == true {
            pendingSubscriptionConfirmation?.revision = revision
        } else {
            pendingSubscriptionConfirmation = nil
        }
        loadInFlight = true
        refreshingSubscription = true
        loading = true
        loadError = ""
        clearSubscriptionNotice()
        let client = client
        loadWorker.async { [weak self] in
            let before = Self.subscriptionSnapshot(client)
            Task { @MainActor [weak self] in
                guard let self else { return }
                guard self.ownsRefresh(revision, source, owner), self.snapshot.sameInventory(as: owner) else {
                    self.endSubscriptionRefresh()
                    return
                }
                guard case .success(let current) = before else {
                    self.showSubscriptionNotice("Could not check the subscription. Try again.", failed: true)
                    self.endSubscriptionRefresh()
                    return
                }
                guard current.sameRefreshOwner(as: owner), current.sameInventory(as: owner) else {
                    self.endSubscriptionRefresh()
                    self.refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
                    return
                }
                self.loadWorker.async { [weak self] in
                    var params: [String: Any] = ["session_id": current.sessionID, "expected_sequence": current.sequence]
                    if refresh {
                        params["digest"] = current.digest
                    } else {
                        params["source"] = source
                        params["manual_refresh"] = true
                    }
                    let reply = client.callForSubscriptionRefresh(refresh ? "RefreshSubscription" : "Configure",
                                                                  parameters: params)
                    let receipt = Result {
                        let result = try DobbyResponse.result(from: reply, as: SubscriptionReceipt.self)
                        guard !result.digest.isEmpty else { throw DobbyClientError.invalidResponse }
                        return result
                    }
                    let after = Self.subscriptionSnapshot(client)
                    Task { @MainActor [weak self] in
                        guard let self else { return }
                        defer { self.endSubscriptionRefresh() }
                        guard self.ownsRefresh(revision, source, owner) else { return }
                        self.finishSubscriptionRefresh(source, owner: owner, receipt: receipt, after: after)
                    }
                }
            }
        }
    }

    private nonisolated static func subscriptionSnapshot(_ client: DobbySessionClient) -> Result<DobbySessionSnapshot, Error> {
        Result {
            try DobbyResponse.result(from: client.callForSubscriptionRefresh("Snapshot", parameters: ["session_id": ""]),
                                     as: DobbySessionSnapshot.self)
        }
    }

    private func ownsRefresh(_ revision: Int, _ source: String, _ owner: DobbySessionSnapshot) -> Bool {
        revision == loadRevision && subscriptionURL.utf8.elementsEqual(source.utf8) &&
        snapshot.sameRefreshOwner(as: owner) && !busy && pendingSavedSelection == nil
    }

    private func endSubscriptionRefresh() {
        refreshingSubscription = false
        loading = false
        loadInFlight = false
        loadNext()
    }

    private func finishSubscriptionRefresh(_ source: String, owner: DobbySessionSnapshot,
                                           receipt: Result<SubscriptionReceipt, Error>,
                                           after: Result<DobbySessionSnapshot, Error>) {
        let uncertain = "Could not confirm the update. Check your profiles before connecting."
        guard case .success(var latest) = after else {
            if case .success(let result) = receipt, result.sequence >= owner.sequence {
                pendingSubscriptionConfirmation = PendingSubscriptionConfirmation(
                    owner: owner, revision: loadRevision, source: source, receipt: result
                )
            } else if case .failure(let failure) = receipt, !definitelyRejected(failure),
                      pendingSubscriptionConfirmation == nil, !owner.sourceURL.utf8.elementsEqual(source.utf8) {
                pendingSubscriptionConfirmation = PendingSubscriptionConfirmation(
                    owner: owner, revision: loadRevision, source: source, receipt: nil
                )
            }
            if snapshot.sameInventory(as: owner) { showSubscriptionNotice(uncertain, failed: true) }
            return
        }
        // While an edited URL is dirty, a poll keeps the previous visible profiles
        // but may already carry the accepted receipt's new sequence.
        let polledWhileEditing = sourceIsDirty && snapshot.sequence == latest.sequence &&
            snapshot.digest == owner.digest && snapshot.sourceURL == owner.sourceURL
        guard latest.sameRefreshOwner(as: owner), latest.sequence >= snapshot.sequence,
              snapshot.sameInventory(as: owner) || snapshot.sameInventory(as: latest) || polledWhileEditing else {
            refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
            return
        }
        if case .failure(let failure) = receipt {
            if latest.sameInventory(as: owner) {
                if owner.sourceURL == source { markSourceAccepted(source) }
                showSubscriptionNotice(subscriptionFailure(failure, saved: owner.configured), failed: true)
                return
            }
            // A rejected command cannot claim a newer inventory belonging to another request.
            if definitelyRejected(failure) {
                refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
                return
            }
        }
        guard latest.configured, latest.sourceURL.utf8.elementsEqual(source.utf8), !latest.digest.isEmpty else {
            refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
            return
        }
        // A missing reply can still follow a successful commit. Reconcile the inventory,
        // but never attribute another operation's change to this request.
        if case .success(let result) = receipt,
           result.sequence != latest.sequence || result.digest != latest.digest {
            refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
            return
        }
        let unchanged = owner.configured && owner.digest == latest.digest
        if unchanged { latest.profiles = owner.profiles }
        pendingSubscriptionConfirmation = nil
        refreshCommitRevision &+= 1
        acceptedSequence = latest.sequence
        snapshot = latest
        rememberInventory(latest)
        markSourceAccepted(source)
        if case .success = receipt {
            showSubscriptionNotice(unchanged ? "Subscription is up to date" : "Subscription updated", failed: false)
        } else {
            showSubscriptionNotice(uncertain, failed: true)
        }
    }

    func reconcileSubscriptionConfirmation(_ value: DobbySessionSnapshot) -> (message: String?, keepNotice: Bool)? {
        guard let pending = pendingSubscriptionConfirmation else { return nil }
        guard pending.revision == loadRevision, pending.owner.sessionID == value.sessionID,
              pending.source.utf8.elementsEqual(subscriptionURL.utf8) else {
            pendingSubscriptionConfirmation = nil
            return nil
        }
        if let receipt = pending.receipt {
            guard value.sequence >= receipt.sequence else { return nil }
        } else {
            guard value.sequence > pending.owner.sequence,
                  !value.sourceURL.utf8.elementsEqual(pending.owner.sourceURL.utf8) else { return nil }
        }
        pendingSubscriptionConfirmation = nil
        guard value.configured, !value.digest.isEmpty,
              value.sourceURL.utf8.elementsEqual(pending.source.utf8) else { return nil }
        if let receipt = pending.receipt {
            guard value.digest == receipt.digest else { return nil }
        } else {
            guard value.sameRefreshOwner(as: pending.owner) else { return nil }
        }
        acceptedSequence = value.sequence
        markSourceAccepted(value.sourceURL)
        let visible = value.allowsSubscriptionRefresh && subscriptionNotice != nil
        let message = pending.owner.configured && pending.owner.digest == value.digest
            ? "Subscription is up to date" : "Subscription updated"
        let notify = value.allowsSubscriptionRefresh && pending.showConfirmedNotice
        return (notify && pending.receipt != nil ? message : nil, visible)
    }

    private func definitelyRejected(_ error: Error) -> Bool {
        guard case DobbyClientError.command(let code, _) = error else { return false }
        return code != "PLATFORM_FAILED" && code != "RESPONSE_UNCONFIRMED"
    }

    func showSubscriptionNotice(_ message: String, failed: Bool) {
        cancelSubscriptionExpiry()
        logEventQueue?.showSubscription(message, failed: failed)
        let dismissal: DobbyNoticeDismissal = failed ? .manual : .success
        if let id = subscriptionNotice?.id, let delay = dismissal.delayNanoseconds {
            subscriptionExpiry = noticeScheduler.schedule(afterNanoseconds: delay) { [weak self] in
                guard let self, self.subscriptionNotice?.id == id else { return }
                self.clearSubscriptionNotice()
            }
        }
        recordDiagnostic(message, event: "subscription.refresh", level: failed ? "ERROR" : "INFO")
    }

    // Only fixed, address-free text reaches the notice and diagnostic record.
    private func subscriptionFailure(_ failure: Error, saved: Bool) -> String {
        guard case let DobbyClientError.command(code, message) = failure else {
            return "Could not confirm the update. Check your profiles before connecting."
        }
        let timeout = "The server took too long to respond. Try again."
        let hint = message.lowercased()
        let reason: String
        switch code {
        case "CONFLICT": return "The session changed. Try again."
        case "TIMEOUT", "DEADLINE_EXCEEDED": return timeout
        case "CANCELED" where message == timeout: return timeout
        case "MALFORMED_CONFIG", "INVALID_CONFIG", "INVALID_CONFIGURATION", "PARSE_FAILED":
            reason = "Invalid subscription."
        case "INVALID_ARGUMENT":
            reason = "Could not update the subscription."
        case "PLATFORM_FAILED", "SAVE_FAILED", "PERSIST_FAILED":
            reason = "Could not save the subscription."
        default:
            if hint.contains("timeout") || hint.contains("timed out") || hint.contains("deadline exceeded") {
                return timeout
            } else if hint.contains("offline") || hint.contains("network is unreachable") || hint.contains("no internet") {
                reason = "No internet connection."
            } else if hint.contains("http status") || hint.contains("http 4") || hint.contains("http 5") {
                reason = "The subscription server rejected the request."
            } else if hint.contains("certificate") || hint.contains("tls") {
                reason = "Could not verify the server."
            } else if hint.contains("too large") || hint.contains("exceeds") {
                reason = "The subscription is too large."
            } else if code == "NO_NETWORK" || code == "FETCH_FAILED" || code == "UNAVAILABLE" {
                reason = "Could not reach the subscription server."
            } else {
                reason = "Could not update the subscription."
            }
        }
        return reason + (saved ? " Saved profiles are still available." : " Try again.")
    }
}

private struct ConfigurationReceipt: Decodable { let sequence: Int64 }
