import Foundation

extension DobbySessionViewModel {
    public var displayedInventory: DobbySavedInventory? {
        if snapshot.configured {
            return DobbySavedInventory(sourceURL: snapshot.sourceURL, digest: snapshot.digest,
                                       profiles: snapshot.profiles, acceptedAt: snapshot.offlineAcceptedAt)
        }
        return client is DobbyVPNSetupProviding ? savedInventory : nil
    }

    var inventoryIsOffline: Bool { networkAvailable == false || providerOffline }

    public var inventoryNotice: String {
        guard client is DobbyVPNSetupProviding else { return "" }
        if pendingSavedSelection != nil && inventoryIsOffline { return "Waiting for network" }
        if let inventory = displayedInventory, !inventory.profiles.isEmpty {
            if inventoryIsOffline { return "No network — showing saved profiles" }
            if snapshot.configured { return "" }
            if networkAvailable == nil && client is DobbySavedInventoryProviding {
                return "Checking network — showing saved profiles"
            }
            return "Showing saved profiles — reconnecting to the VPN service"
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
            (hasLiveSnapshot || savedInventoryRead) && displayedInventory == nil && sourceText.isEmpty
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

    var canUseSavedSelection: Bool {
        guard client is DobbyVPNSetupProviding, !busy, !loading, !sourceIsDirty,
              snapshot.sessionID.isEmpty || !snapshot.configured || inventoryIsOffline,
              snapshot.state != "STOPPING",
              !networkCanBeStopped, let inventory = displayedInventory,
              !inventory.sourceURL.isEmpty, inventory.sourceURL == sourceText,
              !inventory.digest.isEmpty, !inventory.profiles.isEmpty else { return false }
        return true
    }

    func cancelSavedSelection() {
        selectionRevision &+= 1
        pendingSavedSelection = nil
    }

    private func resumeSavedSelection() {
        guard let pending = pendingSavedSelection, pending.revision == selectionRevision,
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
        pendingSavedSelection = nil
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
        if retryingVPNSetup { updateVPNSetup { $0.retryRunning = true } }
        let currentID = snapshot.sessionID
        let observedCommit = refreshCommitRevision
        let recoveringFromSnapshotFailure = currentID.isEmpty && snapshotFailureMessage != nil
        let client = client
        worker.async { [weak self, client] in
            let observer = client as? DobbyDisconnectObserving
            let ticket = observer?.beginSnapshotObservation()
            let decoded = readSnapshot(client: client, sessionID: currentID, retryingVPNSetup: retryingVPNSetup,
                                       subscriptionRefresh: subscriptionRefresh)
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
                guard observedCommit == self.refreshCommitRevision else { return }
                if subscriptionRefresh, case .failure = decoded { return }
                let retryPending = self.updateVPNSetup { $0.finishSnapshot(retrying: retryingVPNSetup) }
                self.disconnectFailure = observer?.disconnectFailure ?? ""
                switch decoded {
                case let .success((value, reattached)):
                    guard self.applySessionSnapshot(value, reattached: reattached,
                                                    recovering: recoveringFromSnapshotFailure,
                                                    subscriptionRefresh: subscriptionRefresh,
                                                    observer: observer, ticket: ticket) else { return }
                case let .failure(failure):
                    self.observeSnapshotFailure(failure)
                }
                self.pruneClosedFailures()
                if !subscriptionRefresh, retryPending, case .failure = decoded {
                    self.refreshSnapshot(retryingVPNSetup: true)
                }
            }
        }
    }

    private func applySessionSnapshot(_ value: DobbySessionSnapshot, reattached: Bool, recovering: Bool,
                                      subscriptionRefresh: Bool, observer: DobbyDisconnectObserving?,
                                      ticket: UInt64?) -> Bool {
        if value.sessionID == self.snapshot.sessionID && value.sequence < max(self.snapshot.sequence, self.acceptedSequence) { return false }
        self.updateVPNSetup { $0.ready() }
        self.hasLiveSnapshot = true
        self.providerOffline = false
        if let observer, let ticket {
            observer.observedSnapshot(value, ticket: ticket)
            self.disconnectFailure = observer.disconnectFailure
        }
        let sameSession = value.sessionID == self.snapshot.sessionID
        if value.serviceRestorePending && (!sameSession || !self.snapshot.serviceRestorePending) {
            self.recordDiagnostic(
                "Waiting for the service to restore its saved VPN session. session_id=\(value.sessionID)",
                event: "subscription.restore-pending", level: "INFO"
            )
        }
        if !sameSession {
            self.acceptedSequence = 0
            self.clearError(from: .sourceSnapshot)
        }
        applyDisplayedInventory(value, sameSession: sameSession)
        if let failure = value.lastFailure {
            let details = "\(failure.message) (\(failure.code))"
            if self.lastFailure != details { self.recordError(details) }
            self.lastFailure = details
        }
        if value.lastFailure == nil { self.lastFailure = "" }
        applySnapshotSource(value, subscriptionRefresh: subscriptionRefresh)
        self.loadNext()
        if reattached || recovering { self.clearSnapshotFailure() }
        self.observeSourceError(value.sourceError, sessionID: value.sessionID)
        if !subscriptionRefresh { self.resumeSavedSelection() }
        return true
    }

    private func applyDisplayedInventory(_ value: DobbySessionSnapshot, sameSession: Bool) {
        let confirmation = self.reconcileSubscriptionConfirmation(value)
        if confirmation?.keepNotice != true, !self.keepsSubscriptionPreflightNotice(for: value),
           (!sameSession || value.sourceURL != self.snapshot.sourceURL || value.digest != self.snapshot.digest) {
            self.clearSubscriptionNotice()
        }
        var displayedValue = value
        if sameSession && self.sourceIsDirty {
            displayedValue.configured = self.snapshot.configured
            displayedValue.sourceURL = self.snapshot.sourceURL
            displayedValue.offlineAcceptedAt = self.snapshot.offlineAcceptedAt
            displayedValue.digest = self.snapshot.digest
            displayedValue.profiles = self.snapshot.profiles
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
