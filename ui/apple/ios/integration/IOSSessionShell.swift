import Foundation

/// Containing-app side of the iOS session bridge. Go in the provider owns state.
public final class IOSSessionShell: NSObject {
    private let secrets = SharedKeychainSecretStore.shared
    private let manager: VpnManagerImpl
    private let logs: DobbyLogStore
    private let configurationLock = NSLock()
    private let diagnosticSampler = IOSCommandLogSampler()

    init(manager: VpnManagerImpl) {
        self.manager = manager
        self.logs = manager.logs
        super.init()
    }

    public var savedConnectRevision: UInt64 { manager.savedConnectRevision }

    public func savedConnectSnapshot(revision: UInt64, isCurrent: @escaping @Sendable () -> Bool,
                                     hasCommittedNativeLaunch: @escaping @Sendable () -> Bool = { false },
                                     commitNativeLaunch: @escaping @Sendable () -> Bool) -> String {
        IOSSessionExchange.execute(
            method: "Snapshot", requestID: requestID(for: "Snapshot"),
            params: Data(#"{"session_id":""}"#.utf8), trace: diagnosticSampler.shouldTrace(method: "Snapshot"),
            send: {
                manager.sendSavedConnectSnapshot($0, revision: revision, isCurrent: isCurrent,
                                                 hasCommittedNativeLaunch: hasCommittedNativeLaunch, commitNativeLaunch: commitNativeLaunch)
            },
            failure: { self.failure($0, message: $1) },
            log: { level, message in _ = self.logs.writeLog(level: level, log: message) }
        ).response
    }

    /// Sends the frontend's method and parameters through the provider as JSON.
    /// Source bytes stay in a request-scoped Keychain mailbox because the
    /// NetworkExtension message is a control transport, not a secret channel.
    /// `setUpVPN` is set only for the Snapshot a user setup action sends; it
    /// may create the VPN profile and so show the iOS permission prompt.
    public func call(
        method: String, parameters: [String: Any],
        attemptID: String? = nil, setUpVPN: Bool = false, runningProviderOnly: Bool = false,
        subscriptionRequestID: String? = nil, observedResponse: ((IOSProviderResponse) -> Void)? = nil
    ) -> String {
        let usesMailbox = method == "Configure"
        if usesMailbox { configurationLock.lock() }
        defer {
            if usesMailbox { configurationLock.unlock() }
        }

        let requestID = (usesMailbox ? subscriptionRequestID : nil) ?? requestID(for: method)
        var forwardedParameters = parameters
        var hasConfigurationMailbox = false

        if usesMailbox {
            let source = parameters["source"] as? String ?? ""
            let mailbox: IOSConfigurationMailbox
            do {
                mailbox = try IOSConfigurationMailbox(
                    requestID: requestID,
                    configuration: Data(source.utf8)
                )
            } catch {
                logs.writeLog(level: "ERROR", log: "source mailbox encoding failed request_id=\(requestID):\n\(diagnosticErrorDescription(error))")
                return failure("INTERNAL", message: "source mailbox could not be encoded")
            }
            guard secrets.set(mailbox.encoded(), for: SharedKeychainSecretStore.sessionConfigurationMailboxKey) else {
                logs.writeLog(level: "ERROR", log: "iOS session source mailbox write returned failure request_id=\(requestID)")
                return failure("PLATFORM_FAILED", message: "source mailbox write returned failure")
            }
            hasConfigurationMailbox = true
            forwardedParameters.removeValue(forKey: "source")
        }

        let params: Data
        do {
            params = try JSONSerialization.data(
                withJSONObject: forwardedParameters,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
        } catch {
            logs.writeLog(level: "ERROR",
                log: "iOS session command encoding failed method=\(method):\n\(diagnosticErrorDescription(error))"
            )
            return failure("INVALID_ARGUMENT", message: "command parameters are invalid")
        }

        let result = executeResult(
            method: method, requestID: requestID, params: params,
            attemptID: attemptID, setUpVPN: setUpVPN, runningProviderOnly: runningProviderOnly,
            subscriptionRequestID: subscriptionRequestID, observedResponse: observedResponse
        )
        if hasConfigurationMailbox,
           result.isGoResult,
           let response = result.response.data(using: .utf8),
           IOSMailboxLifecycle.mayConsumeConfigurationResponse(response) {
            // The app is the sole mailbox consumer. Transport failures retain
            // this request's bytes for a later retry.
            consumeConfiguration(requestID: requestID)
        }
        return result.response
    }

    private func executeResult(
        method: String,
        requestID: String,
        params: Data,
        attemptID: String?,
        setUpVPN: Bool,
        runningProviderOnly: Bool,
        subscriptionRequestID: String?,
        observedResponse: ((IOSProviderResponse) -> Void)?
    ) -> (response: String, isGoResult: Bool) {
        IOSSessionExchange.execute(
            method: method, requestID: requestID, params: params, attemptID: attemptID,
            trace: diagnosticSampler.shouldTrace(method: method),
            subscriptionRequestID: subscriptionRequestID, observedResponse: observedResponse,
            send: { manager.sendProviderMessage($0, setUpVPN: setUpVPN, runningProviderOnly: runningProviderOnly) },
            failure: { self.failure($0, message: $1) },
            log: { level, message in _ = self.logs.writeLog(level: level, log: message) }
        )
    }

    private func requestID(for method: String) -> String {
        "ios-\(method)-\(UUID().uuidString)"
    }

    private func consumeConfiguration(requestID: String) {
        let key = SharedKeychainSecretStore.sessionConfigurationMailboxKey
        guard let bytes = secrets.data(for: key),
              let mailbox = try? IOSConfigurationMailbox.decode(bytes),
              mailbox.requestID == requestID else {
            logs.writeLog(level: "ERROR", log: "iOS session configuration mailbox identity did not match request_id=\(requestID)")
            return
        }
        secrets.remove(key)
    }

    private func failure(_ code: String, message: String) -> String {
        let response = VpnManagerImpl.transportFailure(code, message: message)
        return String(bytes: response, encoding: .utf8) ?? ""
    }
}
