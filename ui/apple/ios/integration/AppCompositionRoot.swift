import Foundation
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#endif

public let appGroupIdentifier = "group.vpn.dobby.app"

public enum IOSAppCompositionRoot {
    private static func sharedDirectory() -> URL {
#if targetEnvironment(simulator)
        // Provisioning-free Simulator bundles do not receive an App Group
        // container. Keep startup/lifecycle logs inside the app-owned
        // temporary directory; the physical iOS target uses the real shared
        // App Group below.
        return FileManager.default.temporaryDirectory
#else
        FileManager.default.containerURL(
            forSecurityApplicationGroupIdentifier: appGroupIdentifier
        ) ?? FileManager.default.temporaryDirectory
#endif
    }

    public static func sharedLogPath(_ name: String) -> URL {
        sharedDirectory().appendingPathComponent(name)
    }

    public static func appLogPath() -> URL {
        goLogFilePath()
    }

    public static func goLogFilePath() -> URL {
        let isTunnel = Bundle.main.bundleIdentifier?.hasSuffix(".tunnel") == true
        return sharedLogPath(isTunnel ? "go_tunnel_logs.jsonl" : "go_app_logs.jsonl")
    }

    /// The two retained logs of the iOS app group: one for the containing app
    /// and one for the packet tunnel. Stage records and hang captures are
    /// ordinary records inside them, so the archive never adds a stream beyond
    /// the logging contract's budget.
    public static func diagnosticPaths() -> [URL] {
        [sharedLogPath("go_app_logs.jsonl"), sharedLogPath("go_tunnel_logs.jsonl")]
    }

    public static let logsRepository: DobbyLogStore = {
        let current = appLogPath()
        return DobbyLogStore(path: current)
    }()

    /// The app owns the attempt identity; the transport bridge reports it so a
    /// command envelope always carries the operation the app minted.
    private static let identityInstallation: Void = {
        DiagnosticsAttemptBridge.provider = { DiagnosticsAttempt.current }
    }()

    public static let vpnManager: VpnManagerImpl = {
        _ = identityInstallation
        return VpnManagerImpl()
    }()
    public static let sessionShell = IOSSessionShell(manager: vpnManager)
}

public let configsRepository = DobbyConfigsRepositoryImpl.shared
