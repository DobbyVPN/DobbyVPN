import DobbyDiagnosticFiles
import DobbyNativeUI
import Foundation

// The only mutable field is protected by samplingLock; the injected clock is
// Sendable so callers can share this client across UI and recovery operations.
final class MacDesktopSessionClient: DobbySystemApprovalProviding, DobbyEditedSubscriptionClient, @unchecked Sendable {
    private let socketPath: String
    private let backendLogPath: String
    private let uiLogPath: String
    private let clock: @Sendable () -> TimeInterval
    private let openSettings: @Sendable () -> Void
    private let samplingLock = NSLock()
    private var lastSnapshot: TimeInterval?

    init(environment: [String: String] = ProcessInfo.processInfo.environment, clock: @escaping @Sendable () -> TimeInterval = { ProcessInfo.processInfo.systemUptime },
         openSettings: @escaping @Sendable () -> Void = { MacExtensionApproval.openSettings() }) {
        self.clock = clock
        self.openSettings = openSettings
        backendLogPath = environment["DOBBY_LOG_PATH"].flatMap { $0.isEmpty ? nil : $0 } ?? "/Library/Logs/DobbyVPN/backend.jsonl"
        uiLogPath = environment["DOBBY_UI_LOG_PATH"].flatMap { $0.isEmpty ? nil : $0 }
            ?? FileManager.default.homeDirectoryForCurrentUser
                .appendingPathComponent("Library/Logs/DobbyVPN/ui_diagnostics.jsonl").path
        if let configured = environment["DOBBYVPN_CONTROL_SOCKET"], !configured.isEmpty {
            socketPath = configured
        } else {
            socketPath = "/var/run/dobbyvpn/control.sock"
        }
    }

    var diagnosticPaths: [URL] {
        [URL(fileURLWithPath: backendLogPath),
         uiDiagnosticPath]
    }

    var uiDiagnosticPath: URL {
        URL(fileURLWithPath: uiLogPath)
    }

    var systemApprovalPending: Bool { MacExtensionApproval(uiLogPath: uiDiagnosticPath).pending }
    func openSystemApprovalSettings() { openSettings() }

    func appendDiagnostic(_ message: String, event: String, level: String, source: String = "native-ui",
                          fields: [String: Any]) throws {
        try DiagnosticFiles.append(message, event: event, level: level, source: source, to: uiDiagnosticPath,
                                   fields: fields)
    }

    var version: String {
        Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "Unknown"
    }

    var sourceCommit: String {
        Bundle.main.infoDictionary?["DobbySourceCommit"] as? String ?? "N/A"
    }

    func flushDiagnostics() throws {
        let request = Data("{\"method\":\"FlushDiagnostics\",\"params\":{}}\n".utf8)
        do {
            let response = try UnixControlSocket(path: socketPath, requestTimeout: 1).exchange(request)
            try DobbyResponse.check(response)
        } catch let error as POSIXError where error.code == .ENOENT || error.code == .ECONNREFUSED {
            // A stopped service has no pending diagnostics.
        } catch DobbyClientError.command(code: "INVALID_ARGUMENT", message: "unknown command") {
            // An older service writes diagnostics without batching.
        }
    }

    private func sample(_ method: String) -> Bool {
        guard method == "Snapshot" else { return true }
        samplingLock.lock(); defer { samplingLock.unlock() }
        let now = clock()
        if let lastSnapshot, now >= lastSnapshot, now - lastSnapshot < 30 { return false }
        lastSnapshot = now
        return true
    }

    func call(_ method: String, parameters: [String: Any]) -> String {
        call(method, parameters: parameters, cancellation: nil)
    }

    func configureEditedSubscription(parameters: [String: Any], cancellation: DobbySubscriptionCancellation) -> String {
        call("Configure", parameters: parameters, cancellation: cancellation)
    }

    private func call(_ method: String, parameters: [String: Any], cancellation: DobbySubscriptionCancellation?) -> String {
        if method == "ParseImportLink" {
            let snapshot = call("Snapshot", parameters: ["session_id": ""])
            do {
                _ = try DobbyResponse.result(from: snapshot, as: DobbySessionSnapshot.self)
            } catch DobbyClientError.protocolMismatch {
                let failure: [String: Any] = ["ok": false, "error": ["code": "CONFLICT",
                    "message": DobbyClientError.protocolMismatch.localizedDescription]]
                if let data = try? JSONSerialization.data(withJSONObject: failure),
                   let response = String(data: data, encoding: .utf8) { return response }
                return snapshot
            } catch {
                return snapshot
            }
        }
        let requestID = UUID().uuidString.lowercased()
        let sampled = sample(method)
        let logsResponseDetails = method != "PrepareLogUpload"
        let started = clock()
        var identity: [String: Any] = [:]
        for key in ["session_id", "generation", "expected_sequence"] {
            if let value = parameters[key], value is String || value is NSNumber { identity[key] = value }
        }
        func record(_ event: String, _ level: String, _ message: String, error: String? = nil) {
            var fields: [String: Any] = ["request_id": requestID, "method": method, "identity": identity,
                                         "elapsed_ms": (clock() - started) * 1000]
            if let error { fields["error"] = error }
            do {
                try appendDiagnostic(message, event: event, level: level, fields: fields)
            } catch {
                FileHandle.standardError.write(Data("UI control diagnostic write failed: \(String(reflecting: error))\n".utf8))
            }
        }
        if sampled { record("control.command.begin", "INFO", "Started desktop control command") }
        let response: String
        do {
            let request = try JSONSerialization.data(withJSONObject: ["method": method, "params": parameters,
                                                                       "request_id": requestID, "diagnostic_sampled": sampled])
            var payload = request
            payload.append(0x0A)
            let interrupt = cancellation.map {
                UnixControlSocket.Cancellation(install: $0.installInterrupt, remove: $0.removeInterrupt)
            }
            response = try UnixControlSocket(path: socketPath).exchange(payload, cancellation: interrupt)
        } catch let error as POSIXError where error.code == .ECANCELED && cancellation != nil {
            return #"{"ok":false,"error":{"code":"CANCELED","message":"The subscription editor superseded the request."}}"#
        } catch {
            record("control.command.failure", "ERROR", "Desktop control exchange failed",
                   error: logsResponseDetails ? String(reflecting: error) : nil)
            let envelope: [String: Any] = ["ok": false, "error": ["code": "PLATFORM_FAILED", "message": error.localizedDescription]]
            guard let data = try? JSONSerialization.data(withJSONObject: envelope),
                  let response = String(data: data, encoding: .utf8) else {
                return #"{"ok":false,"error":{"code":"PLATFORM_FAILED","message":"Platform operation failed"}}"#
            }
            recordConfigureResponse(method, succeeded: false)
            return response
        }
        var succeeded = false
        do {
            guard let data = response.data(using: .utf8),
                  let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let ok = object["ok"] as? Bool else {
                throw NSError(domain: "DobbyDesktopControl", code: 1, userInfo: [NSLocalizedDescriptionKey: "Desktop control response envelope is invalid"])
            }
            succeeded = ok
            if !ok {
                record("control.command.failure", "ERROR", "Desktop control command failed", error: logsResponseDetails ? response : nil)
            } else if sampled {
                record("control.command.complete", "INFO", "Completed desktop control command")
            }
        } catch {
            record("control.command.failure", "ERROR", "Desktop control response inspection failed",
                   error: logsResponseDetails ? String(reflecting: error) : nil)
        }
        recordConfigureResponse(method, succeeded: succeeded)
        return response
    }

    private func recordConfigureResponse(_ method: String, succeeded: Bool) {
        guard method == "Configure" else { return }
        do {
            try appendDiagnostic(
                "Read the Configure response from the Go backend",
                event: "subscription.configure-pipe-response-read",
                level: "INFO",
                fields: [
                    "succeeded": succeeded,
                    "response_read_monotonic_uptime": ProcessInfo.processInfo.systemUptime,
                ]
            )
        } catch {
            FileHandle.standardError.write(Data(
                "UI Configure response diagnostic write failed: \(String(reflecting: error))\n".utf8
            ))
        }
    }

}
