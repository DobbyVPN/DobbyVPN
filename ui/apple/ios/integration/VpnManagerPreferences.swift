import Foundation
import NetworkExtension

/// The NetworkExtension calls VpnManagerImpl makes. Production uses the
/// system; tests replace only these calls, keeping the readiness logic real.
struct IOSNativeVPN {
    var load: VPNPreferenceCoordinator.Inventory = { NETunnelProviderManager.loadAllFromPreferences(completionHandler: $0) }
    var save: VPNPreferenceCoordinator.Operation = { $0.saveToPreferences(completionHandler: $1) }
    var reload: VPNPreferenceCoordinator.Operation = { $0.loadFromPreferences(completionHandler: $1) }
    var status: (NETunnelProviderManager) -> NEVPNStatus = { $0.connection.status }
    var start: (NETunnelProviderManager, [String: NSObject]) throws -> Void = { try $0.connection.startVPNTunnel(options: $1) }
    var send: (NETunnelProviderManager, Data, @escaping (Data?) -> Void) throws -> Void = { manager, data, response in
        guard let session = manager.connection as? NETunnelProviderSession else {
            throw NSError(domain: "VpnManagerImpl.sessionapi", code: -1,
                          userInfo: [NSLocalizedDescriptionKey: "provider session is unavailable"])
        }
        try session.sendProviderMessage(data, responseHandler: response)
    }
    var messageTimeout = IOSProviderTiming.appMessageTimeout
    var networkAvailable: () -> Bool? = { IOSNetworkAvailability.shared.available }
}

extension VpnManagerImpl {
    func statusName(_ status: NEVPNStatus) -> String {
        switch status {
        case .invalid: return "invalid"
        case .disconnected: return "disconnected"
        case .connecting: return "connecting"
        case .connected: return "connected"
        case .reasserting: return "reasserting"
        case .disconnecting: return "disconnecting"
        @unknown default: return "unknown"
        }
    }
}

extension VpnManagerImpl {
    struct StopOwnerMismatch: Error {}
    struct StopBindingChanged: Error {}
    struct StopSuperseded: Error {}

    struct StopOwnerProbeUnavailable: LocalizedError {
        let detail: String
        let isTransportFailure: Bool
        var errorDescription: String? { detail }
    }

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

    func confirmReassertingStopOwner(_ command: IOSProviderCommand, until deadline: TimeInterval,
                                    using provider: NETunnelProviderManager, intent: UInt64?) throws {
        do {
            try confirmStopOwner(command, until: deadline, using: provider, intent: intent)
        } catch let unavailable as StopOwnerProbeUnavailable where intent != nil {
            // A reloaded object is still unverified even if it becomes connected.
            // Wait off the preference queue, then probe at most once more in the same budget.
            try waitForOwnerProbeRecovery(provider, until: deadline, failure: unavailable)
            try confirmStopOwner(command, until: deadline, using: provider, intent: intent)
        }
    }

    private func waitForOwnerProbeRecovery(_ provider: NETunnelProviderManager, until deadline: TimeInterval,
                                           failure: StopOwnerProbeUnavailable) throws {
        condition.lock()
        defer { condition.unlock() }
        while let budget = remaining(until: deadline) {
            guard vpnManager === provider else { throw StopBindingChanged() }
            let status = native.status(provider)
            if status == .connected { return }
            guard status == .reasserting || status == .connecting else { throw failure }
            condition.wait(until: Date().addingTimeInterval(min(0.1, budget)))
        }
        throw failure
    }

    func confirmStopOwner(_ command: IOSProviderCommand, until deadline: TimeInterval,
                          using provider: NETunnelProviderManager, intent: UInt64? = nil) throws {
        try validateStopIntent(intent)
        let owner = try JSONDecoder().decode(StopOwner.self, from: command.params)
        let probeID = "ios-Snapshot-\(UUID().uuidString)"
        let probe = try IOSProviderCommand(method: "Snapshot", requestID: probeID,
                                           params: JSONSerialization.data(withJSONObject: ["session_id": owner.sessionID]))
        // Use the running candidate directly. Readiness must not launch a provider for this probe.
        let response = try sendOwnerProbe(probe, until: deadline, using: provider, intent: intent)
        try validateStopIntent(intent)
        guard boundManager() === provider else { throw StopBindingChanged() }
        let envelope = try IOSProviderResponse.decode(response, expectedRequestID: probeID)
        let snapshot = try JSONDecoder().decode(StopOwnerSnapshot.self, from: envelope.payload)
        if envelope.kind == .go, !snapshot.ok, snapshot.error?.code == "NOT_FOUND" { throw StopOwnerMismatch() }
        guard envelope.kind == .go, snapshot.ok, let live = snapshot.result else {
            let detail = snapshot.error?.message ?? "The provider did not confirm the Stop owner."
            if envelope.kind == .transport || snapshot.error?.code == "PLATFORM_FAILED" {
                throw StopOwnerProbeUnavailable(detail: detail, isTransportFailure: envelope.kind == .transport)
            }
            throw NSError(domain: "DobbyVPN.Stop", code: 1, userInfo: [NSLocalizedDescriptionKey: detail])
        }
        guard owner.matches(live) else { throw StopOwnerMismatch() }
    }

    private func sendOwnerProbe(_ probe: IOSProviderCommand, until deadline: TimeInterval,
                                using provider: NETunnelProviderManager, intent: UInt64?) throws -> Data {
        let encoded = try probe.encoded()
        do {
            return try sendStopOnce(encoded, until: deadline, using: provider, intent: intent)
        } catch let error where error is StopBindingChanged || error is StopSuperseded {
            throw error
        } catch {
            throw StopOwnerProbeUnavailable(detail: error.localizedDescription, isTransportFailure: true)
        }
    }
}
