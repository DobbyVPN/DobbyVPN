import Foundation
import Darwin
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#else
import IOSIntegration
#endif

func appendUIDiagnostic(
    _ message: String,
    to url: URL,
    event: String = "ui.failure",
    level: String = "ERROR"
) throws {
    #if os(iOS)
    try DiagnosticFiles.append(message, event: event, level: level, source: "native-ui", to: url, rotating: false)
#else
    try DiagnosticFiles.append(message, event: event, level: level, source: "native-ui", to: url)
#endif
}

/// A fixed stderr category for the iOS UI append path. NSError details can contain paths.
func iosUIDiagnosticStorageFullCategory(for error: Error) -> String? {
    let cause = error as NSError
    guard cause.domain == NSCocoaErrorDomain, cause.code == CocoaError.fileWriteOutOfSpace.rawValue else { return nil }
    return "UI diagnostic write failed: \(cause.domain) Code=\(cause.code)"
}

func exportDiagnostics(paths: [URL], to url: URL, header: String, checkCancellation: () throws -> Void = {}) throws -> String {
    try DiagnosticFiles.export(paths: paths, to: url, header: header, checkCancellation: checkCancellation)
}

struct DobbyLogsExport {
    let url: URL
    let reportError: @MainActor (String) -> Void
}

struct DobbyLogsShareFeedback {
    let id = UUID()
    let card: DobbyAutoFailureNotice.Owner?
    var error = ""

    func belongs(to notice: DobbyAutoFailureNotice) -> Bool {
        card == nil || card == notice.owner
    }
}

func exportLocalDiagnostics(client: DobbySessionClient, to url: URL, writeError: String) throws -> String {
    var header = "DobbyVPN \(client.version)\nSource commit: \(client.sourceCommit)\n" +
        "Platform: \(ProcessInfo.processInfo.operatingSystemVersionString)\nCaptured: \(ISO8601DateFormatter().string(from: Date()))\n\n" +
        DobbyDiagnosticRedaction.redact(writeError)
    do {
        try client.flushDiagnostics()
    } catch {
        header += "Backend diagnostic flush failed: \(DobbyDiagnosticRedaction.redact(String(reflecting: error)))\n"
    }
    return try exportDiagnostics(paths: client.diagnosticPaths, to: url, header: header)
}

typealias DobbyLogEntry = DiagnosticFiles.Entry
typealias DobbyLogHighlight = LogHighlight

func isShownOnScreen(_ entry: DobbyLogEntry) -> Bool { entry.level != "DEBUG" && entry.level != "TRACE" }

/// The last parsed log view. It is read and written only on the diagnostics
/// worker queue, which serialises every access.
final class LogViewCache: @unchecked Sendable {
    var signature: String?
    var result: (entries: [DobbyLogEntry], error: String)?

    /// The entries to show. Unchanged files produce the same entries, so they are
    /// not read and parsed again. A result that carried an error is never reused.
    func preview(paths: [URL], boundary: URL) -> (entries: [DobbyLogEntry], error: String) {
        let current = logViewSignature(paths: paths, boundary: boundary)
        if let cached = result, signature == current { return cached }
        let fresh = structuredPreview(paths: paths, boundary: boundary)
        let shown = (entries: fresh.entries.filter(isShownOnScreen), error: fresh.error)
        signature = fresh.error.isEmpty ? current : nil
        result = fresh.error.isEmpty ? shown : nil
        return shown
    }
}

func structuredPreview(paths: [URL], boundary: URL) -> (entries: [DobbyLogEntry], error: String) {
    DiagnosticFiles.entries(paths: paths, boundary: boundary)
}
func logViewSignature(paths: [URL], boundary: URL) -> String {
    DiagnosticFiles.viewSignature(paths: paths, boundary: boundary)
}
func clearDiagnosticView(paths: [URL], boundary: URL) throws { try DiagnosticFiles.clearView(paths: paths, boundary: boundary) }

struct DobbyAutoUploadTarget: Equatable, Sendable {
    let owner: DobbyAutoFailureNotice.Owner
    let digest: String

    func matches(_ snapshot: DobbySessionSnapshot) -> Bool {
        snapshot.sessionID == owner.sessionID && snapshot.activationID == owner.activation &&
            snapshot.configured && snapshot.activeMode == "AUTO_SELECT" && snapshot.activeDigest == digest &&
            snapshot.digest == digest && snapshot.logsUploadAvailable &&
            snapshot.pendingTarget == nil && !snapshot.recovering && !snapshot.serviceRestorePending && !snapshot.failureAcknowledged &&
            (snapshot.state == "FAILED" && snapshot.isAutoExhaustion || ["PROBING", "PREPARING"].contains(snapshot.state))
    }
}

struct DobbyLogUploadAction {
    let available: Bool
    let sending: Bool
    let perform: @MainActor () -> Void
}

struct DobbyLogUploadOperation: Equatable {
    let id = UUID()
    let card: DobbyAutoFailureNotice.Owner?
}

struct DobbyAutoUploadFeedback {
    let operation: DobbyLogUploadOperation
    var result: DobbyUploadReference?
    var error: String
}

struct DobbyUploadPreparation: Decodable, Sendable {
    let reference: String
    let destination: URL
    let authorization: String
    let provider: String
    let maxBytes: Int64
    let timeoutSeconds: Int64

    private enum CodingKeys: String, CodingKey {
        case reference, destination, authorization, provider
        case maxBytes = "max_bytes"
        case timeoutSeconds = "timeout_seconds"
    }
}

struct DobbyUploadReference: Codable, Sendable {
    let reference: String
    let completed: Date
    let provider: String
}

extension DobbySessionViewModel {
    var showsLogUploadButton: Bool { uploading || snapshot.logsUploadAvailable }

    var showsAutoFailureDialog: Bool {
        autoFailureNotice.isOpen && visibleFailure.isEmpty && !vpnSetupExplanationVisible && pendingImport == nil
    }

    func fitLogEvents(_ heights: [UUID: CGFloat]) {
        if let fitted = logEventQueue?.fitted(to: heights) { logEventQueue = fitted }
    }

    func removeCurrentErrorNotice() { logEventQueue?.removeCurrentError() }
    func removeCurrentResultNotice() { logEventQueue?.removeCurrentResult() }

    var hasFooterUploadFeedback: Bool {
        uploadResult != nil || !uploadError.isEmpty || autoUploadFeedback(inDialog: false) != nil
    }

    var visibleUploadReference: String? {
        let inDialog = showsAutoFailureDialog
        return autoUploadFeedback(inDialog: inDialog)?.result?.reference ?? (inDialog ? nil : uploadResult?.reference)
    }

    func autoUploadFeedback(inDialog: Bool) -> DobbyAutoUploadFeedback? {
        guard inDialog == showsAutoFailureDialog, let feedback = autoUploadOutcome,
              feedback.operation.card == autoFailureNotice.uploadFeedbackOwner,
              feedback.result != nil || !feedback.error.isEmpty else { return nil }
        return feedback
    }

    func closeAutoUploadFeedback(for operation: DobbyLogUploadOperation, result: Bool) {
        guard autoUploadOutcome?.operation == operation else { return }
        if result { autoUploadOutcome?.result = nil } else { autoUploadOutcome?.error = "" }
    }

    /// A confirmed ordinary upload is shown above the logs and recorded once.
    func finishUpload(_ result: DobbyUploadReference) {
        uploadResult = result
        recordUploadResult(result)
    }

    func recordUploadResult(_ result: DobbyUploadReference) {
        recordDiagnostic("reference=\(result.reference) address=\(result.provider) " +
                         "completed=\(ISO8601DateFormatter().string(from: result.completed))",
                         event: "ui.logs_upload", level: "INFO")
    }

    func closeUploadResult() {
        removeCurrentResultNotice()
        uploadResult = nil
    }

    /// Posts "Logs uploaded <number>" once per upload, while its line is shown and only when
    /// it can be heard: the app is active and no error dialog, import confirmation or iOS VPN
    /// setup explanation hides the window. Otherwise it waits and is posted when they close.
    func announceUpload(audible: Bool, post: (String) -> Void) {
        let hidden = !visibleFailure.isEmpty || pendingImport != nil || vpnSetupExplanationVisible
        guard audible, !hidden, let reference = visibleUploadReference, reference != announcedUploadReference else { return }
        announcedUploadReference = reference
        post("Logs uploaded \(reference)")
    }
    func dismissUploadError() {
        removeCurrentErrorNotice()
        uploadError = ""
    }
}

/// The "latest upload" result shared with dobby-cli on macOS: `<ui log>.upload`, JSON
/// `{"reference","time","provider"}` (the file and format `dobby-cli logs upload` writes and
/// `dobby-cli logs` reads). The window only writes it; it shows a number once, right after the upload.
enum DobbyLatestUploadFile {
    private struct Record: Codable { let reference: String; let time: String; let provider: String }

    static func url(forLog uiLog: URL) -> URL { URL(fileURLWithPath: uiLog.path + ".upload") }

    static func write(_ upload: DobbyUploadReference, forLog uiLog: URL) throws {
        let destination = url(forLog: uiLog)
        let directory = destination.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        let data = try JSONEncoder().encode(Record(reference: upload.reference, time: formatter.string(from: upload.completed), provider: upload.provider))
        let temporary = directory.appendingPathComponent(".upload-preference-" + UUID().uuidString)
        guard FileManager.default.createFile(atPath: temporary.path, contents: data, attributes: [.posixPermissions: 0o600]) else {
            throw CocoaError(.fileWriteUnknown)
        }
        if Darwin.rename(temporary.path, destination.path) != 0 {
            let code = errno
            try? FileManager.default.removeItem(at: temporary)
            throw POSIXError(POSIXErrorCode(rawValue: code) ?? .EIO)
        }
    }
}

private final class DobbyNoUploadRedirect: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

/// Session configuration for uploads started by the view model; tests replace it to inject a URLProtocol.
var uploadSessionConfiguration: () -> URLSessionConfiguration = { .ephemeral }

/// A file-backed, single-attempt upload. Tests can inject URLProtocol through configuration.
func uploadDiagnostics(_ preparation: DobbyUploadPreparation, file: URL,
                       configuration: URLSessionConfiguration = uploadSessionConfiguration()) async throws {
    guard preparation.timeoutSeconds > 0 else {
        throw DobbyClientError.diagnostics("The upload preparation returned an invalid transfer duration")
    }
    let timeout = TimeInterval(preparation.timeoutSeconds)
    let size = try file.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0
    configuration.timeoutIntervalForRequest = timeout
    configuration.timeoutIntervalForResource = timeout
    let session = URLSession(configuration: configuration, delegate: DobbyNoUploadRedirect(), delegateQueue: nil)
    defer { session.invalidateAndCancel() }
    var request = URLRequest(url: preparation.destination)
    request.httpMethod = "PUT"
    request.setValue(String(size), forHTTPHeaderField: "Content-Length")
    request.setValue("application/gzip", forHTTPHeaderField: "Content-Type")
    request.setValue("*", forHTTPHeaderField: "If-None-Match")
    if !preparation.authorization.isEmpty { request.setValue(preparation.authorization, forHTTPHeaderField: "Authorization") }
    let (_, response) = try await session.upload(for: request, fromFile: file)
    guard let http = response as? HTTPURLResponse, http.statusCode == 201 else {
        let status = (response as? HTTPURLResponse).map { String($0.statusCode) } ?? "unknown"
        throw DobbyClientError.diagnostics("Log upload was not confirmed (HTTP \(status))")
    }
}

/// A process-shared lease keeps a live attachment out of startup cleanup.
final class DobbyUploadDirectory {
    let url: URL
    private let descriptor: Int32
    private static let gatePath = FileManager.default.temporaryDirectory.appendingPathComponent("DobbyVPN-upload.lock").path

    private static func withGate<T>(_ body: () throws -> T) throws -> T {
        let fd = Darwin.open(gatePath, O_CREAT | O_RDWR | O_CLOEXEC, 0o600)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        defer { Darwin.close(fd) }
        guard flock(fd, LOCK_EX) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        defer { flock(fd, LOCK_UN) }
        return try body()
    }

    static func removeAbandoned() throws {
        try withGate {
            let files = try FileManager.default.contentsOfDirectory(at: FileManager.default.temporaryDirectory, includingPropertiesForKeys: nil)
            var errors: [String] = []
            for directory in files where directory.lastPathComponent.hasPrefix("DobbyVPN-upload-") {
                let path = directory.appendingPathComponent(".lease").path
                let fd = Darwin.open(path, O_CREAT | O_RDWR | O_CLOEXEC | O_NOFOLLOW, 0o600)
                if fd < 0 { errors.append("Open upload lease \(path): errno=\(errno)"); continue }
                if flock(fd, LOCK_EX | LOCK_NB) == 0 {
                    do { try FileManager.default.removeItem(at: directory) }
                    catch { errors.append("Remove abandoned upload \(directory.path): \(String(reflecting: error))") }
                    flock(fd, LOCK_UN)
                } else if errno != EWOULDBLOCK {
                    errors.append("Lock upload lease \(path): errno=\(errno)")
                }
                Darwin.close(fd)
            }
            if !errors.isEmpty { throw DobbyClientError.diagnostics(errors.joined(separator: "\n")) }
        }
    }

    init() throws {
        let result: (URL, Int32) = try Self.withGate {
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent("DobbyVPN-upload-" + UUID().uuidString, isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
            do {
                let fd = Darwin.open(directory.appendingPathComponent(".lease").path, O_CREAT | O_EXCL | O_RDWR | O_CLOEXEC | O_NOFOLLOW, 0o600)
                guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                guard flock(fd, LOCK_EX) == 0 else {
                    let cause = errno
                    Darwin.close(fd)
                    throw POSIXError(.init(rawValue: cause) ?? .EIO)
                }
                return (directory, fd)
            } catch {
                let original = error
                do { try FileManager.default.removeItem(at: directory) }
                catch { throw DobbyClientError.diagnostics("\(String(reflecting: original))\nRemove upload directory: \(String(reflecting: error))") }
                throw original
            }
        }
        url = result.0
        descriptor = result.1
    }

    func remove() throws {
        defer { flock(descriptor, LOCK_UN); Darwin.close(descriptor) }
        try Self.withGate { try FileManager.default.removeItem(at: url) }
    }
}

// The session view model's UI-diagnostic writers live here with the rest of the
// shared diagnostics code so the view model file stays within its length limit.
private let logSizeEntryBucket = 50
private let logSizeCharacterBucket = 16_384

/// "doBBYVPN <version> · <first 8 characters of the commit>"; the commit is left out
/// when the build carries none ("" or "N/A").
func dobbyBuildLine(version: String, sourceCommit: String) -> String {
    let commit = sourceCommit == "N/A" ? "" : String(sourceCommit.prefix(8))
    return ["doBBYVPN \(version)", commit].filter { !$0.isEmpty }.joined(separator: " · ")
}

extension DobbySessionViewModel {
    /// The version line under the log buttons.
    var buildLine: String { dobbyBuildLine(version: client.version, sourceCommit: client.sourceCommit) }

    func recordAppStarted() {
        recordDiagnostic("app started · " + buildLine, event: "app.started", level: "INFO")
    }

    func recordError(_ message: String) {
        recordDiagnostic(message)
    }

    /// Ties a UI hang to the rendered log load: one DEBUG record at launch and at
    /// each bucket change of the rendered size. The record is DEBUG, so the log
    /// view's own filter keeps it out of the measured set, and it never refreshes
    /// the view. One write displaces about two records from the 131 072-byte
    /// window, far less than one bucket, so an emission cannot change the size it
    /// reports or start the next write — not on a refresh and not on the timer.
    func recordLogViewSize(_ entries: [DobbyLogEntry]) {
        let characters = entries.reduce(0) { $0 + $1.message.utf16.count }
        let buckets = "\(entries.count / logSizeEntryBucket) \(characters / logSizeCharacterBucket)"
        guard buckets != lastLoggedLogSizeBuckets else { return }
        lastLoggedLogSizeBuckets = buckets
        recordDiagnostic("entries=\(entries.count) characters=\(characters)",
                         event: "ui.log_view_size", level: "DEBUG", refresh: false)
    }

    func recordDiagnostic(
        _ message: String,
        event: String = "ui.failure",
        level: String = "ERROR",
        refresh: Bool = true
    ) {
        let path = client.uiDiagnosticPath
        logWorker.async { [weak self] in
            do {
                try appendUIDiagnostic(message, to: path, event: event, level: level)
                Task { @MainActor [weak self] in
                    guard let self, refresh, self.logsVisible else { return }
                    self.refreshLogs()
                }
            } catch {
                #if os(iOS)
                if let category = iosUIDiagnosticStorageFullCategory(for: error) {
                    try? FileHandle.standardError.write(contentsOf: Data((category + "\n").utf8))
                    DispatchQueue.main.async { [weak self] in self?.reportUIDiagnosticStorageFull() }
                    return
                }
                #endif
                var failure = "UI diagnostic write failed: \(DobbyDiagnosticRedaction.redact(String(reflecting: error)))\nOriginal diagnostic: \(DobbyDiagnosticRedaction.redact(message))"
                do { try FileHandle.standardError.write(contentsOf: Data((failure + "\n").utf8)) } catch {
                    failure += "\nStderr write failed: \(DobbyDiagnosticRedaction.redact(String(reflecting: error)))"
                }
                Task { @MainActor [weak self] in self?.reportUIDiagnosticFailure(failure) }
            }
        }
    }

    func recordLogsShare(kind: String, phase: String, context: String = "") {
        recordDiagnostic("kind=\(kind) phase=\(phase)\(context.isEmpty ? "" : " " + context)",
                         event: "ui.logs_share", level: "INFO")
    }
}

/// The backend protocol currently identifies preparation reasons by code and
/// message. Only known pairs may influence the guidance or UI diagnostics.
struct DobbyUploadRefusal: LocalizedError, Sendable {
    static let unconfirmedAutoRecipient = Self(
        safeCode: "AUTO_RECIPIENT_UNCONFIRMED", guidance: "Couldn't confirm the original provider. Use Share."
    )
    private static let configurationChanged = "The configuration changed while logs were being prepared."

    let code: String
    let appleMessage: String
    let allowsAutoSendRetry: Bool
    var errorDescription: String? { "\(appleMessage) (\(code))" }

    private init(safeCode: String, guidance: String, allowsAutoSendRetry: Bool = false) {
        code = safeCode
        appleMessage = guidance
        self.allowsAutoSendRetry = allowsAutoSendRetry
    }

    init(code: String, message: String) {
        let unconfigured = "The VPN service hasn't loaded the configuration yet, so logs weren't uploaded. Try again later"
        let noEndpoint = "Log upload isn't available for this configuration."
        switch (code, message) {
        case ("NOT_CONFIGURED", unconfigured + ", or export logs to share them."):
            self.init(safeCode: code, guidance: unconfigured + ", or use Share.")
        case ("CONFLICT", noEndpoint + " Export logs to share them."):
            self.init(safeCode: code, guidance: noEndpoint + " Use Share.")
        case ("CONFLICT", Self.configurationChanged + " Try again."):
            self.init(safeCode: code, guidance: Self.configurationChanged + " Try again.")
        case ("INVALID_ARGUMENT", "diagnostics archive exceeds upload size limit"):
            self.init(safeCode: code, guidance: "The diagnostics archive exceeds the upload size limit. Use Share.",
                      allowsAutoSendRetry: true)
        case ("INVALID_ARGUMENT", "diagnostics archive is empty"):
            self.init(safeCode: code, guidance: "The diagnostics archive is empty. Use Share.", allowsAutoSendRetry: true)
        case ("INTERNAL", "accepted log endpoint is invalid"):
            self.init(safeCode: code, guidance: "The configured log upload endpoint is invalid. Use Share.")
        case ("PROVIDER_INACTIVE", _):
            self.init(safeCode: code, guidance: "The VPN service isn't available to prepare the upload. Use Share.")
        case ("NO_NETWORK", _):
            self.init(safeCode: code, guidance: "No network is available for log upload. Use Share.")
        default:
            self.init(safeCode: "PREPARE_FAILED", guidance: "Couldn't prepare the logs for upload. Use Share.")
        }
    }

    var autoMessage: String {
        if code == "CONFLICT" && appleMessage == Self.configurationChanged + " Try again." {
            return Self.configurationChanged + " Use Share."
        }
        return appleMessage
    }
}
