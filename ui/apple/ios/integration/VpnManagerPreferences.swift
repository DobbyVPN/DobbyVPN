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
