// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "DobbyVPNIOSLifecycleCore",
    platforms: [.macOS(.v12)],
    products: [
        .library(name: "DobbyNativeUI", targets: ["DobbyNativeUI"]),
        .executable(name: "DobbyVPNMacApp", targets: ["DobbyVPNMacApp"]),
    ],
    targets: [
        .target(
            name: "DobbyIOSLifecycleCore",
            path: "ios/integration",
            exclude: ["TunnelSettingsOwner.swift", "LogStore.swift", "IOSReadinessFailureCooldown.swift",
                      "IOSSessionShell.swift", "DobbyConfigsRepositoryImpl.swift", "SharedKeychainSecretStore.swift",
                      "VpnManagerPreferences.swift", "VPNPreferenceCoordinator.swift", "IOSIntegration.h",
                      "VpnManagerImpl.swift", "AppCompositionRoot.swift", "VPNManagerIdentity.swift", "IOSProviderStopBoundary.swift"],
            sources: ["IOSLifecycleDiagnostics.swift", "IOSProviderMessageProtocol.swift", "IOSProviderOperations.swift"]
        ),
        .testTarget(name: "DobbyIOSLifecycleCoreTests", dependencies: ["DobbyIOSLifecycleCore"], path: "ios/lifecycle_tests"),
        .target(name: "DobbyDiagnosticFiles", path: "shared/diagnostics", linkerSettings: [.linkedLibrary("z")]),
        .target(
            name: "DobbyNativeUI",
            dependencies: ["DobbyDiagnosticFiles"],
            path: "shared/ui"
        ),
        .executableTarget(
            name: "DobbyVPNMacApp",
            dependencies: ["DobbyNativeUI", "DobbyDiagnosticFiles"],
            path: "macos/app"
        ),
    ]
)
