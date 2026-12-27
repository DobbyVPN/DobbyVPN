import Foundation
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#else
import IOSIntegration
#endif

struct DobbyInventoryReadinessObservation: Equatable {
    let sessionID: String
    let sequence: Int64
    let digest: String
    let acceptedSequence: Int64
    let loadErrorSet: Bool
    let failedSequence: Int64?
    let failedSessionCurrent: Bool
    let inventoryReady: Bool
    let reason: String
}

extension DobbySessionViewModel {
    public var inventoryReady: Bool {
        inventoryReadinessReason == "ready"
    }

    var inventoryReadinessReason: String {
        if !snapshot.configured { return "not_configured" }
        if snapshot.sequence < acceptedSequence { return "before_accepted_sequence" }
        if loading || pendingSubscriptionAttempt != nil { return "loading" }
        if sourceIsDirty && !hasCurrentSourceRejection { return "dirty_source" }
        if !(loadError.isEmpty || snapshot.sourceURL == sourceText || hasCurrentSourceRejection) {
            return "load_error_source_mismatch"
        }
        return "ready"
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

    public var displayedInventory: DobbySavedInventory? {
        if snapshot.configured {
            return DobbySavedInventory(sourceURL: snapshot.sourceURL, digest: snapshot.digest,
                                       profiles: snapshot.profiles, acceptedAt: snapshot.offlineAcceptedAt)
        }
        return client is DobbyVPNSetupProviding ? savedInventory : nil
    }

    var inventoryIsOffline: Bool { networkAvailable == false || providerOffline }

    var savedProfilesInventory: DobbySavedInventory? {
        guard let inventory = displayedInventory, !inventory.profiles.isEmpty,
              sourceText.trimmingCharacters(in: .whitespacesAndNewlines) == inventory.sourceURL else { return nil }
        if snapshot.configured && inventory.acceptedAt.isEmpty { return nil }
        let visible = snapshot.configured ? snapshot.savedProfilesVisible : savedProfilesUse?.visible == true
        guard visible else { return nil }
        return inventory
    }

    func savedProfilesDate(for inventory: DobbySavedInventory) async -> Date? {
        var timestamp = inventory.acceptedAt
        if timestamp.isEmpty, let provider = client as? DobbySavedInventoryProviding {
            // A live inventory remembered before the provider went away has no offline timestamp.
            // Read only the accepted record for the same source and inventory.
            let stored = await Task.detached { try? provider.readSavedInventory() }.value
            if let stored, stored.sourceURL == inventory.sourceURL, stored.digest == inventory.digest {
                timestamp = stored.acceptedAt
            }
        }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions.insert(.withFractionalSeconds)
        if let date = formatter.date(from: timestamp) { return date }
        formatter.formatOptions.remove(.withFractionalSeconds)
        return formatter.date(from: timestamp)
    }

    public var inventoryNotice: String {
        guard client is DobbyVPNSetupProviding else { return "" }
        if pendingSavedSelection != nil && inventoryIsOffline { return "Waiting for network" }
        if let inventory = displayedInventory, !inventory.profiles.isEmpty {
            if inventoryIsOffline { return NSLocalizedString("No network", comment: "Subscription network status") }
            if snapshot.configured { return "" }
            if networkAvailable == nil && client is DobbySavedInventoryProviding {
                return NSLocalizedString("Checking network", comment: "Subscription network status")
            }
            return NSLocalizedString("Reconnecting to the VPN service", comment: "Subscription service status")
        }
        if inventoryIsOffline && !(displayedInventory?.sourceURL ?? sourceText).isEmpty {
            return "No network — saved subscription will load when online"
        }
        if !savedInventoryError.isEmpty { return "Saved profiles couldn't be read" }
        return showsEmptyInventory ? "" : "Loading saved subscription…"
    }

    var showsEmptyInventory: Bool {
        guard client is DobbyVPNSetupProviding else { return true }
        if snapshot.configured && snapshot.profiles.isEmpty { return true }
        return !savedInventoryLoading && savedInventoryError.isEmpty &&
            (hasLiveSnapshot || savedInventoryRead) && displayedInventory == nil &&
            sourceText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    func bootstrapSavedInventory(_ saved: DobbySavedInventoryProviding) {
        savedInventoryLoading = true
        networkAvailable = saved.networkAvailable
        saved.setNetworkAvailabilityHandler { [weak self] in
            Task { @MainActor [weak self] in self?.networkAvailabilityChanged() }
        }
        let revision = loadRevision
        worker.async { [weak self, saved] in
            let result = Result { try saved.readSavedInventory() }
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.savedInventoryLoading = false
                self.savedInventoryRead = true
                if self.loadRevision == revision && !self.sourceIsDirty && !self.snapshot.configured {
                    switch result {
                    case let .success(inventory):
                        self.savedInventory = inventory
                        if let inventory { self.markSourceAccepted(inventory.sourceURL) }
                    case let .failure(failure):
                        self.savedInventoryError = failure.localizedDescription
                        self.setError(failure.localizedDescription, origin: .other)
                    }
                }
                self.recordInventoryState()
                self.networkAvailabilityChanged()
            }
        }
    }

    private func networkAvailabilityChanged() {
        guard let saved = client as? DobbySavedInventoryProviding else { return }
        let previous = networkAvailable
        networkAvailable = saved.networkAvailable
        if networkAvailable == true {
            // Path callbacks read the latest value and may coalesce a brief loss.
            onlinePathRevision &+= 1
            providerOffline = false
            if previous != true { restoredLoad = "" }
        }
        recordInventoryState()
        guard !savedInventoryLoading else { return }
        if networkAvailable != nil && (!providerOffline || networkAvailable == true) {
            if snapshotInFlight { snapshotRefreshPending = true }
            else { refreshSnapshot() }
        }
    }

    private func hasNewerOnlinePath(than revision: UInt64) -> Bool {
        networkAvailable == true && onlinePathRevision != revision &&
            (client as? DobbySavedInventoryProviding)?.networkAvailable == true
    }

    func rememberInventory(_ value: DobbySessionSnapshot) {
        guard client is DobbyVPNSetupProviding, value.configured else { return }
        savedInventory = DobbySavedInventory(sourceURL: value.sourceURL, digest: value.digest,
                                            profiles: value.profiles, acceptedAt: value.offlineAcceptedAt)
    }

    func recordInventoryState() {
        guard client is DobbyVPNSetupProviding else { return }
        let count = displayedInventory?.profiles.count ?? 0
        let reason: String
        if !savedInventoryError.isEmpty { reason = "saved_read_failed" }
        else if count > 0 { reason = snapshot.configured ? "saved_profiles" : "provider_unavailable" }
        else if snapshot.configured { reason = "subscription_empty" }
        else { reason = showsEmptyInventory ? "no_saved_link" : "provider_unavailable" }
        let path = networkAvailable.map { $0 ? "online" : "offline" } ?? "unknown"
        let identity = "\(reason)|\(count)|\(path)"
        guard identity != inventoryLogIdentity else { return }
        inventoryLogIdentity = identity
        recordDiagnostic("reason=\(reason) profiles=\(count) physical_path=\(path)",
                         event: "subscription.inventory", level: "INFO")
    }

    func recordInventoryReadiness() {
        let reason = inventoryReadinessReason
        let failure = sourceLoadFailure
        let observation = DobbyInventoryReadinessObservation(
            sessionID: snapshot.sessionID,
            sequence: snapshot.sequence,
            digest: snapshot.digest,
            acceptedSequence: acceptedSequence,
            loadErrorSet: !loadError.isEmpty,
            failedSequence: failure?.sequence,
            failedSessionCurrent: failure.map { $0.sessionID == snapshot.sessionID } ?? false,
            inventoryReady: reason == "ready",
            reason: reason
        )
        guard observation != lastInventoryReadinessObservation else { return }
        lastInventoryReadinessObservation = observation
        let failedSequence = observation.failedSequence.map { String($0) } ?? "none"
        recordDiagnostic(
            "snapshot_sequence=\(observation.sequence) snapshot_digest=\(observation.digest) " +
                "accepted_sequence=\(observation.acceptedSequence) load_error_set=\(observation.loadErrorSet) " +
                "failed_sequence=\(failedSequence) failed_session_current=\(observation.failedSessionCurrent) " +
                "inventory_ready=\(observation.inventoryReady) reason=\(observation.reason)",
            event: "subscription.inventory-readiness", level: "INFO"
        )
    }

    var canUseSavedSelection: Bool {
        guard client is DobbyVPNSetupProviding, !busy, !sourceBlocksInventory,
              snapshot.sessionID.isEmpty || !snapshot.configured || inventoryIsOffline,
              snapshot.state != "STOPPING",
              !networkCanBeStopped, let inventory = displayedInventory,
              !inventory.sourceURL.isEmpty, (inventory.sourceURL == sourceText || hasCurrentSourceRejection),
              !inventory.digest.isEmpty, !inventory.profiles.isEmpty else { return false }
        return true
    }

    struct PendingSavedSelection {
        let source: String
        let digest: String
        let index: Int?
        let revision: UInt64
        let preparation: SavedConnectPreparation?
    }

    final class SavedConnectPreparation: @unchecked Sendable {
        private enum State { case queued, running, waitingForSetup, prepared, canceled }
        private let lock = NSLock()
        private var state = State.queued
        private var launchCommitted = false
        let request: DobbySavedConnectSnapshot

        init(request: @escaping DobbySavedConnectSnapshot) { self.request = request }

        var isCurrent: Bool { lock.withLock { state != .canceled } }
        var isPrepared: Bool { lock.withLock { state == .prepared } }
        var isWaitingForSetup: Bool { lock.withLock { state == .waitingForSetup } }
        var hasCommittedNativeLaunch: Bool { lock.withLock { launchCommitted } }

        func begin() -> Bool {
            lock.withLock {
                guard state == .queued else { return false }
                state = .running
                return true
            }
        }

        func commitNativeLaunch() -> Bool {
            lock.withLock {
                // Commit and Cancel are ordered by the same token lock.
                guard state == .running, !launchCommitted else { return false }
                launchCommitted = true
                return true
            }
        }

        func prepared() { lock.withLock { if state != .canceled { state = .prepared } } }

        func waitForNetwork() {
            lock.withLock {
                if state == .running { state = .queued }
            }
        }

        func waitForSetup() { lock.withLock { if state == .running { state = .waitingForSetup } } }
        func cancel() { lock.withLock { state = .canceled } }
    }

    func cancelSavedSelection() {
        selectionRevision &+= 1
        pendingSavedSelection?.preparation?.cancel()
        pendingSavedSelection = nil
    }

    private func resumeSavedSelection() {
        guard let pending = pendingSavedSelection, pending.revision == selectionRevision,
              pending.preparation?.isPrepared != false,
              !inventoryIsOffline, !busy, !loading, !sourceIsDirty,
              snapshot.configured, !snapshot.serviceRestorePending, !snapshot.sessionID.isEmpty else { return }
        guard snapshot.sourceURL == pending.source else {
            cancelSavedSelection()
            return
        }
        if let index = pending.index,
           snapshot.digest != pending.digest || !snapshot.profiles.contains(where: { $0.index == index }) {
            cancelSavedSelection()
            setError("Saved profiles changed. Choose a profile again.", origin: .other)
            return
        }
        cancelSavedSelection()
        if snapshot.state != "STOPPING" && networkCanBeStopped && isStopTarget(pending.index) { return }
        performCommand(index: pending.index, stopping: false)
    }

    public func refreshSnapshot() {
        refreshSnapshot(retryingVPNSetup: false)
    }

    func refreshSnapshot(retryingVPNSetup: Bool, subscriptionRefresh: Bool = false) {
        if savedInventoryLoading { return }
        if !retryingVPNSetup, client is DobbySavedInventoryProviding, snapshot.sessionID.isEmpty,
           networkAvailable == nil || networkAvailable == false && providerOffline { return }
        guard !snapshotInFlight else { return }
        snapshotInFlight = true
        let selection = subscriptionRefresh ? nil : pendingSavedSelection
        let recoveringSetup = selection?.preparation?.isWaitingForSetup == true
        let preparation: SavedConnectPreparation?
        if !retryingVPNSetup, !inventoryIsOffline, let candidate = selection?.preparation, candidate.begin() {
            preparation = candidate
        } else {
            preparation = nil
        }
        if retryingVPNSetup { updateVPNSetup { $0.retryRunning = true } }
        let currentID = snapshot.sessionID
        let observedCommit = refreshCommitRevision
        let observedOnlinePath = onlinePathRevision
        let recoveringFromSnapshotFailure = currentID.isEmpty && snapshotFailureMessage != nil
        let client = client
        worker.async { [weak self, client] in
            let observer = client as? DobbyDisconnectObserving
            let ticket = observer?.beginSnapshotObservation()
            let decoded: Result<(DobbySessionSnapshot, reattached: Bool), Error>
            if let preparation {
                decoded = Result {
                    let response = preparation.request({ preparation.isCurrent }, { preparation.hasCommittedNativeLaunch },
                                                       { preparation.commitNativeLaunch() })
                    return (try DobbyResponse.result(from: response, as: DobbySessionSnapshot.self), false)
                }
            } else {
                decoded = readSnapshot(client: client, sessionID: currentID, retryingVPNSetup: retryingVPNSetup,
                                       subscriptionRefresh: subscriptionRefresh)
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.snapshotInFlight = false
                defer {
                    self.recordInventoryState()
                    if self.snapshotRefreshPending {
                        self.snapshotRefreshPending = false
                        self.refreshSnapshot()
                    }
                }
                guard observedCommit == self.refreshCommitRevision else {
                    if preparation?.isCurrent == true { self.cancelSavedSelection() }
                    return
                }
                if subscriptionRefresh, case .failure = decoded { return }
                if let preparation, !preparation.isCurrent { return }
                let retryPending = self.updateVPNSetup { $0.finishSnapshot(retrying: retryingVPNSetup) }
                self.disconnectFailure = observer?.disconnectFailure ?? ""
                switch decoded {
                case let .success((value, reattached)):
                    guard self.applySessionSnapshot(value, reattached: reattached,
                                                    recovering: recoveringFromSnapshotFailure,
                                                    subscriptionRefresh: subscriptionRefresh,
                                                    observer: observer, ticket: ticket) else { return }
                    if !subscriptionRefresh {
                        self.settleSavedPreparation(selection, live: value, preparedByRequest: preparation != nil || retryingVPNSetup,
                                                    recoveringSetup: recoveringSetup)
                        self.resumeSavedSelection()
                    }
                    self.checkPendingSubscriptionAttempt()
                case let .failure(failure):
                    if preparation == nil, !retryingVPNSetup,
                       case DobbyClientError.command(code: "PASSIVE_START_SUPPRESSED", message: _) = failure {
                        self.passiveSnapshotSuppressed = true
                        self.clearLiveSnapshot()
                        self.clearSnapshotFailure()
                        self.reconcileSourceReceipt(nil)
                        self.loadNext()
                        break
                    }
                    var showSetup = false
                    if case DobbyClientError.command(code: "NO_NETWORK", message: _) = failure {
                        preparation?.waitForNetwork()
                        if self.hasNewerOnlinePath(than: observedOnlinePath) {
                            // The newer callback already queued a refresh. Preserve its online state.
                            break
                        }
                    } else if let preparation {
                        switch DobbyVPNSetupFlow.report(failure, client: client) {
                        case .failed: preparation.waitForSetup()
                        case .notSetUp:
                            self.cancelSavedSelection()
                            showSetup = true
                        case nil: self.cancelSavedSelection()
                        }
                    }
                    self.observeSnapshotFailure(failure)
                    if showSetup { self.requestVPNSetup() }
                    self.reconcileSourceReceipt(nil)
                }
                self.pruneClosedFailures()
                self.recordInventoryReadiness()
                if !subscriptionRefresh, retryPending, case .failure = decoded {
                    self.refreshSnapshot(retryingVPNSetup: true)
                }
            }
        }
    }

    private func settleSavedPreparation(_ selection: PendingSavedSelection?, live: DobbySessionSnapshot,
                                        preparedByRequest: Bool, recoveringSetup: Bool) {
        guard let selection, let preparation = selection.preparation, preparation.isCurrent,
              pendingSavedSelection?.revision == selection.revision else { return }
        if recoveringSetup {
            guard live.configured, !live.serviceRestorePending, !live.sessionID.isEmpty else { return }
            guard live.sourceURL == selection.source, live.digest == selection.digest else {
                cancelSavedSelection()
                setError("Saved profiles changed. Choose a profile again.", origin: .other)
                return
            }
        }
        if preparedByRequest || recoveringSetup { preparation.prepared() }
    }

    private func applySessionSnapshot(_ value: DobbySessionSnapshot, reattached: Bool, recovering: Bool,
                                      subscriptionRefresh: Bool, observer: DobbyDisconnectObserving?,
                                      ticket: UInt64?) -> Bool {
        if value.sessionID == self.snapshot.sessionID && value.sequence < max(self.snapshot.sequence, self.acceptedSequence) {
            return false
        }
        self.updateVPNSetup { $0.ready() }
        self.hasLiveSnapshot = true
        self.providerOffline = false
        self.passiveSnapshotSuppressed = false
        if let observer, let ticket {
            observer.observedSnapshot(value, ticket: ticket)
            self.disconnectFailure = observer.disconnectFailure
        }
        let sameSession = value.sessionID == self.snapshot.sessionID
        let inventoryChanged = value.configured != self.snapshot.configured ||
            value.digest != self.snapshot.digest || value.sourceURL != self.snapshot.sourceURL
        // A manual read-back can finish after another edit. Its snapshot must
        // not replace the profiles shown for that editor revision.
        let preserveManualInventory = pendingSourceReceipt == nil && (manualSubscriptionOwnsEditor || subscriptionRefresh)
        let adoptExternalInventory = !preserveManualInventory && sourceLoadFailureIsSuperseded(by: value)
        if value.serviceRestorePending && (!sameSession || !self.snapshot.serviceRestorePending) {
            self.recordDiagnostic(
                "Waiting for the service to restore its saved VPN session. session_id=\(value.sessionID)",
                event: "subscription.restore-pending", level: "INFO"
            )
        }
        // A new backend inventory invalidates the rejection even while
        // manual read-back keeps the previous profiles on screen.
        let preserveSourceFeedback = preserveManualInventory && !(manualSubscriptionOwnsEditor && hasCurrentSourceRejection)
        if !sameSession || (inventoryChanged && !preserveSourceFeedback) {
            clearSourceFeedback(preservingExplicitFailure: true)
        }
        if !sameSession {
            self.acceptedSequence = 0
            self.clearError(from: .sourceSnapshot)
        }
        applyDisplayedInventory(value, sameSession: sameSession, preserveManualInventory: preserveManualInventory)
        reconcileSourceReceipt(value)
        if adoptExternalInventory {
            acceptedSequence = value.sequence
            markSourceAccepted(value.sourceURL)
        }
        if let failure = value.lastFailure {
            let details = "\(failure.message) (\(failure.code))"
            if self.lastFailure != details { self.recordError(details) }
            self.lastFailure = details
        }
        if value.lastFailure == nil { self.lastFailure = "" }
        applySnapshotSource(value, subscriptionRefresh: subscriptionRefresh)
        if !preserveManualInventory { recoverSourceFeedbackAfterAdoption() }
        self.loadNext()
        if reattached || recovering { self.clearSnapshotFailure() }
        self.observeSourceError(value.sourceError, sessionID: value.sessionID)
        return true
    }

    private func applyDisplayedInventory(_ value: DobbySessionSnapshot, sameSession: Bool, preserveManualInventory: Bool) {
        let confirmation = self.reconcileSubscriptionConfirmation(value)
        if confirmation?.keepNotice != true, !self.keepsSubscriptionPreflightNotice(for: value),
           (!sameSession || value.sourceURL != self.snapshot.sourceURL || value.digest != self.snapshot.digest) {
            self.clearSubscriptionNotice()
        }
        var displayedValue = value
        let previous = liveSubscriptionInventory ?? snapshot
        if sameSession && !previous.inferredSavedProfilesNotice && previous.sequence == value.sequence &&
            previous.sourceURL == value.sourceURL && previous.digest == value.digest &&
            previous.offlineAcceptedAt == value.offlineAcceptedAt && !value.offlineAcceptedAt.isEmpty {
            displayedValue.savedProfilesVisible = displayedValue.savedProfilesVisible || previous.savedProfilesVisible
        }
        if sameSession && sourceIsDirty && preserveManualInventory {
            liveSubscriptionInventory = displayedValue
            displayedValue.configured = self.snapshot.configured
            displayedValue.sourceURL = self.snapshot.sourceURL
            if value.sourceURL != self.snapshot.sourceURL || value.digest != self.snapshot.digest {
                displayedValue.offlineAcceptedAt = self.snapshot.offlineAcceptedAt
                displayedValue.savedProfilesVisible = false
            }
            displayedValue.digest = self.snapshot.digest
            displayedValue.profiles = self.snapshot.profiles
        } else {
            liveSubscriptionInventory = nil
        }
        self.snapshot = displayedValue
        self.rememberInventory(displayedValue)
        if let message = confirmation?.message { self.showSubscriptionNotice(message, failed: false) }
    }

    private func applySnapshotSource(_ value: DobbySessionSnapshot, subscriptionRefresh: Bool) {
        if !self.sourceIsDirty {
            if !value.sourceURL.isEmpty {
                self.acceptedSource = value.sourceURL
                self.sourceText = value.sourceURL
            } else if !value.configured {
                self.acceptedSource = ""
                self.sourceText = ""
                if !value.serviceRestorePending && self.pendingLoad == nil {
                    self.savedInventory = nil
                    self.cancelSavedSelection()
                }
            }
        }
        let restoreKey = value.sessionID + "|" + self.sourceText
        if !subscriptionRefresh && !value.configured && !value.serviceRestorePending && !self.sourceIsDirty &&
            !self.sourceText.isEmpty && self.restoredLoad != restoreKey {
            self.restoredLoad = restoreKey
            self.scheduleSourceLoad(self.sourceText, immediate: true, automaticOwner: value.sessionID)
        }
    }
}

extension DobbySessionViewModel {
    public func sourceChanged(_ value: String, immediate: Bool = false) {
        scheduleSourceLoad(value, immediate: immediate, automaticOwner: nil)
    }

    func cancelPreparedSourceLoad() {
        guard let sourceLoadPreparation else { return }
        sourceLoadPreparation.cancel()
        self.sourceLoadPreparation = nil
        loadRevision += 1
        pendingLoad = nil
        debounce?.cancel()
        debounce = nil
    }

    func scheduleSourceLoad(_ value: String, immediate: Bool, automaticOwner: String?) {
        if !immediate && value == sourceText { return }
        if refreshingSubscription && value == sourceText { return }
        cancelEditedSubscriptionIfChangingSource(to: value)
        pendingSubscriptionAttempt = nil
        clearSubscriptionNotice()
        if automaticOwner == nil { cancelSavedSelection() }
        sourceText = value
        sourceIsDirty = true
        if automaticOwner == nil {
            if !importError.isEmpty && error == importError { setError("", origin: .other) }
            importError = ""
            clearError(from: .pasteValidation)
        }
        clearSourceFeedback()
        // Typing only forgets the closed failures it cleared; persistent ones stay dismissed.
        pruneClosedFailures()
        loadRevision += 1
        let revision = loadRevision
        pendingLoad = nil
        pendingSourceReceipt = nil
        sourceLoadPreparation?.cancel()
        sourceLoadPreparation = nil
        debounce?.cancel()
        debounce = nil
        let source = value.trimmingCharacters(in: .whitespacesAndNewlines)
        let typed = !immediate && automaticOwner == nil
        guard !source.isEmpty else { return }
        let valid = validSubscription(source)
        guard valid || typed else { return }
        if valid, automaticOwner == nil, sourceIsDirty, let client = client as? DobbySavedConnectPreparing {
            sourceLoadPreparation = SourceLoadPreparation(request: client.savedConnectSnapshotRequest(),
                                                         requiresRunningProvider: passiveSnapshotSuppressed)
        }
        let settle: @MainActor () -> Void = { [weak self] in
            guard let self, self.loadRevision == revision else { return }
            self.debounce = nil
            guard valid else {
                self.rejectSource("Paste an HTTPS subscription URL with a host", inline: true)
                return
            }
            self.pendingLoad = (source, automaticOwner, typed)
            // A subscription entered before setup is the user action that starts it.
            self.requestVPNSetup()
            self.loadNext()
        }
        if immediate {
            settle()
        } else {
            debounce = debounceScheduler.schedule(afterNanoseconds: 400_000_000, action: settle)
        }
    }

    func loadNext() {
        guard !loadInFlight, let (source, automaticOwner, typed) = pendingLoad else { return }
        let preparation = automaticOwner == nil ? sourceLoadPreparation : nil
        let needsPreparation = snapshot.sessionID.isEmpty
        guard !needsPreparation ||
            (passiveSnapshotSuppressed && !inventoryIsOffline && !vpnSetup.notSetUp && preparation != nil) else { return }
        pendingLoad = nil
        loadInFlight = true
        loading = true
        let revision = loadRevision
        let ownerSessionID = snapshot.sessionID
        let observedOnlinePath = onlinePathRevision
        let client = client
        loadWorker.async { [weak self, client] in
            var configuredSessionID = ownerSessionID
            var dispatchedFailureOwner: DobbySourceLoadFailure?
            var usedPreparation = needsPreparation
            let result = Result { () -> Int64? in
                guard preparation?.isCurrent != false else { return nil }
                let current = try readSourcePreflight(client, preparation: preparation, usedPreparation: &usedPreparation)
                configuredSessionID = current.sessionID
                if let automaticOwner, current.sessionID != automaticOwner || current.serviceRestorePending || current.configured {
                    // Recheck the live owner before loading its saved source. Configure supersedes its restore.
                    return nil
                }
                let scoped = usedPreparation || preparation?.requiresRunningProvider == true
                if scoped {
                    guard !current.sessionID.isEmpty, !current.vpnActive, !current.recovering, !current.serviceRestorePending else {
                        throw DobbyClientError.command(code: "CONFLICT",
                                                       message: "The service session changed. Retry the subscription link.")
                    }
                    guard preparation?.commitConfigure() == true else { return nil }
                } else if preparation?.isCurrent == false {
                    return nil
                }
                dispatchedFailureOwner = DobbySourceLoadFailure(revision: revision, snapshot: current)
                let parameters: [String: Any] = [
                    "session_id": current.sessionID, "expected_sequence": current.sequence, "source": source,
                ]
                let response: String
                if scoped {
                    response = client.callForSubscriptionRefresh("Configure", parameters: parameters)
                } else if let preparation, let client = client as? DobbySourceConfigureClient {
                    response = client.configureSource(parameters, admission: preparation)
                } else {
                    response = client.call("Configure", parameters: parameters)
                }
                return try DobbyResponse.result(from: response, as: ConfigurationReceipt.self).sequence
            }
            let owner = (ownerSessionID, configuredSessionID, dispatchedFailureOwner)
            let preparedSource = usedPreparation
            Task { @MainActor [weak self] in
                self?.finishSourceLoad(result, load: (source, automaticOwner, typed), revision: revision,
                                       owner: owner, preflight: (preparedSource, observedOnlinePath))
            }
        }
    }

    private func finishSourceLoad(
        _ result: Result<Int64?, Error>, load: (source: String, automaticOwner: String?, typed: Bool),
        revision: Int, owner: (original: String, completed: String, failure: DobbySourceLoadFailure?),
        preflight: (prepared: Bool, onlineRevision: UInt64)
    ) {
        let (source, automaticOwner, typed) = load
        let (ownerSessionID, completedSessionID, completedFailureOwner) = owner
        self.loadInFlight = false
        self.loading = false
        // Preflight identifies the only session allowed to accept this receipt.
        if revision == self.loadRevision, preflight.prepared, completedFailureOwner == nil, case let .failure(failure) = result,
           self.isOfflineSnapshotFailure(failure) || DobbyVPNSetupFlow.report(failure, client: client) != nil {
            self.pendingLoad = (source, automaticOwner, typed)
            if !self.isOfflineSnapshotFailure(failure) || !self.hasNewerOnlinePath(than: preflight.onlineRevision) {
                self.observeSnapshotFailure(failure)
            }
        } else if revision == self.loadRevision && completedSessionID == self.snapshot.sessionID {
            switch result {
            case let .success(sequence?):
                self.acceptedSequence = sequence
                self.pendingSourceReceipt = DobbySourceReceipt(
                    revision: revision, sessionID: completedSessionID, source: source, sequence: sequence, typed: typed)
            case .success(nil):
                self.sourceIsDirty = false
            case let .failure(failure) where automaticOwner != nil && self.isOfflineSnapshotFailure(failure):
                self.sourceIsDirty = false
                if self.pendingLoad == nil { self.pendingLoad = (source, automaticOwner, typed) }
                self.observeSnapshotFailure(failure)
            case let .failure(failure) where DobbyVPNSetupFlow.report(failure, client: client) != nil:
                // The VPN profile is gone; keep the subscription until setup succeeds.
                if self.pendingLoad == nil { self.pendingLoad = (source, automaticOwner, typed) }
            case let .failure(failure):
                if automaticOwner != nil { self.sourceIsDirty = false }
                let accepted = self.snapshot.sourceURL
                let sameSource = self.snapshot.configured && !accepted.isEmpty && accepted == source
                if sameSource { self.sourceIsDirty = false }
                let owner = self.snapshot.configured && !sameSource && !accepted.isEmpty
                    ? " Showing profiles from the previously accepted subscription." : ""
                let detail = DobbyDiagnosticRedaction.redact(failure.localizedDescription)
                self.rejectSource("Could not load the subscription link: \(detail).\(owner)",
                                  inline: typed, owner: completedFailureOwner)
                if self.sourceLoadFailureIsSuperseded(by: self.snapshot) {
                    self.acceptedSequence = self.snapshot.sequence
                    self.markSourceAccepted(self.snapshot.sourceURL)
                    self.pruneClosedFailures()
                }
            }
        } else if revision == self.loadRevision {
            switch result {
            case let .failure(failure) where automaticOwner != nil && self.isOfflineSnapshotFailure(failure):
                self.sourceIsDirty = false
                self.pendingLoad = (source, automaticOwner, typed)
                self.observeSnapshotFailure(failure)
            case let .failure(failure) where DobbyVPNSetupFlow.report(failure, client: client) != nil:
                self.pendingLoad = (source, automaticOwner, typed)
            case let .success(sequence?) where automaticOwner == nil &&
                (self.snapshot.sessionID.isEmpty || self.snapshot.sessionID == ownerSessionID):
                self.pendingSourceReceipt = DobbySourceReceipt(
                    revision: revision, sessionID: completedSessionID, source: source, sequence: sequence, typed: typed)
            case .success(nil):
                self.sourceIsDirty = false
            case .success where automaticOwner != nil:
                self.sourceIsDirty = false
            default:
                self.interruptSourceLoad(typed: typed)
            }
        }
        if revision == self.loadRevision && self.pendingLoad == nil {
            self.sourceLoadPreparation = nil
        }
        self.recoverSourceFeedbackAfterAdoption()
        self.recordInventoryReadiness()
        if self.snapshotInFlight {
            self.snapshotRefreshPending = true
        } else {
            self.refreshSnapshot()
        }
        self.loadNext()
    }

    private func isOfflineSnapshotFailure(_ failure: Error) -> Bool {
        guard client is DobbyVPNSetupProviding,
              case DobbyClientError.command(code: "NO_NETWORK", message: _) = failure else { return false }
        return true
    }

    func clearLiveSnapshot() {
        rememberInventory(snapshot)
        liveSubscriptionInventory = nil
        snapshot = .empty
    }

    func observeSnapshotFailure(_ failure: Error) {
        clearLiveSnapshot()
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

    var hasCurrentSourceRejection: Bool {
        guard let rejection = sourceRejection else { return false }
        return rejection.revision == loadRevision && rejection.sessionID == snapshot.sessionID &&
            rejection.inventoryDigest == (displayedInventory?.digest ?? "")
    }

    var sourceBlocksInventory: Bool {
        loading || pendingSubscriptionAttempt != nil || (sourceIsDirty && !hasCurrentSourceRejection)
    }

    func clearSourceFeedback(preservingExplicitFailure: Bool = false) {
        feedbackRecovery?.cancel()
        feedbackRecovery = nil
        if !preservingExplicitFailure || loadErrorInline {
            loadError = ""
            loadErrorInline = false
        }
        if !preservingExplicitFailure {
            sourceLoadFailure = nil
        }
        sourceRejection = nil
    }

    func recoverSourceFeedbackAfterAdoption() {
        guard sourceIsDirty, !hasCurrentSourceRejection, !snapshot.sessionID.isEmpty, !loadInFlight,
              pendingLoad == nil, pendingSourceReceipt == nil, debounce == nil, feedbackRecovery == nil,
              !sourceText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return }
        let revision = loadRevision
        let sessionID = snapshot.sessionID
        let inventoryDigest = displayedInventory?.digest ?? ""
        feedbackRecovery = debounceScheduler.schedule(afterNanoseconds: 400_000_000) { [weak self] in
            guard let self, self.loadRevision == revision, self.snapshot.sessionID == sessionID,
                  (self.displayedInventory?.digest ?? "") == inventoryDigest else { return }
            self.feedbackRecovery = nil
            guard self.sourceIsDirty, !self.loadInFlight, self.pendingLoad == nil else { return }
            if !self.loadError.isEmpty && !self.loadErrorInline {
                self.sourceRejection = (revision, sessionID, self.displayedInventory?.digest ?? "")
                return
            }
            let source = self.sourceText.trimmingCharacters(in: .whitespacesAndNewlines)
            self.rejectSource(validSubscription(source)
                ? "The service session changed. Retry the subscription link."
                : "Paste an HTTPS subscription URL with a host", inline: true,
                owner: self.sourceLoadFailure)
        }
    }

    func interruptSourceLoad(typed: Bool) {
        loadErrorInline = typed
        loadError = "Subscription loading was interrupted because the service session changed. Retry the subscription link."
        sourceRejection = nil
        sourceLoadFailure = nil
    }

    func sourceLoadFailureIsSuperseded(by value: DobbySessionSnapshot) -> Bool {
        guard let owner = sourceLoadFailure,
              owner.revision == loadRevision,
              value.sessionID == owner.sessionID, value.configured, value.sequence > owner.sequence,
              value.configured != owner.configured || value.sourceURL != owner.sourceURL || value.digest != owner.digest,
              !loading, !loadInFlight,
              pendingLoad == nil, pendingSourceReceipt == nil, debounce == nil else { return false }
        return true
    }

    func reconcileSourceReceipt(_ value: DobbySessionSnapshot?) {
        guard let receipt = pendingSourceReceipt else { return }
        guard receipt.revision == loadRevision else {
            pendingSourceReceipt = nil
            return
        }
        guard let value else {
            interruptSourceLoad(typed: receipt.typed)
            return
        }
        if value.sessionID == receipt.sessionID, value.sequence < receipt.sequence { return }
        pendingSourceReceipt = nil
        if value.sessionID == receipt.sessionID, value.sequence >= receipt.sequence,
           value.configured, value.sourceURL == receipt.source {
            acceptedSequence = receipt.sequence
            markSourceAccepted(receipt.source)
        } else {
            interruptSourceLoad(typed: receipt.typed)
        }
    }

    func recordSourceRejection() {
        sourceRejection = (loadRevision, snapshot.sessionID, displayedInventory?.digest ?? "")
    }

    func rejectSource(_ message: String, inline: Bool, owner: DobbySourceLoadFailure? = nil) {
        loadErrorInline = inline
        loadError = message
        recordSourceRejection()
        sourceLoadFailure = owner
        recordError(message)
    }
}

private struct ConfigurationReceipt: Decodable { let sequence: Int64 }

final class SourceLoadPreparation: DobbySourceConfigureAdmission, @unchecked Sendable {
    let requiresRunningProvider: Bool
    private let request: DobbySavedConnectSnapshot
    private let lock = NSLock()
    private var canceled = false
    private var launchCommitted = false
    private var configureCommitted = false

    init(request: @escaping DobbySavedConnectSnapshot, requiresRunningProvider: Bool) {
        self.request = request
        self.requiresRunningProvider = requiresRunningProvider
    }

    var isCurrent: Bool { lock.withLock { !canceled } }

    func cancel() { lock.withLock { canceled = true } }

    func snapshot() throws -> DobbySessionSnapshot {
        let response = request({ self.isCurrent }, { self.lock.withLock { self.launchCommitted } },
                               { self.commitNativeLaunch() })
        return try DobbyResponse.result(from: response, as: DobbySessionSnapshot.self)
    }

    func commitNativeLaunch() -> Bool {
        lock.withLock {
            guard !canceled, !launchCommitted else { return false }
            launchCommitted = true
            return true
        }
    }

    func commitConfigure() -> Bool {
        lock.withLock {
            guard !canceled, !configureCommitted else { return false }
            configureCommitted = true
            return true
        }
    }
}

private func readSourcePreflight(_ client: DobbySessionClient, preparation: SourceLoadPreparation?,
                                 usedPreparation: inout Bool) throws -> DobbySessionSnapshot {
    if usedPreparation, let preparation { return try preparation.snapshot() }
    do {
        return try DobbyResponse.result(from: client.call("Snapshot", parameters: ["session_id": ""]),
                                        as: DobbySessionSnapshot.self)
    } catch DobbyClientError.command(code: "PASSIVE_START_SUPPRESSED", message: let message) {
        guard let preparation else { throw DobbyClientError.command(code: "PASSIVE_START_SUPPRESSED", message: message) }
        usedPreparation = true
        return try preparation.snapshot()
    }
}
