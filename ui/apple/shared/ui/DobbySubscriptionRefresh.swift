import Foundation

struct PendingSubscriptionAttempt {
    let id = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
    let owner: DobbySessionSnapshot
    let revision: Int
    let presentation: Int
    let source: String
    var checking = false

    var parameters: [String: String] { ["session_id": owner.sessionID, "subscription_attempt_id": id] }
}

private struct SubscriptionAttemptStatus: Decodable {
    let state: String
    let digest: String?
    let sequence: Int64?
    let failure: DobbyFailure?

    var terminalReceipt: Result<SubscriptionReceipt, Error>? {
        if state == "succeeded", let digest, !digest.isEmpty, let sequence {
            return .success(SubscriptionReceipt(digest: digest, sequence: sequence))
        }
        if state == "failed", let failure {
            return .failure(failure.subscriptionError)
        }
        return nil
    }
}

private struct SubscriptionFailureEnvelope: Decodable {
    let error: DobbyFailure?
}

private struct SubscriptionSaveFailure: Error {}

private extension DobbyFailure {
    var subscriptionError: Error {
        if code == "PLATFORM_FAILED", reason == "SUBSCRIPTION_SAVE_FAILED" { return SubscriptionSaveFailure() }
        return DobbyClientError.command(code: code, message: message)
    }
}

private let unconfirmedSubscriptionNotice = "Could not confirm the update. Check your profiles before connecting."

struct SubscriptionReceipt: Decodable {
    let digest: String
    let sequence: Int64
}

struct PendingSubscriptionConfirmation {
    let owner: DobbySessionSnapshot
    var revision: Int
    let source: String
    let receipt: SubscriptionReceipt?
    // A verified result can be shown even if a concurrent poll advanced the
    // snapshot before the intermediate warning could be displayed.
    var showConfirmedNotice = true
    var waitsForDisconnect = false
    var unconfirmedAttemptID: String?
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
        subscriptionPreflightNoticeSnapshot = nil
        logEventQueue?.removeSubscription()
    }

    func keepsSubscriptionPreflightNotice(for value: DobbySessionSnapshot) -> Bool {
        guard sourceIsDirty, let rejected = subscriptionPreflightNoticeSnapshot else { return false }
        // Polls still carry the service's inventory while the editor displays the previous profiles.
        return value.sameRefreshOwner(as: rejected) && value.configured &&
            value.sourceURL.utf8.elementsEqual(rejected.sourceURL.utf8) && value.digest == rejected.digest
    }

    var manualSubscriptionOwnsEditor: Bool { manualSubscriptionEditorRevision == loadRevision }

    private var subscriptionInventory: DobbySessionSnapshot { liveSubscriptionInventory ?? snapshot }

    private var subscriptionURL: String { sourceText.trimmingCharacters(in: .whitespacesAndNewlines) }

    var showsSubscriptionRefresh: Bool {
        canRefreshSubscription || (refreshingSubscription && snapshot.allowsSubscriptionRefresh)
    }

    var canRefreshSubscription: Bool {
        guard client.subscriptionRefreshProviderReady, snapshot.allowsSubscriptionRefresh, snapshot.sequence >= acceptedSequence,
              !busy, !loading, !loadInFlight, pendingLoad == nil, !parsingImport, pendingImport == nil,
              pendingSavedSelection == nil,
              validSubscription(subscriptionURL) else { return false }
        let acceptedURL = snapshot.configured && snapshot.sourceURL.utf8.elementsEqual(subscriptionURL.utf8)
        return !acceptedURL || (snapshot.primaryAction == "START" && !snapshot.digest.isEmpty)
    }

    func invalidateSubscriptionRefresh() {
        if refreshingSubscription || pendingSubscriptionAttempt != nil { refreshPresentationRevision &+= 1 }
    }

    func cancelEditedSubscriptionIfChangingSource(to value: String) {
        let source = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !subscriptionURL.utf8.elementsEqual(source.utf8) else { return }
        for cancellation in editedSubscriptionCancellations { cancellation.cancel() }
        editedSubscriptionCancellations.removeAll()
    }

    /// The service owns the accepted URL. A typed but unaccepted URL still uses Configure.
    func refreshSubscription() {
        guard canRefreshSubscription else { return }
        if pendingSubscriptionAttempt != nil {
            checkPendingSubscriptionAttempt()
            return
        }
        let source = subscriptionURL
        let owner = subscriptionInventory
        // A prior edited request can already be accepted while its receipt is still missing.
        let acceptedURL = owner.configured && owner.sourceURL.utf8.elementsEqual(source.utf8)
        let awaitingEditedReadBack = sourceIsDirty && acceptedURL && !snapshot.sameInventory(as: owner)
        let presentation = refreshPresentationRevision
        let refresh = acceptedURL && !awaitingEditedReadBack
        let editedClient = refresh || awaitingEditedReadBack ? nil : client as? any DobbyEditedSubscriptionClient
        let cancellation = editedClient.map { _ in DobbySubscriptionCancellation() }
        editedSubscriptionCancellations.removeAll { !$0.hasInterrupt }
        if let cancellation { editedSubscriptionCancellations.append(cancellation) }
        debounce?.cancel()
        debounce = nil
        let previousRevision = loadRevision
        loadRevision &+= 1
        let revision = loadRevision
        manualSubscriptionEditorRevision = refresh ? nil : revision
        if pendingSubscriptionConfirmation?.revision == previousRevision,
           pendingSubscriptionConfirmation?.source.utf8.elementsEqual(source.utf8) == true {
            pendingSubscriptionConfirmation?.revision = revision
        } else {
            pendingSubscriptionConfirmation = nil
        }
        loadInFlight = true
        refreshingSubscription = true
        loading = true
        clearSourceFeedback()
        clearSubscriptionNotice()
        let client = client
        loadWorker.async { [weak self] in
            let edited = cancellation.flatMap { editedClient?.prepareEditedSubscription(cancellation: $0) }
            let before = if let edited {
                Result { try DobbyResponse.result(from: edited.snapshot, as: DobbySessionSnapshot.self) }
            } else {
                Self.subscriptionSnapshot(client)
            }
            Task { @MainActor [weak self] in
                guard let self else { return }
                guard presentation == self.refreshPresentationRevision, self.ownsRefresh(revision, source, owner),
                      self.subscriptionInventory.sameInventory(as: owner) else {
                    self.endSubscriptionRefresh()
                    return
                }
                guard case .success(let current) = before else {
                    self.showSubscriptionNotice("Could not check the subscription. Try again.", failed: true)
                    self.endSubscriptionRefresh()
                    return
                }
                let sameOwner = current.sameRefreshOwner(as: owner)
                guard sameOwner, current.sameInventory(as: owner), !awaitingEditedReadBack else {
                    if sameOwner, !refresh, self.sourceIsDirty, current.configured,
                       current.sourceURL.utf8.elementsEqual(source.utf8) {
                        self.showSubscriptionNotice(unconfirmedSubscriptionNotice, failed: true, preflight: current)
                    }
                    self.endSubscriptionRefresh()
                    self.refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
                    return
                }
                let tracked = current.subscriptionAttemptStatus ? PendingSubscriptionAttempt(
                    owner: owner, revision: revision, presentation: presentation, source: source
                ) : nil
                self.loadWorker.async { [weak self] in
                    var params: [String: Any] = ["session_id": current.sessionID, "expected_sequence": current.sequence]
                    if let tracked {
                        let reservation = client.callForSubscriptionRefresh(
                            "ReserveSubscriptionAttempt", parameters: tracked.parameters
                        )
                        guard (try? DobbyResponse.check(reservation)) != nil else {
                            Task { @MainActor [weak self] in
                                guard let self else { return }
                                defer { self.endSubscriptionRefresh() }
                                if self.ownsRefresh(revision, source, owner), presentation == self.refreshPresentationRevision {
                                    self.showSubscriptionNotice("Could not check the subscription. Try again.", failed: true)
                                }
                            }
                            return
                        }
                        params["subscription_attempt_id"] = tracked.id
                    }
                    if refresh {
                        params["digest"] = current.digest
                    } else {
                        params["source"] = source
                        params["manual_refresh"] = true
                    }
                    let reply = if let edited {
                        edited.configure(params)
                    } else {
                        client.callForSubscriptionRefresh(refresh ? "RefreshSubscription" : "Configure", parameters: params)
                    }
                    let receipt = Self.subscriptionReceipt(reply)
                    let after = Self.subscriptionSnapshot(client)
                    Task { @MainActor [weak self] in
                        guard let self else { return }
                        defer { self.endSubscriptionRefresh() }
                        if let tracked, case .failure(let failure) = receipt, !self.definitelyRejected(failure),
                           self.stillOwnsSubscriptionAttempt(tracked) {
                            self.pendingSubscriptionAttempt = tracked
                        }
                        guard self.ownsRefresh(revision, source, owner) else {
                            self.retainSubscriptionReceiptAfterActivation(
                                source, revision: revision, owner: owner, receipt: receipt, observed: self.subscriptionInventory
                            )
                            return
                        }
                        if presentation != self.refreshPresentationRevision {
                            // A changed source can commit despite losing its reply. Keep
                            // reconciling for the same editor without presenting a notice.
                            guard !refresh else { return }
                            self.finishSubscriptionRefresh(source, owner: owner, receipt: receipt, after: after,
                                                           showsNotice: false)
                            return
                        }
                        self.finishSubscriptionRefresh(source, owner: owner, receipt: receipt, after: after)
                    }
                }
            }
        }
    }

    private nonisolated static func subscriptionReceipt(_ reply: String) -> Result<SubscriptionReceipt, Error> {
        Result {
            do {
                let result = try DobbyResponse.result(from: reply, as: SubscriptionReceipt.self)
                guard !result.digest.isEmpty else { throw DobbyClientError.invalidResponse }
                return result
            } catch let error {
                if case DobbyClientError.command(code: "PLATFORM_FAILED", message: _) = error,
                   let failure = try? JSONDecoder().decode(SubscriptionFailureEnvelope.self, from: Data(reply.utf8)).error {
                    throw failure.subscriptionError
                }
                throw error
            }
        }
    }

    private func stillOwnsSubscriptionAttempt(_ attempt: PendingSubscriptionAttempt) -> Bool {
        loadRevision == attempt.revision && subscriptionURL.utf8.elementsEqual(attempt.source.utf8) &&
            (snapshot.sessionID.isEmpty || snapshot.sessionID == attempt.owner.sessionID)
    }

    // Ordinary polling and a repeated tap both resolve the outstanding ID.
    // Neither resubmits the command just because the inventory is unchanged.
    func checkPendingSubscriptionAttempt() {
        guard let attempt = pendingSubscriptionAttempt, !attempt.checking, !snapshot.sessionID.isEmpty else { return }
        guard stillOwnsSubscriptionAttempt(attempt) else {
            pendingSubscriptionAttempt = nil
            return
        }
        pendingSubscriptionAttempt?.checking = true
        let client = client
        loadWorker.async { [weak self] in
            let reply = client.callForSubscriptionRefresh("SubscriptionAttemptStatus", parameters: attempt.parameters)
            let status = try? DobbyResponse.result(from: reply, as: SubscriptionAttemptStatus.self)
            let unknown = status?.state == "unknown"
            let receipt = status?.terminalReceipt
            let latest = unknown || receipt != nil ? Self.subscriptionSnapshot(client) : nil
            Task { @MainActor [weak self] in
                guard let self, self.pendingSubscriptionAttempt?.id == attempt.id else { return }
                self.pendingSubscriptionAttempt?.checking = false
                guard self.stillOwnsSubscriptionAttempt(attempt) else {
                    self.pendingSubscriptionAttempt = nil
                    return
                }
                // A terminal status releases the command, not the displayed inventory.
                // Keep it fenced until a live read can establish what is safe to use.
                guard let latest, case .success(let observed) = latest else { return }
                let current = self.subscriptionInventory
                guard observed.sessionID == current.sessionID, observed.generation == current.generation,
                      observed.networkGeneration == current.networkGeneration else {
                    self.refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
                    return
                }
                self.pendingSubscriptionAttempt = nil
                if unknown {
                    if self.pendingSubscriptionConfirmation?.unconfirmedAttemptID == attempt.id {
                        self.pendingSubscriptionConfirmation = nil
                    }
                    guard !observed.sameInventory(as: attempt.owner) else { return }
                }
                self.finishTrackedSubscriptionAttempt(
                    attempt, receipt: receipt ?? .failure(DobbyClientError.invalidResponse), latest: latest
                )
            }
        }
    }

    private func finishTrackedSubscriptionAttempt(_ attempt: PendingSubscriptionAttempt,
                                                  receipt: Result<SubscriptionReceipt, Error>,
                                                  latest: Result<DobbySessionSnapshot, Error>) {
        guard ownsRefresh(attempt.revision, attempt.source, attempt.owner) else {
            retainSubscriptionReceiptAfterActivation(
                attempt.source, revision: attempt.revision, owner: attempt.owner, receipt: receipt, observed: subscriptionInventory
            )
            return
        }
        let showsNotice = attempt.presentation == refreshPresentationRevision
        if case .failure(let failure) = receipt, definitelyRejected(failure),
           pendingSubscriptionConfirmation?.unconfirmedAttemptID == attempt.id {
            // The status disproves the uncertainty recorded for this execution.
            pendingSubscriptionConfirmation = nil
        }
        finishSubscriptionRefresh(attempt.source, owner: attempt.owner, receipt: receipt, after: latest, showsNotice: showsNotice)
    }

    private nonisolated static func subscriptionSnapshot(_ client: DobbySessionClient) -> Result<DobbySessionSnapshot, Error> {
        Result {
            try DobbyResponse.result(from: client.callForSubscriptionRefresh("Snapshot", parameters: ["session_id": ""]),
                                     as: DobbySessionSnapshot.self)
        }
    }

    private func ownsRefresh(_ revision: Int, _ source: String, _ owner: DobbySessionSnapshot) -> Bool {
        revision == loadRevision && subscriptionURL.utf8.elementsEqual(source.utf8) &&
        subscriptionInventory.sameRefreshOwner(as: owner) && !busy && pendingSavedSelection == nil
    }

    private func retainSubscriptionReceiptAfterActivation(_ source: String, revision: Int, owner: DobbySessionSnapshot,
                                                          receipt: Result<SubscriptionReceipt, Error>,
                                                          observed: DobbySessionSnapshot) {
        guard revision == loadRevision, subscriptionURL.utf8.elementsEqual(source.utf8), sourceIsDirty,
              snapshot.sessionID == owner.sessionID, observed.sessionID == owner.sessionID,
              observed.generation != owner.generation, observed.sequence >= owner.sequence,
              case .success(let result) = receipt, result.sequence >= owner.sequence else { return }
        // A connection can start after Configure commits. Keep its receipt, but leave
        // the active display alone and suppress the old refresh notice.
        pendingSubscriptionConfirmation = PendingSubscriptionConfirmation(
            owner: owner, revision: revision, source: source, receipt: result,
            showConfirmedNotice: false, waitsForDisconnect: true
        )
        refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
    }

    private func endSubscriptionRefresh() {
        // An iOS transport failure can leave this operation running in the
        // provider. Keep its interrupt available until the editor changes.
        editedSubscriptionCancellations.removeAll { !$0.hasInterrupt }
        refreshingSubscription = false
        loading = false
        loadInFlight = false
        loadNext()
    }

    private func finishSubscriptionRefresh(_ source: String, owner: DobbySessionSnapshot,
                                           receipt: Result<SubscriptionReceipt, Error>,
                                           after: Result<DobbySessionSnapshot, Error>, showsNotice: Bool = true) {
        guard case .success(var latest) = after else {
            retainSubscriptionConfirmation(source, owner: owner, receipt: receipt, showsNotice: showsNotice)
            var notice = unconfirmedSubscriptionNotice
            if case .failure(let failure) = receipt {
                notice = subscriptionFailure(failure, saved: owner.configured)
            }
            if showsNotice && snapshot.sameInventory(as: owner) { showSubscriptionNotice(notice, failed: true) }
            return
        }
        let observed = subscriptionInventory
        let sameOwner = latest.sameRefreshOwner(as: owner)
        if !sameOwner {
            retainSubscriptionReceiptAfterActivation(
                source, revision: loadRevision, owner: owner, receipt: receipt, observed: latest
            )
        }
        let stalePostflight = latest.sequence < observed.sequence
        if sourceIsDirty, sameOwner, !owner.sourceURL.utf8.elementsEqual(source.utf8) {
            let staleOriginal = stalePostflight && latest.sameInventory(as: owner)
            let overtakenReceipt = if case .success(let result) = receipt {
                latest.configured && latest.sourceURL.utf8.elementsEqual(source.utf8) &&
                    latest.digest == result.digest && latest.sequence >= result.sequence &&
                    (stalePostflight || latest.sequence > result.sequence)
            } else {
                false
            }
            // Another Configure can advance the sequence while keeping the exact accepted inventory.
            if staleOriginal || overtakenReceipt {
                retainSubscriptionConfirmation(source, owner: owner, receipt: receipt, showsNotice: showsNotice)
            }
        }
        guard sameOwner, !stalePostflight,
              observed.sameInventory(as: owner) || observed.sameInventory(as: latest) else {
            refreshSnapshot(retryingVPNSetup: false, subscriptionRefresh: true)
            return
        }
        if case .failure(let failure) = receipt {
            if latest.sameInventory(as: owner) {
                // A transport failure can precede a commit even when this read still shows the old inventory.
                retainUnconfirmedSubscription(source, owner: owner, failure: failure)
                if owner.sourceURL.utf8.elementsEqual(source.utf8) {
                    markSourceAccepted(source)
                } else if sourceIsDirty, owner.configured, !owner.digest.isEmpty,
                          snapshot.sameInventory(as: owner), definitelyRejected(failure),
                          pendingSubscriptionConfirmation == nil {
                    recordSourceRejection()
                }
                if showsNotice {
                    showSubscriptionNotice(subscriptionFailure(failure, saved: owner.configured), failed: true)
                }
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
        liveSubscriptionInventory = nil
        snapshot = latest
        rememberInventory(latest)
        markSourceAccepted(source)
        guard showsNotice else { return }
        if case .success = receipt {
            showSubscriptionNotice(unchanged ? "Subscription is up to date" : "Subscription updated", failed: false)
        } else {
            showSubscriptionNotice(unconfirmedSubscriptionNotice, failed: true)
        }
    }

    private func retainSubscriptionConfirmation(_ source: String, owner: DobbySessionSnapshot,
                                                receipt: Result<SubscriptionReceipt, Error>, showsNotice: Bool) {
        if case .success(let result) = receipt, result.sequence >= owner.sequence {
            pendingSubscriptionConfirmation = PendingSubscriptionConfirmation(
                owner: owner, revision: loadRevision, source: source, receipt: result, showConfirmedNotice: showsNotice
            )
        } else if case .failure(let failure) = receipt {
            retainUnconfirmedSubscription(source, owner: owner, failure: failure)
        }
    }

    private func retainUnconfirmedSubscription(_ source: String, owner: DobbySessionSnapshot, failure: Error) {
        guard !definitelyRejected(failure), pendingSubscriptionConfirmation == nil,
              !owner.sourceURL.utf8.elementsEqual(source.utf8) else { return }
        pendingSubscriptionConfirmation = PendingSubscriptionConfirmation(
            owner: owner, revision: loadRevision, source: source, receipt: nil,
            unconfirmedAttemptID: pendingSubscriptionAttempt?.id
        )
    }

    func reconcileSubscriptionConfirmation(_ value: DobbySessionSnapshot) -> (message: String?, keepNotice: Bool)? {
        guard let pending = pendingSubscriptionConfirmation else { return nil }
        guard pending.revision == loadRevision, pending.owner.sessionID == value.sessionID,
              pending.source.utf8.elementsEqual(subscriptionURL.utf8) else {
            pendingSubscriptionConfirmation = nil
            return nil
        }
        if pending.waitsForDisconnect && !value.allowsSubscriptionRefresh { return nil }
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
        if error is SubscriptionSaveFailure { return true }
        guard case DobbyClientError.command(let code, _) = error else { return false }
        return code != "PLATFORM_FAILED" && code != "RESPONSE_UNCONFIRMED"
    }

    func showSubscriptionNotice(_ message: String, failed: Bool, preflight: DobbySessionSnapshot? = nil) {
        cancelSubscriptionExpiry()
        subscriptionPreflightNoticeSnapshot = preflight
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
        if failure is SubscriptionSaveFailure {
            return saved ? "Could not save the subscription. Saved profiles are still available."
                : "Could not save the subscription. Try again."
        }
        guard definitelyRejected(failure), case let DobbyClientError.command(code, message) = failure else {
            return unconfirmedSubscriptionNotice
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
        case "SAVE_FAILED", "PERSIST_FAILED":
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
