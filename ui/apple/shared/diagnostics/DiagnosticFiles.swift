import CoreFoundation
import Darwin
import Foundation
import zlib

public enum LogHighlight: Equatable, Sendable {
    case neutral
    case connected
    case warning
    case error

    private static let recognizedStates: Set<String> = [
        "IDLE", "CONFIGURED", "PROBING", "PREPARING", "CONNECTED", "STOPPING", "FAILED",
    ]

    public static func classify(
        level: String, event: String?, category: String?, message: String,
        state: String?, recovering: Bool?, failureCode: String?
    ) -> LogHighlight {
        let normalizedLevel = level.uppercased()
        if normalizedLevel == "RAW" || normalizedLevel == "DEBUG" || normalizedLevel == "TRACE" ||
            event == "stderr.capture" { return .neutral }
        let sessionTransition = event == "log.message" && category == "SESSION" &&
            message == "[SESSION] session state changed"
        if sessionTransition {
            if state == "FAILED" { return .error }
            if recovering == true, let state, recognizedStates.contains(state) { return .warning }
        }
        if ["ERROR", "FATAL", "PANIC"].contains(normalizedLevel) { return .error }
        if ["WARN", "WARNING"].contains(normalizedLevel) { return .warning }
        if normalizedLevel == "INFO" && event == "log.message" && category == "SESSION" &&
            (message == "[SESSION] automatic retry scheduled" || message == "[SESSION] automatic retry started") {
            return .warning
        }
        if normalizedLevel == "INFO" && sessionTransition && state == "CONNECTED" &&
            recovering == false && (failureCode == nil || failureCode == "") {
            return .connected
        }
        return .neutral
    }

    public static func forLevel(_ level: String) -> LogHighlight {
        switch level.uppercased() {
        case "ERROR", "FATAL", "PANIC": return .error
        case "WARN", "WARNING": return .warning
        default: return .neutral
        }
    }
}

/// The attempt a Swift-side stage record belongs to: 32 lowercase hex
/// characters, minted per user command and never persisted.
public enum DiagnosticsAttempt {
    private static let lock = NSLock()
    private static var value = fresh()

    public static var current: String {
        lock.lock()
        defer { lock.unlock() }
        return value
    }

    /// Starts a new attempt and returns its identity.
    @discardableResult
    public static func reset() -> String {
        lock.lock()
        defer { lock.unlock() }
        value = fresh()
        return value
    }

    /// Installs an identity supplied by the caller (the provider receives it
    /// with the command so app and provider records correlate).
    public static func adopt(_ supplied: String) {
        guard supplied.count == 32,
              supplied.allSatisfy({ ("0"..."9").contains($0) || ("a"..."f").contains($0) }) else { return }
        lock.lock()
        defer { lock.unlock() }
        value = supplied
    }

    private static func fresh() -> String {
        UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
    }
}

public enum DiagnosticFiles {
    public static let threshold: UInt64 = 150_000_000
    private static let processLock = NSLock()
    private static let runID = UUID().uuidString
    private static var sequence: UInt64 = 0

    public struct Failure: Error, CustomStringConvertible {
        public let description: String
        init(_ message: String) { description = message }
    }

    // Capture occurrence time before waiting for the writer lock.
    public static func append(
        _ message: String, event: String, level: String, source: String, to path: URL,
        fields: [String: Any] = [:], rotating: Bool = true,
        flattenFields: Bool = false, timestampDate: Date = Date()
    ) throws {
        let safeMessage = DobbyDiagnosticRedaction.redact(message)
        let safeFields = fields.mapValues { redactValue($0) }
        processLock.lock()
        defer { processLock.unlock() }
        try FileManager.default.createDirectory(at: path.deletingLastPathComponent(), withIntermediateDirectories: true)
        try withLock(path, writing: true) {
            sequence += 1
#if DEBUG
            let configuration = "Debug"
#else
            let configuration = "Release"
#endif
            let record: [String: Any] = [
                "schema": "dobby.log/v1", "timestamp": ISO8601DateFormatter().string(from: timestampDate),
                "source": source, "level": level, "event": event, "message": safeMessage,
                "process_id": ProcessInfo.processInfo.processIdentifier, "run_id": runID, "process_sequence": sequence,
                "build": ["version": Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "development",
                          "commit": Bundle.main.infoDictionary?["DobbySourceCommit"] as? String ?? "N/A",
                          "configuration": configuration, "platform": ProcessInfo.processInfo.operatingSystemVersionString],
            ]
            var recordWithFields = record
            if !safeFields.isEmpty {
                if flattenFields { recordWithFields.merge(safeFields) { _, new in new } }
                else { recordWithFields["fields"] = safeFields }
            }
            var data = try JSONSerialization.data(withJSONObject: recordWithFields)
            data.append(0x0A)
            if rotating {
                if try size(path) >= threshold { try rotate(path) }
            }
            try withFile(try open(path, flags: O_WRONLY | O_CREAT | O_APPEND)) { try $0.write(contentsOf: data) }
        }
    }

    private static func redactValue(_ value: Any) -> Any {
        switch value {
        case let text as String: return DobbyDiagnosticRedaction.redact(text)
        case let map as [String: Any]: return map.mapValues { redactValue($0) }
        case let list as [Any]: return list.map(redactValue)
        default: return value
        }
    }

    private static func previous(_ path: URL) -> URL { URL(fileURLWithPath: path.path + ".previous") }

    private static func open(_ path: URL, flags: Int32) throws -> FileHandle {
        let descriptor = Darwin.open(path.path, flags | O_CLOEXEC | O_NOFOLLOW, 0o600)
        guard descriptor >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        let file = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        var info = stat()
        guard fstat(descriptor, &info) == 0, info.st_mode & mode_t(S_IFMT) == mode_t(S_IFREG) else {
            let error = Failure("Diagnostic input is not a regular file: \(path.path); errno=\(errno)")
            do { try file.close() } catch let cleanup { throw Failure("\(error)\nClose: \(String(reflecting: cleanup))") }
            throw error
        }
        return file
    }

    private static func withFile<T>(_ file: FileHandle, _ body: (FileHandle) throws -> T) throws -> T {
        let value: T
        do { value = try body(file) } catch {
            let original = error
            do { try file.close() } catch { throw Failure("\(String(reflecting: original))\nClose: \(String(reflecting: error))") }
            throw original
        }
        try file.close()
        return value
    }

    private static func withLock<T>(_ path: URL, writing: Bool, _ body: () throws -> T) throws -> T {
        let lock: FileHandle
        do { lock = try open(URL(fileURLWithPath: path.path + ".lock"), flags: writing ? O_CREAT | O_RDWR : O_RDONLY) }
        catch let error as POSIXError where !writing && error.code == .ENOENT { return try body() }
        return try withFile(lock) { file in
            // flock locks independent open file descriptions even when Go and
            // Swift share a process. Closing this handle releases the lock.
            while flock(file.fileDescriptor, writing ? LOCK_EX : LOCK_SH) != 0 {
                if errno != EINTR { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            }
            return try body()
        }
    }

    private static func size(_ path: URL) throws -> UInt64 {
        do { return try withFile(open(path, flags: O_RDONLY)) { try $0.seekToEnd() } }
        catch let error as POSIXError where error.code == .ENOENT { return 0 }
    }

    private static func remove(_ path: URL) throws {
        if unlink(path.path) != 0 && errno != ENOENT { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
    }

    private static func move(_ from: URL, _ to: URL) throws {
        guard rename(from.path, to.path) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
    }

    private static func rotate(_ path: URL) throws { try move(path, previous(path)) }


    private struct Input { let path: URL; let file: FileHandle; let length: UInt64 }

    private static func capture(_ paths: [URL], issues: inout [String]) -> [Input] {
        processLock.lock()
        defer { processLock.unlock() }
        var inputs: [Input] = []
        for path in paths {
            do {
                try withLock(path, writing: false) {
                    for name in [previous(path), path] {
                        do {
                            let file = try open(name, flags: O_RDONLY)
                            do {
                                let length = try file.seekToEnd()
                                try file.seek(toOffset: 0)
                                inputs.append(Input(path: name, file: file, length: length))
                            } catch {
                                let original = error
                                do { try file.close() } catch { issues.append(issue(name, error)) }
                                throw original
                            }
                        } catch let error as POSIXError where error.code == .ENOENT { continue }
                        catch { issues.append(issue(name, error)) }
                    }
                }
            } catch { issues.append(issue(path, error)) }
        }
        return inputs
    }

    private static func issue(_ path: URL, _ error: Error) -> String {
        DobbyDiagnosticRedaction.redact("\(path.path): \(String(reflecting: error))")
    }

    public struct Entry: Identifiable, Equatable, Sendable {
        public let id: String
        public let timestamp: String
        public let level: String
        public let source: String
        public let message: String
        public let raw: String
        public let date: Date?
        public let highlight: LogHighlight?

        public init(
            id: String, timestamp: String, level: String, source: String,
            message: String, raw: String, date: Date?, highlight: LogHighlight? = nil
        ) {
            self.id = id
            self.timestamp = timestamp
            self.level = level
            self.source = source
            self.message = message
            self.raw = raw
            self.date = date
            self.highlight = highlight
        }
    }

    private static func identity(_ file: FileHandle) throws -> String {
        var info = stat()
        guard fstat(file.fileDescriptor, &info) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        return "\(info.st_dev):\(info.st_ino)"
    }

    public static func clearView(paths: [URL], boundary: URL) throws {
        var issues: [String] = []
        let inputs = capture(paths, issues: &issues)
        var offsets: [String: UInt64] = [:]
        for input in inputs {
            do { try withFile(input.file) { offsets[try identity($0)] = input.length } }
            catch { issues.append(String(reflecting: error)) }
        }
        guard issues.isEmpty else { throw Failure(issues.joined(separator: "\n")) }
        try FileManager.default.createDirectory(at: boundary.deletingLastPathComponent(), withIntermediateDirectories: true)
        try JSONEncoder().encode(offsets).write(to: boundary, options: .atomic)
    }

    /// A cheap fingerprint of everything `entries(paths:boundary:)` reads: for every
    /// current and previous input and for the viewing boundary, fingerprint file
    /// identity, content and access metadata without reading file contents. Access
    /// time is excluded so reading unchanged logs does not invalidate the cache.
    public static func viewSignature(paths: [URL], boundary: URL) -> String {
        var parts: [String] = []
        for url in paths.flatMap({ [previous($0), $0] }) + [boundary] {
            var info = stat()
            // Inputs are opened with O_NOFOLLOW; the viewing boundary is read
            // through Foundation and therefore follows a symlink if present.
            let status = url == boundary ? stat(url.path, &info) : lstat(url.path, &info)
            if status == 0 {
                parts.append("\(url.path):\(info.st_dev):\(info.st_ino):\(info.st_size):" +
                    "\(info.st_mtimespec.tv_sec).\(info.st_mtimespec.tv_nsec):" +
                    "\(info.st_ctimespec.tv_sec).\(info.st_ctimespec.tv_nsec):" +
                    "\(info.st_mode):\(info.st_uid):\(info.st_gid)")
            } else {
                parts.append("\(url.path):absent:errno=\(errno)")
            }
        }
        return parts.joined(separator: "|")
    }

    public static func entries(paths: [URL], boundary: URL) -> (entries: [Entry], error: String) {
        var issues: [String] = []
        var offsets: [String: UInt64] = [:]
        do {
            if FileManager.default.fileExists(atPath: boundary.path) { offsets = try JSONDecoder().decode([String: UInt64].self, from: Data(contentsOf: boundary)) }
        } catch { return ([], "Viewing boundary: \(String(reflecting: error))") }
        var entries: [Entry] = []
        for input in capture(paths, issues: &issues) {
            do {
                try withFile(input.file) { file in
                    let id = try identity(file)
                    let cleared = min(offsets[id] ?? 0, input.length)
                    let start = max(cleared, input.length > 131_072 ? input.length - 131_072 : 0)
                    try file.seek(toOffset: start > 0 ? start - 1 : 0)
                    var data = try file.read(upToCount: 131_073) ?? Data()
                    var position = start
                    if start > 0 {
                        let atBoundary = data.first == 10
                        if !data.isEmpty { data.removeFirst() }
                        if !atBoundary {
                            if let newline = data.firstIndex(of: 10) {
                                position += UInt64(data.distance(from: data.startIndex, to: newline) + 1)
                                data = Data(data[data.index(after: newline)...])
                            } else { return }
                        }
                    }
                    // The producer may still be writing the final UTF-8 character.
                    if let lead = data.lastIndex(where: { $0 & 0xC0 != 0x80 }) {
                        let byte = data[lead]
                        let expected = byte >= 0xF0 && byte <= 0xF4 ? 4 : byte >= 0xE0 && byte <= 0xEF ? 3 : byte >= 0xC2 && byte <= 0xDF ? 2 : 1
                        if data.distance(from: lead, to: data.endIndex) < expected { data.removeSubrange(lead...) }
                    }
                    let stream = friendlyStream(input.path.lastPathComponent)
                    let lines = String(decoding: data, as: UTF8.self).split(separator: "\n", omittingEmptySubsequences: false)
                    for (index, line) in lines.enumerated() {
                        let raw = String(line)
                        defer { position += UInt64(raw.utf8.count + 1) }
                        if raw.isEmpty { continue }
                        // A growing JSON record is held until its newline arrives.
                        if index == lines.count - 1 && raw.hasPrefix("{") { continue }
                        entries.append(parseEntry(raw, id: "\(id):\(position)", stream: stream))
                    }
                }
            } catch { issues.append("\(input.path.path): \(String(reflecting: error))") }
        }
        let datedPositions = entries.indices.filter { entries[$0].date != nil }
        let datedEntries = datedPositions.map { entries[$0] }.enumerated().sorted { lhs, rhs in
            guard let left = lhs.element.date, let right = rhs.element.date else { return lhs.offset < rhs.offset }
            return left == right ? lhs.offset < rhs.offset : left < right
        }.map(\.element)
        var ordered = entries
        for (position, entry) in zip(datedPositions, datedEntries) { ordered[position] = entry }
        return (ordered, issues.joined(separator: "\n"))
    }

    public static func friendlyStream(_ name: String) -> String {
        let name = name.replacingOccurrences(of: ".previous", with: "")
        if name.contains("stderr") { return name.contains("tunnel") ? "Tunnel stderr" : "Backend stderr" }
        if name.contains("ui") || name.contains("app") { return "App" }
        if name.contains("tunnel") { return "Tunnel" }
        return "Backend"
    }

    private static func strictBoolean(_ value: Any?) -> Bool? {
        guard let value else { return nil }
        if let number = value as? NSNumber, CFGetTypeID(number) == CFBooleanGetTypeID() {
            return number.boolValue
        }
        return nil
    }

    public static func parseEntry(_ raw: String, id: String, stream: String) -> Entry {
        guard let data = raw.data(using: .utf8),
              let value = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return Entry(id: id, timestamp: "", level: "RAW", source: stream, message: raw, raw: raw, date: nil,
                         highlight: .neutral)
        }
        let hasTimestamp = !(value["timestamp"] as? String ?? "").isEmpty
        let hasStructuredMessage = value["message"] is String || value["event"] is String
        guard hasTimestamp && hasStructuredMessage else {
            return Entry(id: id, timestamp: "", level: "RAW", source: stream, message: raw, raw: raw, date: nil,
                         highlight: .neutral)
        }
        let timestamp = value["timestamp"] as? String ?? ""
        let date = LogTimestampParser.shared.date(from: timestamp)
        let eventName = value["event"] as? String
        let capture = eventName == "stderr.capture"
        let level = capture ? "INFO" : (value["level"] as? String ?? "INFO").uppercased()
        let message = capture ? "Stderr capture initialized" : value["message"] as? String ?? raw
        let failureCodeValue = value["failure_code"]
        let failureCodeValid = failureCodeValue == nil || failureCodeValue is String
        let highlight = failureCodeValid
            ? LogHighlight.classify(level: level, event: eventName, category: value["category"] as? String,
                                    message: message, state: value["state"] as? String,
                                    recovering: strictBoolean(value["recovering"]),
                                    failureCode: failureCodeValue as? String)
            : LogHighlight.forLevel(level)
        return Entry(id: id, timestamp: timestamp, level: level,
                     source: stream + ((value["source"] as? String).map { " · " + $0 } ?? ""),
                     message: message, raw: raw, date: date, highlight: highlight)
    }

    public static func export(paths: [URL], to path: URL, header: String, checkCancellation: () throws -> Void = {}) throws -> String {
        var issues: [String] = []
        let inputs = capture(paths, issues: &issues)
        var compressor: gzFile?
        var created = false
        var failed = false
        do {
            let descriptor = Darwin.open(path.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0o600)
            guard descriptor >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
            created = true
            compressor = gzdopen(descriptor, "wb")
            guard let compressor else {
                let cause = errno
                guard Darwin.close(descriptor) == 0 else { throw Failure("Create gzip errno=\(cause); close errno=\(errno)") }
                throw Failure("Create gzip errno=\(cause)")
            }
            try writeGzip(Data(header.utf8), to: compressor)
            for input in inputs {
                try checkCancellation()
                try writeGzip(Data("\n--- \(input.path.lastPathComponent) ---\n".utf8), to: compressor)
                var redactor = DiagnosticRecordRedactor { try writeGzip($0, to: compressor) }
                var remaining = input.length
                while remaining > 0 {
                    try checkCancellation()
                    let data: Data
                    do {
                        data = try input.file.read(upToCount: Int(min(65_536, remaining))) ?? Data()
                        guard !data.isEmpty else { throw Failure("Log shortened during export") }
                    } catch {
                        issues.append(issue(input.path, error))
                        break
                    }
                    try redactor.write(data, checkCancellation: checkCancellation)
                    remaining -= UInt64(data.count)
                }
                try redactor.finish(checkCancellation: checkCancellation)
            }
        } catch { failed = true; issues.insert(DobbyDiagnosticRedaction.redact(String(reflecting: error)), at: 0) }
        for input in inputs {
            do { try input.file.close() } catch { issues.append(issue(input.path, error)) }
        }
        if let compressor {
            if !failed && !issues.isEmpty {
                do { try writeGzip(Data("\nCollection errors\n\(issues.joined(separator: "\n"))\n".utf8), to: compressor) }
                catch { failed = true; issues.append(DobbyDiagnosticRedaction.redact(String(reflecting: error))) }
            }
            let result = gzclose(compressor)
            if result != Z_OK { failed = true; issues.append("Close gzip failed: zlib=\(result), errno=\(errno)") }
        }
        if failed {
            if created { do { try remove(path) } catch { issues.append(issue(path, error)) } }
            throw Failure(issues.joined(separator: "\n"))
        }
        return issues.joined(separator: "\n")
    }

    private static func writeGzip(_ data: Data, to output: gzFile) throws {
        try data.withUnsafeBytes { bytes in
            guard let base = bytes.baseAddress else { return }
            var offset = 0
            while offset < bytes.count {
                let count = min(65_536, bytes.count - offset)
                guard gzwrite(output, base.advanced(by: offset), UInt32(count)) == Int32(count) else {
                    var code: Int32 = 0
                    let message = gzerror(output, &code).map { String(cString: $0) } ?? "gzip write failed"
                    throw Failure("\(message); zlib=\(code), errno=\(errno)")
                }
                offset += count
            }
        }
    }
}

private struct DiagnosticRecordRedactor {
    private static let lf = Data([0x0A])
    private static let crlf = Data([0x0D, 0x0A])

    private var pending = Data()
    private let output: (Data) throws -> Void

    init(write output: @escaping (Data) throws -> Void) {
        self.output = output
    }

    mutating func write(_ data: Data, checkCancellation: () throws -> Void) throws {
        var start = data.startIndex
        var index = data.startIndex
        while index < data.endIndex {
            if data[index] == 0x0A {
                try checkCancellation()
                if pending.isEmpty {
                    try emit(data[start..<index])
                } else {
                    pending.append(contentsOf: data[start..<index])
                    let record = pending
                    pending = Data()
                    try emit(record)
                }
                start = data.index(after: index)
            }
            index = data.index(after: index)
        }
        if start < data.endIndex { pending.append(contentsOf: data[start..<data.endIndex]) }
    }

    mutating func finish(checkCancellation: () throws -> Void) throws {
        guard !pending.isEmpty else { return }
        let record = pending
        pending = Data()
        try checkCancellation()
        try output(DobbyDiagnosticRedaction.redactRecord(record))
    }

    private func emit(_ record: Data) throws {
        let crlf = record.last == 0x0D
        let content = crlf ? record[record.startIndex..<record.index(before: record.endIndex)] : record
        try output(DobbyDiagnosticRedaction.redactRecord(content))
        try output(crlf ? Self.crlf : Self.lf)
    }
}

/// Parses log timestamps with two shared formatters. Creating an
/// `ISO8601DateFormatter` per record dominated the cost of refreshing the log
/// view, so they are built once and used under a lock.
final class LogTimestampParser: @unchecked Sendable {
    static let shared = LogTimestampParser()

    private let lock = NSLock()
    private let fractional: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter
    }()
    private let plain: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter
    }()

    func date(from timestamp: String) -> Date? {
        lock.lock()
        defer { lock.unlock() }
        return fractional.date(from: timestamp) ?? plain.date(from: timestamp)
    }
}

extension DiagnosticFiles {
    /// One lifecycle stage record with the same field vocabulary the Go stage
    /// records use. Rotation ownership is explicit: pass true only where Swift
    /// owns the destination (the macOS UI log); two rotation owners on one file
    /// would corrupt its generations. A failed write is reported to stderr and
    /// returned so a caller never treats a lost record as written.
    @discardableResult
    public static func stage(
        operation: String, stage: String, role: String, phase: String,
        result: String? = nil, elapsedMs: Int? = nil, attemptID: String? = nil,
        extraFields: [String: Any] = [:], to path: URL, rotating: Bool
    ) -> Bool {
        var fields: [String: Any] = [
            "operation": operation,
            "stage": stage,
            "role": role,
            "phase": phase,
            "attempt_id": attemptID ?? DiagnosticsAttempt.current,
        ]
        for (key, value) in extraFields { fields[key] = value }
        if let result, !result.isEmpty { fields["result"] = result }
        if let elapsedMs { fields["elapsed_ms"] = elapsedMs }
        // The export reader orders stage records by their top-level fields, the
        // same shape the Go records use, so flatten rather than nesting under
        // "fields" as ordinary native records do.
        do {
            try append("stage \(operation) \(stage)", event: "lifecycle.stage", level: "INFO",
                       source: role, to: path, fields: fields, rotating: rotating, flattenFields: true)
            return true
        } catch {
            let message = "stage record write failed path=\(path.path): \(String(reflecting: error))\n"
            do { try FileHandle.standardError.write(contentsOf: Data(message.utf8)) }
            catch { /* The caller still receives the original write failure. */ }
            return false
        }
    }

    /// Monotonic seconds; the same clock the app's transport budget uses.
    public static func monotonicNow() -> TimeInterval { ProcessInfo.processInfo.systemUptime }

    /// Elapsed milliseconds from a monotonic start.
    public static func elapsedMs(since start: TimeInterval) -> Int {
        Int(((ProcessInfo.processInfo.systemUptime - start) * 1000).rounded())
    }
}
