import Darwin
import Foundation
import zlib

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
    private static var initialized = Set<String>()
    private static let runID = UUID().uuidString
    private static var sequence: UInt64 = 0

    public struct Failure: Error, CustomStringConvertible {
        public let description: String
        init(_ message: String) { description = message }
    }

    // Capture occurrence time before waiting for the writer lock.
    public static func append(
        _ message: String, event: String, level: String, source: String, to path: URL,
        fields: [String: Any] = [:], rotating: Bool = true, legacyDesktop: Bool = false, legacyExcludedPaths: [String] = [], legacyHome: URL? = nil,
        flattenFields: Bool = false, timestampDate: Date = Date()
    ) throws {
        processLock.lock()
        defer { processLock.unlock() }
        try FileManager.default.createDirectory(at: path.deletingLastPathComponent(), withIntermediateDirectories: true)
        // A migration that fails before its commit marker exists must not stop the record from being written
        // (the error is thrown after the write). Any other failure throws before writing, as before.
        var migrationError: Error?
        try withLock(path, writing: true) {
#if os(macOS)
            if rotating && !initialized.contains(path.path) {
                let home = legacyHome ?? FileManager.default.homeDirectoryForCurrentUser
                let configured = ProcessInfo.processInfo.environment["DOBBY_UI_LOG_PATH"].flatMap { $0.isEmpty ? nil : $0 }
                    ?? home.appendingPathComponent("Library/Logs/DobbyVPN/ui_diagnostics.jsonl").path
                let ownsLegacy = legacyDesktop && (legacyHome != nil || path.standardizedFileURL.path == URL(fileURLWithPath: configured).standardizedFileURL.path)
                do {
                    try migrateDesktopLegacy(path, includeLegacy: ownsLegacy, excluding: legacyExcludedPaths, homeDirectory: home)
                    initialized.insert(path.path)
                } catch let failure as BeforeCommitFailure {
                    migrationError = failure.underlying
                }
            }
#endif
            sequence += 1
#if DEBUG
            let configuration = "Debug"
#else
            let configuration = "Release"
#endif
            let record: [String: Any] = [
                "schema": "dobby.log/v1", "timestamp": ISO8601DateFormatter().string(from: timestampDate),
                "source": source, "level": level, "event": event, "message": DiagnosticRedaction.text(message),
                "process_id": ProcessInfo.processInfo.processIdentifier, "run_id": runID, "process_sequence": sequence,
                "build": ["version": Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "development",
                          "commit": Bundle.main.infoDictionary?["DobbySourceCommit"] as? String ?? "N/A",
                          "configuration": configuration, "platform": ProcessInfo.processInfo.operatingSystemVersionString],
            ]
            var recordWithFields = record
            if !fields.isEmpty {
                if flattenFields { recordWithFields.merge(DiagnosticRedaction.fields(fields)) { _, new in new } }
                else { recordWithFields["fields"] = DiagnosticRedaction.fields(fields) }
            }
            var data = try JSONSerialization.data(withJSONObject: recordWithFields)
            data.append(0x0A)
            if rotating {
                if try size(path) >= threshold { try rotate(path) }
            }
            try withFile(try open(path, flags: O_WRONLY | O_CREAT | O_APPEND)) { try $0.write(contentsOf: data) }
        }
        if let migrationError { throw migrationError }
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

    private static func hasRecordAfterThreshold(_ path: URL, size: UInt64) throws -> Bool {
        guard size > threshold else { return false }
        return try withFile(open(path, flags: O_RDONLY)) { file in
            try file.seek(toOffset: threshold - 1)
            var remaining = size - threshold
            while remaining > 0 {
                let data = try file.read(upToCount: Int(min(remaining, 65_536))) ?? Data()
                guard !data.isEmpty else { return false }
                if data.contains(10) { return true }
                remaining -= UInt64(data.count)
            }
            return false
        }
    }

    private static func remove(_ path: URL) throws {
        if unlink(path.path) != 0 && errno != ENOENT { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
    }

    private static func move(_ from: URL, _ to: URL) throws {
        guard rename(from.path, to.path) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
    }

    private static func rotate(_ path: URL) throws { try move(path, previous(path)) }

#if os(macOS)
    private struct LegacySource: Codable, Equatable {
        let path: String
        let label: String
        private enum CodingKeys: String, CodingKey { case path = "Path", label = "Label" }
    }
    private struct LegacyCommit: Codable {
        let sources: [LegacySource]?
        let previous: Bool
        private enum CodingKeys: String, CodingKey { case sources = "Sources", previous = "Previous" }
        func encode(to encoder: Encoder) throws {
            var values = encoder.container(keyedBy: CodingKeys.self)
            if let sources { try values.encode(sources, forKey: .sources) }
            else { try values.encodeNil(forKey: .sources) }
            try values.encode(previous, forKey: .previous)
        }
    }

    private static func syncDirectory(_ url: URL) throws {
        let fd = Darwin.open(url.path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        defer { Darwin.close(fd) }
        guard fsync(fd) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
    }

    private static func readMigrationMarker(_ marker: URL) throws -> Data? {
        do {
            return try withFile(open(marker, flags: O_RDONLY | O_NONBLOCK)) { file in
                let limit = 1_048_576
                var data = Data()
                while data.count <= limit {
                    let chunk = try file.read(upToCount: min(65_536, limit + 1 - data.count)) ?? Data()
                    if chunk.isEmpty { break }
                    data.append(chunk)
                }
                guard data.count <= limit else { throw Failure("Diagnostic migration marker exceeds size limit") }
                return data
            }
        } catch let error as POSIXError where error.code == .ENOENT {
            return nil
        }
    }

    private static func finishCommittedMigration(
        _ commit: LegacyCommit, destination path: URL, stage: URL, marker: URL, expectedSources: [LegacySource]
    ) throws {
        guard commit.sources == nil || commit.sources == expectedSources else { throw Failure("Legacy migration sources changed during recovery") }
        for isPrevious in [true, false] {
            let destination = isPrevious ? previous(path) : path
            let staged = isPrevious ? previous(stage) : stage
            if isPrevious && !commit.previous { try remove(destination); continue }
            if FileManager.default.fileExists(atPath: staged.path) { try move(staged, destination) }
            try syncDirectory(path.deletingLastPathComponent())
        }
        // A missing staged file is valid only if an earlier attempt already
        // published a regular destination. Never discard inputs otherwise.
        try withFile(open(path, flags: O_RDONLY | O_NONBLOCK)) { _ in }
        if commit.previous { try withFile(open(previous(path), flags: O_RDONLY | O_NONBLOCK)) { _ in } }
        for source in commit.sources ?? [] {
            for suffix in [".previous", ""] { try remove(URL(fileURLWithPath: source.path + suffix)) }
            let parent = URL(fileURLWithPath: source.path).deletingLastPathComponent()
            if FileManager.default.fileExists(atPath: parent.path) { try syncDirectory(parent) }
        }
        try syncDirectory(path.deletingLastPathComponent())
        try remove(marker)
        try syncDirectory(path.deletingLastPathComponent())
    }

    private static func stageLegacyStreams(_ streams: [LegacySource], stage: URL, normalize: Bool) throws {
        var count: UInt64 = 0
        var atStart = true
        for source in streams {
            for suffix in [".previous", ""] {
                let inputPath = URL(fileURLWithPath: source.path + suffix)
                let input: FileHandle
                do { input = try open(inputPath, flags: O_RDONLY) }
                catch let error as POSIXError where error.code == .ENOENT { continue }
                try withFile(input) { file in
                    var header = try JSONSerialization.data(withJSONObject: ["event": "diagnostics.legacy", "source": source.label, "generation": suffix], options: [.sortedKeys])
                    header.append(10)
                    if normalize { header.removeAll() }
                    if !atStart && !header.isEmpty { header.insert(10, at: 0); atStart = true }
                    var needsHeader = !header.isEmpty
                    var output: FileHandle?
                    do {
                        while let data = try file.read(upToCount: 65_536), !data.isEmpty {
                            var offset = data.startIndex
                            while offset < data.endIndex {
                                if atStart && count >= threshold {
                                    try output?.close(); output = nil
                                    try rotate(stage); count = 0; needsHeader = !header.isEmpty
                                }
                                if output == nil { output = try open(stage, flags: O_WRONLY | O_CREAT | O_APPEND) }
                                let newline = data[offset...].firstIndex(of: 10)
                                let end = newline.map { data.index(after: $0) } ?? data.endIndex
                                if needsHeader { try output?.write(contentsOf: header); count += UInt64(header.count); needsHeader = false }
                                try output?.write(contentsOf: data[offset..<end])
                                count += UInt64(end - offset)
                                atStart = newline != nil
                                offset = end
                            }
                        }
                        try output?.close(); output = nil
                    } catch {
                        let original = error
                        do { try output?.close() }
                        catch { throw Failure("\(String(reflecting: original))\nClose migration: \(String(reflecting: error))") }
                        throw original
                    }
                }
            }
        }
        // Empty legacy inputs still publish an empty current generation.
        if !FileManager.default.fileExists(atPath: stage.path) {
            try withFile(open(stage, flags: O_WRONLY | O_CREAT | O_EXCL)) { _ in }
        }
    }

    // Shares the Go owner's durable marker and staging protocol while holding
    // the same destination lock. Never delete legacy input before publication.
    private static func migrateDesktopLegacy(_ path: URL, includeLegacy: Bool, excluding: [String], homeDirectory: URL) throws {
        let home = homeDirectory.appendingPathComponent(".dobbyvpn/app_logs.txt").path
        let oldBackend = homeDirectory.appendingPathComponent("Library/Application Support/DobbyVPN/Logs/backend.jsonl").path
        var sources: [LegacySource] = []
        if includeLegacy {
            sources = [LegacySource(path: home, label: "cli"), LegacySource(path: home + ".stderr", label: "stderr")]
            if !excluding.contains(oldBackend) && oldBackend != path.path {
                sources += [LegacySource(path: oldBackend, label: "backend"), LegacySource(path: oldBackend + ".stderr", label: "stderr")]
            }
            sources = sources.filter { $0.path != path.path }
        }
        let stage = URL(fileURLWithPath: path.path + ".legacy-stage")
        let marker = URL(fileURLWithPath: path.path + ".legacy-commit")
        let markerData = try readMigrationMarker(marker)
        if let markerData {
            let commit = try JSONDecoder().decode(LegacyCommit.self, from: markerData)
            try finishCommittedMigration(commit, destination: path, stage: stage, marker: marker, expectedSources: sources)
            if commit.sources != nil { return }
        }
        let commit: LegacyCommit
        do {
            guard let staged = try stageLegacyCommit(path, sources: sources, stage: stage, marker: marker) else { return }
            commit = staged
        } catch { throw BeforeCommitFailure(underlying: error) }
        try syncDirectory(path.deletingLastPathComponent())
        try finishCommittedMigration(commit, destination: path, stage: stage, marker: marker, expectedSources: sources)
    }
#endif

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
                                do { try file.close() } catch { issues.append("\(name.path): \(String(reflecting: error))") }
                                throw original
                            }
                        } catch let error as POSIXError where error.code == .ENOENT { continue }
                        catch { issues.append("\(name.path): \(String(reflecting: error))") }
                    }
                }
            } catch { issues.append("\(path.path): \(String(reflecting: error))") }
        }
        return inputs
    }

    public struct Entry: Identifiable, Equatable, Sendable {
        public let id: String
        public let timestamp: String
        public let level: String
        public let source: String
        public let message: String
        public let raw: String
        public let date: Date?

        public init(
            id: String, timestamp: String, level: String, source: String,
            message: String, raw: String, date: Date?
        ) {
            self.id = id
            self.timestamp = timestamp
            self.level = level
            self.source = source
            self.message = message
            self.raw = raw
            self.date = date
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

    public static func parseEntry(_ raw: String, id: String, stream: String) -> Entry {
        guard let data = raw.data(using: .utf8),
              let value = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return Entry(id: id, timestamp: "", level: "RAW", source: stream, message: raw, raw: raw, date: nil)
        }
        let hasTimestamp = !(value["timestamp"] as? String ?? "").isEmpty
        let hasStructuredMessage = value["message"] is String || value["event"] is String
        guard hasTimestamp && hasStructuredMessage else {
            return Entry(id: id, timestamp: "", level: "RAW", source: stream, message: raw, raw: raw, date: nil)
        }
        let timestamp = value["timestamp"] as? String ?? ""
        let date = LogTimestampParser.shared.date(from: timestamp)
        let capture = value["event"] as? String == "stderr.capture"
        return Entry(id: id, timestamp: timestamp, level: capture ? "INFO" : (value["level"] as? String ?? "INFO").uppercased(),
                     source: stream + ((value["source"] as? String).map { " · " + $0 } ?? ""),
                     message: capture ? "Stderr capture initialized" : value["message"] as? String ?? raw, raw: raw, date: date)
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
                var remaining = input.length
                while remaining > 0 {
                    try checkCancellation()
                    let data: Data
                    do {
                        data = try input.file.read(upToCount: Int(min(65_536, remaining))) ?? Data()
                        guard !data.isEmpty else { throw Failure("Log shortened during export") }
                    } catch { issues.append("\(input.path.path): \(String(reflecting: error))"); break }
                    try writeGzip(data, to: compressor)
                    remaining -= UInt64(data.count)
                }
            }
        } catch { failed = true; issues.insert(String(reflecting: error), at: 0) }
        for input in inputs {
            do { try input.file.close() } catch { issues.append("\(input.path.path): \(String(reflecting: error))") }
        }
        if let compressor {
            if !failed && !issues.isEmpty {
                do { try writeGzip(Data("\nCollection errors\n\(issues.joined(separator: "\n"))\n".utf8), to: compressor) }
                catch { failed = true; issues.append(String(reflecting: error)) }
            }
            let result = gzclose(compressor)
            if result != Z_OK { failed = true; issues.append("Close gzip failed: zlib=\(result), errno=\(errno)") }
        }
        if failed {
            if created { do { try remove(path) } catch { issues.append("Remove partial export: \(String(reflecting: error))") } }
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

#if os(macOS)
// Split out of the enum body to keep it within the lint length limit.
extension DiagnosticFiles {
    private struct BeforeCommitFailure: Error { let underlying: Error }

    /// Stages the history and publishes the commit marker; nil if there is nothing to migrate.
    private static func stageLegacyCommit(_ path: URL, sources: [LegacySource], stage: URL, marker: URL) throws -> LegacyCommit? {
        try remove(stage); try remove(previous(stage))
        let hasLegacy = sources.contains(where: { source in
            [".previous", ""].contains { FileManager.default.fileExists(atPath: source.path + $0) }
        })
        var normalize = false
        if !hasLegacy {
            for existing in [previous(path), path] {
                let existingSize = try size(existing)
                if try hasRecordAfterThreshold(existing, size: existingSize) { normalize = true; break }
            }
        }
        guard hasLegacy || normalize else { return nil }
        let streams = [LegacySource(path: path.path, label: "existing")] + (normalize ? [] : sources)
        try stageLegacyStreams(streams, stage: stage, normalize: normalize)
        var destinationInfo = stat()
        let hasDestination = lstat(path.path, &destinationInfo) == 0
        if !hasDestination && errno != ENOENT { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        for staged in [previous(stage), stage] where FileManager.default.fileExists(atPath: staged.path) {
            try withFile(open(staged, flags: O_WRONLY | O_APPEND)) { output in
                if hasDestination {
                    guard fchmod(output.fileDescriptor, destinationInfo.st_mode & 0o777) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                    if geteuid() == 0 && fchown(output.fileDescriptor, destinationInfo.st_uid, destinationInfo.st_gid) != 0 {
                        throw POSIXError(.init(rawValue: errno) ?? .EIO)
                    }
                }
                try output.synchronize()
            }
        }
        let commit = LegacyCommit(sources: normalize ? nil : sources, previous: FileManager.default.fileExists(atPath: previous(stage).path))
        let temporary = URL(fileURLWithPath: marker.path + ".tmp")
        try remove(temporary)
        try withFile(open(temporary, flags: O_WRONLY | O_CREAT | O_EXCL)) { output in
            try output.write(contentsOf: JSONEncoder().encode(commit))
            try output.synchronize()
        }
        try move(temporary, marker)
        return commit
    }
}
#endif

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
            let message = "stage record write failed\n"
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

// Shared by diagnostic writers and error presentation; configuration stays intact.
public enum DiagnosticRedaction {
    private static let marker = "[redacted]"
    private static let sensitive: Set<String> = [
        "username", "clientsecret", "source", "sourceurl", "url", "uri", "password", "passwd", "token", "accesstoken", "refreshtoken",
        "secret", "authorization", "proxyauthorization", "privatekey", "presharedkey", "apikey", "credential",
        "credentials", "host", "hostname", "server", "address", "endpoint"
    ]

    public static func text(_ text: String) -> String {
        if let data = text.data(using: .utf8),
           let value = try? JSONSerialization.jsonObject(with: data),
           value is [String: Any] || value is [Any],
           let encoded = try? JSONSerialization.data(withJSONObject: scrub(value), options: [.sortedKeys]),
           let result = String(data: encoded, encoding: .utf8) { return result }
        var result = text
        for (pattern, replacement) in [
            (#"(?i)(["']?(?:password|passwd|token|access_token|refresh_token|secret|authorization|private_key|privatekey|api_key|apikey)["']?\s*[:=]\s*)(?:Bearer\s+|Basic\s+)?(?:"(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;]+)"#, "$1" + marker),
            (#"[A-Za-z][A-Za-z0-9+.\-]*://[^\s]+"#, marker),
            (#"(?i)(\b(?:peer|server|host|hostname|address|endpoint)=)[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*(:[0-9]{1,5})?"#, "$1" + marker + "$2"),
        ] {
            result = result.replacingOccurrences(of: pattern, with: replacement, options: .regularExpression)
        }
        return result
    }

    public static func fields(_ fields: [String: Any]) -> [String: Any] {
        var result: [String: Any] = [:]
        for (key, value) in fields {
            let normalized = key.lowercased().replacingOccurrences(of: "_", with: "").replacingOccurrences(of: "-", with: "").replacingOccurrences(of: " ", with: "")
            result[key] = sensitive.contains(normalized) ? marker : scrub(value)
        }
        return result
    }

    private static func scrub(_ value: Any) -> Any {
        if value is URL { return marker }
        if let error = value as? NSError { return ["code": error.code] }
        if let fields = value as? [String: Any] { return self.fields(fields) }
        if let values = value as? [Any] { return values.map(scrub) }
        if let text = value as? String { return self.text(text) }
        return value
    }
}
