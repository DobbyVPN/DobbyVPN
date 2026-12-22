import Foundation

/// Text-only counterpart of Android DiagnosticRedaction and core/log/redact.go.
/// The diagnostic writers call this on messages and string field values before
/// persistence. Keep the patterns and pass order aligned; validation never
/// resolves a host.
public enum DobbyDiagnosticRedaction {
    private static let redacted = "[redacted]"
    private static let errorSuffix: [UInt8] = Array("Error".utf8)
    private static let exceptionSuffix: [UInt8] = Array("Exception".utf8)
    private static let envelopeKeys: Set<String> = ["schema", "event", "category", "build"]
    private static let macAddress = expression(#"\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b"#)
    private static let dottedIPv4 = expression(#"\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b"#)

    public static func redact(_ text: String) -> String {
        var result = text
        if text.contains(":/") || text.contains(":\\/") {
            result = replaceURLs(text)
        }
        result = replaceBracketedAddresses(result)
        result = replaceAddressTokens(result)
        result = replacing(macAddress, in: result) { _, _ in redacted }
        result = replacing(dottedIPv4, in: result) { _, _ in redacted }
        return replaceDottedNames(result)
    }

    private static func replaceDottedNames(_ text: String) -> String {
        guard text.utf8.contains(0x2E) else { return text }
        let bytes = Array(text.utf8)
        var output: [UInt8] = []
        output.reserveCapacity(bytes.count)
        var index = 0
        while index < bytes.count {
            if !isLabelByte(bytes[index]) {
                output.append(bytes[index])
                index += 1
                continue
            }
            let start = index
            while index < bytes.count && isLabelByte(bytes[index]) { index += 1 }
            var matchedDot = false
            var lastLabelStart = start
            while index + 1 < bytes.count && bytes[index] == 0x2E && isLabelByte(bytes[index + 1]) {
                matchedDot = true
                index += 1
                lastLabelStart = index
                while index < bytes.count && isLabelByte(bytes[index]) { index += 1 }
            }
            if !matchedDot {
                output.append(contentsOf: bytes[start..<index])
                continue
            }
            if isLettersOnly(bytes, lastLabelStart, index) && !isTypeConvention(bytes, lastLabelStart, index) {
                output.append(contentsOf: redacted.utf8)
            } else {
                output.append(contentsOf: bytes[start..<index])
            }
        }
        return String(decoding: output, as: UTF8.self)
    }

    private static func isLabelByte(_ byte: UInt8) -> Bool {
        (byte >= 0x41 && byte <= 0x5A) || (byte >= 0x61 && byte <= 0x7A) ||
            (byte >= 0x30 && byte <= 0x39) || byte == 0x2D
    }

    private static func isASCIILetter(_ byte: UInt8) -> Bool {
        (byte >= 0x41 && byte <= 0x5A) || (byte >= 0x61 && byte <= 0x7A)
    }

    private static func isLettersOnly(_ bytes: [UInt8], _ start: Int, _ end: Int) -> Bool {
        let length = end - start
        if length >= 2 {
            var letters = true
            for index in start..<end where !isASCIILetter(bytes[index]) {
                letters = false
                break
            }
            if letters { return true }
        }
        if length >= 5, (bytes[start] == 0x58 || bytes[start] == 0x78),
           (bytes[start + 1] == 0x4E || bytes[start + 1] == 0x6E),
           bytes[start + 2] == 0x2D, bytes[start + 3] == 0x2D {
            for index in (start + 4)..<end {
                let byte = bytes[index]
                if !isASCIILetter(byte) && !(byte >= 0x30 && byte <= 0x39) && byte != 0x2D { return false }
            }
            return true
        }
        return false
    }

    private static func isTypeConvention(_ bytes: [UInt8], _ start: Int, _ end: Int) -> Bool {
        let length = end - start
        let suffix: Int
        if length >= 5 && bytes[(end - 5)..<end].elementsEqual(errorSuffix) {
            suffix = 5
        } else if length >= 9 && bytes[(end - 9)..<end].elementsEqual(exceptionSuffix) {
            suffix = 9
        } else {
            return false
        }
        let prefixEnd = end - suffix
        if prefixEnd == start { return true }
        guard bytes[start] >= 0x41 && bytes[start] <= 0x5A else { return false }
        for index in (start + 1)..<prefixEnd where !isASCIILetter(bytes[index]) {
            return false
        }
        return true
    }

    /// Redacts one historical diagnostic record without rewriting its source.
    /// Valid UTF-8 JSON preserves untouched tokens and duplicate properties;
    /// malformed JSON and raw stderr use the shared text redactor.
    public static func redactRecord(_ data: Data) -> Data {
        if data.isEmpty { return data }
        let valid = data.withUnsafeBytes { raw -> Bool in
            let bytes = raw.bindMemory(to: UInt8.self)
            return isValidUTF8(bytes)
        }
        guard valid else { return redactRaw(data, encoding: .isoLatin1) }
        let edits = data.withUnsafeBytes { raw -> [JSONEdit]? in
            let bytes = raw.bindMemory(to: UInt8.self)
            var scanner = JSONRecordScanner(bytes: bytes)
            return scanner.scan()
        }
        if let edits {
            if edits.isEmpty { return data }
            var output = Data()
            output.reserveCapacity(data.count)
            data.withUnsafeBytes { raw in
                let bytes = raw.bindMemory(to: UInt8.self)
                var cursor = 0
                for edit in edits {
                    if edit.start > cursor { output.append(contentsOf: bytes[cursor..<edit.start]) }
                    output.append(edit.replacement)
                    cursor = edit.end
                }
                if cursor < bytes.count { output.append(contentsOf: bytes[cursor..<bytes.count]) }
            }
            return output
        }
        return redactRaw(data, encoding: .utf8)
    }

    private static func expression(_ pattern: String) -> NSRegularExpression {
        do {
            return try NSRegularExpression(pattern: pattern)
        } catch {
            preconditionFailure("Invalid diagnostic redaction pattern")
        }
    }

    private static func replacing(
        _ pattern: NSRegularExpression, in text: String,
        replacement: @escaping (Substring, NSRange) -> String?
    ) -> String {
        var output: String?
        var last = text.startIndex
        pattern.enumerateMatches(in: text, range: NSRange(text.startIndex..<text.endIndex, in: text)) { match, _, _ in
            guard let match, let range = Range(match.range, in: text),
                  let value = replacement(text[range], match.range) else { return }
            if output == nil {
                output = String()
                output?.reserveCapacity(text.utf8.count)
            }
            output?.append(contentsOf: text[last..<range.lowerBound])
            output?.append(value)
            last = range.upperBound
        }
        output?.append(contentsOf: text[last...])
        return output ?? text
    }

    private static func isAddressByte(_ value: UInt16) -> Bool {
        (48...57).contains(value) || (65...90).contains(value) || (97...122).contains(value)
            || value == 58 || value == 46 || value == 95 || value == 45
    }

    private static func replaceAddressTokens(_ text: String) -> String {
        let bytes = text.utf8
        var output: String?
        var last = bytes.startIndex
        var index = bytes.startIndex
        while index < bytes.endIndex {
            if !isIPv6CandidateByte(bytes[index]) {
                index = bytes.index(after: index)
                continue
            }
            let start = index
            var colons = 0
            while index < bytes.endIndex && isIPv6CandidateByte(bytes[index]) {
                if bytes[index] == 0x3A { colons += 1 }
                index = bytes.index(after: index)
            }
            if colons < 2 { continue }
            var end = index
            if end < bytes.endIndex && bytes[end] == 0x25 {
                var zoneEnd = bytes.index(after: end)
                let zoneStart = zoneEnd
                while zoneEnd < bytes.endIndex {
                    let byte = bytes[zoneEnd]
                    if byte == 0x3A || !isAddressByte(UInt16(byte)) { break }
                    zoneEnd = bytes.index(after: zoneEnd)
                }
                if zoneEnd > zoneStart {
                    end = zoneEnd
                    index = zoneEnd
                }
            }
            if (start != bytes.startIndex && isAddressByte(UInt16(bytes[bytes.index(before: start)])))
                || (end != bytes.endIndex && isAddressByte(UInt16(bytes[end]))) { continue }
            var addressEnd = end
            while addressEnd > start && bytes[bytes.index(before: addressEnd)] == 0x2E {
                addressEnd = bytes.index(before: addressEnd)
            }
            let address = text[start..<addressEnd]
            guard isIPv6Address(address) else { continue }
            if output == nil {
                output = String()
                output?.reserveCapacity(text.utf8.count)
            }
            output?.append(contentsOf: text[last..<start])
            output?.append(redacted)
            output?.append(contentsOf: text[addressEnd..<end])
            last = end
        }
        output?.append(contentsOf: text[last...])
        return output ?? text
    }

    private static func isIPv6CandidateByte(_ value: UInt8) -> Bool {
        (value >= 0x30 && value <= 0x39) || (value >= 0x41 && value <= 0x46)
            || (value >= 0x61 && value <= 0x66) || value == 0x3A || value == 0x2E
    }

    private static func isIPv6Address(_ token: Substring) -> Bool {
        let address: Substring
        if let zoneStart = token.firstIndex(of: "%") {
            let zone = token[token.index(after: zoneStart)...]
            guard !zone.isEmpty, zone.utf16.allSatisfy({ isAddressByte($0) && $0 != 58 }) else { return false }
            address = token[..<zoneStart]
        } else {
            address = token
        }
        guard address.contains(":") else { return false }
        let compression = address.range(of: "::")
        let compressed = compression != nil
        if let compression, address[compression.upperBound...].range(of: "::") != nil { return false }
        let groups = address.split(separator: ":", omittingEmptySubsequences: false)
        var total = 0
        var empties = 0
        for (index, group) in groups.enumerated() {
            if group.isEmpty {
                empties += 1
            } else if group.contains(".") {
                guard index == groups.count - 1, isIPv4Tail(group) else { return false }
                total += 2
            } else {
                guard group.utf16.count <= 4, group.utf16.allSatisfy({
                    (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0)
                }) else { return false }
                total += 1
            }
        }
        if !compressed { return total == 8 && empties == 0 }
        let expectedEmpties = address.hasPrefix("::") || address.hasSuffix("::") ? 2 : 1
        return empties == expectedEmpties && total < 8
    }

    private static func isIPv4Tail(_ group: Substring) -> Bool {
        let octets = group.split(separator: ".", omittingEmptySubsequences: false)
        guard octets.count == 4 else { return false }
        return octets.allSatisfy { octet in
            !octet.isEmpty && octet.utf16.count <= 3 && octet.utf16.allSatisfy({ (48...57).contains($0) })
                && (octet.count == 1 || octet.first != "0") && (Int(octet) ?? 256) <= 255
        }
    }
}

extension DobbyDiagnosticRedaction {
    private static func replaceBracketedAddresses(_ text: String) -> String {
        let bytes = text.utf8
        var output: String?
        var last = bytes.startIndex
        var index = bytes.startIndex
        while index < bytes.endIndex {
            if bytes[index] != 0x5B {
                index = bytes.index(after: index)
                continue
            }
            let start = index
            var candidateEnd = bytes.index(after: index)
            var colons = 0
            while candidateEnd < bytes.endIndex && isIPv6CandidateByte(bytes[candidateEnd]) {
                if bytes[candidateEnd] == 0x3A { colons += 1 }
                candidateEnd = bytes.index(after: candidateEnd)
            }
            var valid = colons > 0
            if valid && candidateEnd < bytes.endIndex && bytes[candidateEnd] == 0x25 {
                var zoneEnd = bytes.index(after: candidateEnd)
                let zoneStart = zoneEnd
                while zoneEnd < bytes.endIndex {
                    let byte = bytes[zoneEnd]
                    if byte == 0x3A || !isAddressByte(UInt16(byte)) { break }
                    zoneEnd = bytes.index(after: zoneEnd)
                }
                if zoneEnd > zoneStart {
                    candidateEnd = zoneEnd
                } else {
                    valid = false
                }
            }
            if valid && candidateEnd < bytes.endIndex && bytes[candidateEnd] == 0x5D {
                let end = bytes.index(after: candidateEnd)
                if output == nil {
                    output = String()
                    output?.reserveCapacity(text.utf8.count)
                }
                output?.append(contentsOf: text[last..<start])
                output?.append(redacted)
                last = end
                index = end
                continue
            }
            index = candidateEnd
        }
        output?.append(contentsOf: text[last...])
        return output ?? text
    }

    private static func replaceURLs(_ text: String) -> String {
        let scalars = text.unicodeScalars
        var output: String?
        var last = scalars.startIndex
        var index = scalars.startIndex
        while index < scalars.endIndex {
            if !isURLSchemeScalar(scalars[index]) {
                index = scalars.index(after: index)
                continue
            }
            var firstLetter = scalars.startIndex
            var hasLetter = false
            while index < scalars.endIndex && isURLSchemeScalar(scalars[index]) {
                if !hasLetter {
                    let value = scalars[index].value
                    if (value >= 0x41 && value <= 0x5A) || (value >= 0x61 && value <= 0x7A) {
                        firstLetter = index
                        hasLetter = true
                    }
                }
                index = scalars.index(after: index)
            }
            let runEnd = index
            guard hasLetter, runEnd < scalars.endIndex, scalars[runEnd].value == 0x3A else { continue }
            var bodyStart = scalars.index(after: runEnd)
            var valid = true
            for _ in 0..<2 {
                if valid && bodyStart < scalars.endIndex && scalars[bodyStart].value == 0x5C {
                    bodyStart = scalars.index(after: bodyStart)
                }
                if valid && bodyStart < scalars.endIndex && scalars[bodyStart].value == 0x2F {
                    bodyStart = scalars.index(after: bodyStart)
                } else {
                    valid = false
                }
            }
            let afterColon = scalars.index(after: runEnd)
            guard valid else {
                index = afterColon
                continue
            }
            var bodyEnd = bodyStart
            while bodyEnd < scalars.endIndex {
                let scalar = scalars[bodyEnd]
                let value = scalar.value
                if value == 0x5C {
                    let next = scalars.index(after: bodyEnd)
                    if next >= scalars.endIndex { break }
                    let nextValue = scalars[next].value
                    if nextValue == 0x0D || nextValue == 0x0A { break }
                    bodyEnd = scalars.index(after: next)
                    continue
                }
                if value == 0x22 || scalar.properties.isWhitespace { break }
                bodyEnd = scalars.index(after: bodyEnd)
            }
            if bodyEnd == bodyStart {
                index = afterColon
                continue
            }
            if output == nil {
                output = String()
                output?.reserveCapacity(text.utf8.count)
            }
            output?.append(String(String.UnicodeScalarView(scalars[last..<firstLetter])))
            output?.append(redacted)
            last = bodyEnd
            index = bodyEnd
        }
        output?.append(String(String.UnicodeScalarView(scalars[last..<scalars.endIndex])))
        return output ?? text
    }

    private static func isURLSchemeScalar(_ scalar: Unicode.Scalar) -> Bool {
        let value = scalar.value
        return (value >= 0x41 && value <= 0x5A) || (value >= 0x61 && value <= 0x7A)
            || (value >= 0x30 && value <= 0x39) || value == 0x2B || value == 0x2E || value == 0x2D
    }
}

extension DobbyDiagnosticRedaction {

    private static func redactRaw(_ data: Data, encoding: String.Encoding) -> Data {
        guard let text = String(data: data, encoding: encoding) else { return data }
        let redacted = redactRecordText(text)
        if redacted == text { return data }
        if encoding == .isoLatin1 {
            return redacted.data(using: .isoLatin1) ?? data
        }
        return Data(redacted.utf8)
    }

    // Avoid backtracking a large whitespace-free tail through the token
    // patterns. No pattern spans unescaped whitespace, so segments have the
    // same matches as whole-text redaction. Trigger characters keep segments
    // without any possible match on the direct copy path.
    private static func redactRecordText(_ text: String) -> String {
        if text.utf8.count < 4096 { return redact(text) }
        let scalars = text.unicodeScalars
        var output = String()
        output.reserveCapacity(text.utf8.count)
        var segmentStart = scalars.startIndex
        var needsScan = false
        var previousWasBackslash = false
        var index = scalars.startIndex
        while index < scalars.endIndex {
            let scalar = scalars[index]
            let value = scalar.value
            let split = value == 0x0A || value == 0x0D ||
                (!previousWasBackslash &&
                    (value == 0x20 || value == 0x09 || value == 0x0B || value == 0x0C))
            let next = scalars.index(after: index)
            if split {
                if index > segmentStart {
                    let segment = String(String.UnicodeScalarView(scalars[segmentStart..<index]))
                    output.append(needsScan ? redact(segment) : segment)
                }
                output.append(String(scalar))
                segmentStart = next
                needsScan = false
            } else if value == 0x3A || value == 0x2E || value == 0x5B {
                needsScan = true
            }
            previousWasBackslash = value == 0x5C
            index = next
        }
        if segmentStart < scalars.endIndex {
            let segment = String(String.UnicodeScalarView(scalars[segmentStart..<scalars.endIndex]))
            output.append(needsScan ? redact(segment) : segment)
        }
        return output
    }

    private static func isValidUTF8(_ bytes: UnsafeBufferPointer<UInt8>) -> Bool {
        let end = bytes.count
        var index = 0
        func continuation(_ at: Int) -> Bool {
            at < end && bytes[at] >= 0x80 && bytes[at] <= 0xBF
        }
        while index < end {
            let first = bytes[index]
            if first <= 0x7F {
                index += 1
            } else if first >= 0xC2 && first <= 0xDF {
                guard continuation(index + 1) else { return false }
                index += 2
            } else if first == 0xE0 {
                guard index + 2 < end, bytes[index + 1] >= 0xA0, bytes[index + 1] <= 0xBF,
                      continuation(index + 2) else { return false }
                index += 3
            } else if (first >= 0xE1 && first <= 0xEC) || (first >= 0xEE && first <= 0xEF) {
                guard continuation(index + 1), continuation(index + 2) else { return false }
                index += 3
            } else if first == 0xED {
                guard index + 2 < end, bytes[index + 1] >= 0x80, bytes[index + 1] <= 0x9F,
                      continuation(index + 2) else { return false }
                index += 3
            } else if first == 0xF0 {
                guard index + 3 < end, bytes[index + 1] >= 0x90, bytes[index + 1] <= 0xBF,
                      continuation(index + 2), continuation(index + 3) else { return false }
                index += 4
            } else if first >= 0xF1 && first <= 0xF3 {
                guard continuation(index + 1), continuation(index + 2), continuation(index + 3) else { return false }
                index += 4
            } else if first == 0xF4 {
                guard index + 3 < end, bytes[index + 1] >= 0x80, bytes[index + 1] <= 0x8F,
                      continuation(index + 2), continuation(index + 3) else { return false }
                index += 4
            } else {
                return false
            }
        }
        return true
    }

    private struct JSONEdit {
        let start: Int
        let end: Int
        let replacement: Data
    }

    private enum JSONRecordError: Error {
        case invalid
    }

    private enum JSONPhase {
        case objectKeyOrEnd
        case objectKey
        case objectColon
        case objectValue
        case objectCommaOrEnd
        case arrayValueOrEnd
        case arrayValue
        case arrayCommaOrEnd
    }

    private struct JSONFrame {
        var phase: JSONPhase
        let suppress: Bool
        let root: Bool
        var key: String?
    }

    private struct JSONRecordScanner {
        let bytes: UnsafeBufferPointer<UInt8>
        let end: Int
        var index = 0
        var stack: [JSONFrame] = []
        var edits: [JSONEdit] = []
        var stringTokenStart = 0
        var stringContentStart = 0
        var stringContentEnd = 0

        init(bytes: UnsafeBufferPointer<UInt8>) {
            self.bytes = bytes
            self.end = bytes.count
        }

        mutating func scan() -> [JSONEdit]? {
            do {
                try scanRecord()
                return edits
            } catch {
                return nil
            }
        }

        private mutating func scanRecord() throws {
            skipWhitespace()
            guard index < end else { throw JSONRecordError.invalid }
            try parseValue(suppress: false, root: true)
            while !stack.isEmpty { try step() }
            skipWhitespace()
            guard index == end else { throw JSONRecordError.invalid }
        }

        private mutating func step() throws {
            let last = stack.count - 1
            switch stack[last].phase {
            case .objectKeyOrEnd:
                skipWhitespace()
                if peek() == 0x7D {
                    index += 1
                    stack.removeLast()
                    return
                }
                let key = try parseKey()
                stack[last].key = key
                stack[last].phase = .objectColon
            case .objectKey:
                stack[last].key = try parseKey()
                stack[last].phase = .objectColon
            case .objectColon:
                skipWhitespace()
                guard peek() == 0x3A else { throw JSONRecordError.invalid }
                index += 1
                stack[last].phase = .objectValue
            case .objectValue:
                let key = stack[last].key
                let suppress = stack[last].suppress ||
                    (stack[last].root && (key.map { DobbyDiagnosticRedaction.envelopeKeys.contains($0) } ?? false))
                stack[last].phase = .objectCommaOrEnd
                stack[last].key = nil
                try parseValue(suppress: suppress, root: false)
            case .objectCommaOrEnd:
                skipWhitespace()
                guard let next = peek() else { throw JSONRecordError.invalid }
                switch next {
                case 0x2C:
                    index += 1
                    stack[last].phase = .objectKey
                case 0x7D:
                    index += 1
                    stack.removeLast()
                default:
                    throw JSONRecordError.invalid
                }
            case .arrayValueOrEnd:
                skipWhitespace()
                if peek() == 0x5D {
                    index += 1
                    stack.removeLast()
                    return
                }
                let suppress = stack[last].suppress
                stack[last].phase = .arrayCommaOrEnd
                try parseValue(suppress: suppress, root: false)
            case .arrayValue:
                let suppress = stack[last].suppress
                stack[last].phase = .arrayCommaOrEnd
                try parseValue(suppress: suppress, root: false)
            case .arrayCommaOrEnd:
                skipWhitespace()
                guard let next = peek() else { throw JSONRecordError.invalid }
                switch next {
                case 0x2C:
                    index += 1
                    stack[last].phase = .arrayValue
                case 0x5D:
                    index += 1
                    stack.removeLast()
                default:
                    throw JSONRecordError.invalid
                }
            }
        }

        private mutating func parseValue(suppress: Bool, root: Bool) throws {
            skipWhitespace()
            guard index < end else { throw JSONRecordError.invalid }
            switch bytes[index] {
            case 0x7B:
                index += 1
                stack.append(JSONFrame(phase: .objectKeyOrEnd, suppress: suppress, root: root, key: nil))
            case 0x5B:
                index += 1
                stack.append(JSONFrame(phase: .arrayValueOrEnd, suppress: suppress, root: false, key: nil))
            case 0x22:
                try parseStringValue(suppress: suppress)
            case 0x74:
                try expectLiteral("true")
            case 0x66:
                try expectLiteral("false")
            case 0x6E:
                try expectLiteral("null")
            case 0x2D, 0x30...0x39:
                try parseNumber()
            default:
                throw JSONRecordError.invalid
            }
        }

        private mutating func parseKey() throws -> String {
            skipWhitespace()
            guard peek() == 0x22 else { throw JSONRecordError.invalid }
            try scanString()
            return try decodeString(stringContentStart, stringContentEnd)
        }

        private mutating func parseStringValue(suppress: Bool) throws {
            try scanString()
            let tokenStart = stringTokenStart
            let contentStart = stringContentStart
            let contentEnd = stringContentEnd
            let tokenEnd = index
            if suppress { return }
            let decoded = try decodeString(contentStart, contentEnd)
            let redacted = DobbyDiagnosticRedaction.redactRecordText(decoded)
            guard redacted != decoded else { return }
            edits.append(JSONEdit(start: tokenStart, end: tokenEnd,
                                  replacement: DobbyDiagnosticRedaction.jsonEncodedString(redacted)))
        }

        private mutating func scanString() throws {
            guard peek() == 0x22 else { throw JSONRecordError.invalid }
            stringTokenStart = index
            index += 1
            stringContentStart = index
            while index < end {
                let value = bytes[index]
                if value == 0x22 {
                    stringContentEnd = index
                    index += 1
                    return
                }
                if value == 0x5C {
                    index += 1
                    guard index < end else { throw JSONRecordError.invalid }
                    switch bytes[index] {
                    case 0x22, 0x5C, 0x2F, 0x62, 0x66, 0x6E, 0x72, 0x74:
                        index += 1
                    case 0x75:
                        index += 1
                        let unit = try readHex4()
                        if unit >= 0xD800 && unit <= 0xDBFF {
                            guard index + 1 < end, bytes[index] == 0x5C, bytes[index + 1] == 0x75 else {
                                throw JSONRecordError.invalid
                            }
                            index += 2
                            let low = try readHex4()
                            guard low >= 0xDC00 && low <= 0xDFFF else { throw JSONRecordError.invalid }
                        } else if unit >= 0xDC00 && unit <= 0xDFFF {
                            throw JSONRecordError.invalid
                        }
                    default:
                        throw JSONRecordError.invalid
                    }
                } else if value < 0x20 {
                    throw JSONRecordError.invalid
                } else {
                    index += 1
                }
            }
            throw JSONRecordError.invalid
        }

        private mutating func readHex4() throws -> UInt32 {
            guard index + 4 <= end else { throw JSONRecordError.invalid }
            var value: UInt32 = 0
            for _ in 0..<4 {
                let byte = bytes[index]
                let digit: UInt32
                if byte >= 0x30 && byte <= 0x39 {
                    digit = UInt32(byte - 0x30)
                } else if byte >= 0x61 && byte <= 0x66 {
                    digit = UInt32(byte - 0x61 + 10)
                } else if byte >= 0x41 && byte <= 0x46 {
                    digit = UInt32(byte - 0x41 + 10)
                } else {
                    throw JSONRecordError.invalid
                }
                value = (value << 4) | digit
                index += 1
            }
            return value
        }

        private func decodeString(_ start: Int, _ end: Int) throws -> String {
            let raw = String(decoding: bytes[start..<end], as: UTF8.self)
            var output = String()
            output.reserveCapacity(raw.utf8.count)
            let scalars = raw.unicodeScalars
            var cursor = scalars.startIndex
            while cursor < scalars.endIndex {
                let scalar = scalars[cursor]
                cursor = scalars.index(after: cursor)
                if scalar.value != 0x5C {
                    output.append(String(scalar))
                    continue
                }
                guard cursor < scalars.endIndex else { throw JSONRecordError.invalid }
                let escape = scalars[cursor]
                cursor = scalars.index(after: cursor)
                switch escape.value {
                case 0x22:
                    output.append("\"")
                case 0x5C:
                    output.append("\\")
                case 0x2F:
                    output.append("/")
                case 0x62:
                    output.append("\u{08}")
                case 0x66:
                    output.append("\u{0C}")
                case 0x6E:
                    output.append("\n")
                case 0x72:
                    output.append("\r")
                case 0x74:
                    output.append("\t")
                case 0x75:
                    let unit = try readHexFromScalars(scalars, &cursor)
                    if unit >= 0xD800 && unit <= 0xDBFF {
                        guard cursor < scalars.endIndex, scalars[cursor].value == 0x5C else {
                            throw JSONRecordError.invalid
                        }
                        cursor = scalars.index(after: cursor)
                        guard cursor < scalars.endIndex, scalars[cursor].value == 0x75 else {
                            throw JSONRecordError.invalid
                        }
                        cursor = scalars.index(after: cursor)
                        let low = try readHexFromScalars(scalars, &cursor)
                        guard low >= 0xDC00 && low <= 0xDFFF else { throw JSONRecordError.invalid }
                        let combined = 0x10000 + ((unit - 0xD800) << 10) + (low - 0xDC00)
                        guard let decoded = UnicodeScalar(combined) else { throw JSONRecordError.invalid }
                        output.append(String(decoded))
                    } else if unit >= 0xDC00 && unit <= 0xDFFF {
                        throw JSONRecordError.invalid
                    } else {
                        guard let decoded = UnicodeScalar(unit) else { throw JSONRecordError.invalid }
                        output.append(String(decoded))
                    }
                default:
                    throw JSONRecordError.invalid
                }
            }
            return output
        }

        private func readHexFromScalars(
            _ scalars: String.UnicodeScalarView,
            _ cursor: inout String.UnicodeScalarView.Index
        ) throws -> UInt32 {
            var value: UInt32 = 0
            for _ in 0..<4 {
                guard cursor < scalars.endIndex else { throw JSONRecordError.invalid }
                let scalar = scalars[cursor]
                cursor = scalars.index(after: cursor)
                let digit: UInt32
                switch scalar.value {
                case 48...57:
                    digit = scalar.value - 48
                case 65...70:
                    digit = scalar.value - 65 + 10
                case 97...102:
                    digit = scalar.value - 97 + 10
                default:
                    throw JSONRecordError.invalid
                }
                value = (value << 4) | digit
            }
            return value
        }

        private mutating func parseNumber() throws {
            if peek() == 0x2D { index += 1 }
            guard index < end else { throw JSONRecordError.invalid }
            let first = bytes[index]
            if first == 0x30 {
                index += 1
                if index < end && bytes[index] >= 0x30 && bytes[index] <= 0x39 {
                    throw JSONRecordError.invalid
                }
            } else if first >= 0x31 && first <= 0x39 {
                index += 1
                while index < end && bytes[index] >= 0x30 && bytes[index] <= 0x39 { index += 1 }
            } else {
                throw JSONRecordError.invalid
            }
            if index < end && bytes[index] == 0x2E {
                index += 1
                guard index < end, bytes[index] >= 0x30, bytes[index] <= 0x39 else {
                    throw JSONRecordError.invalid
                }
                while index < end && bytes[index] >= 0x30 && bytes[index] <= 0x39 { index += 1 }
            }
            if index < end && (bytes[index] == 0x65 || bytes[index] == 0x45) {
                index += 1
                if index < end && (bytes[index] == 0x2B || bytes[index] == 0x2D) { index += 1 }
                guard index < end, bytes[index] >= 0x30, bytes[index] <= 0x39 else {
                    throw JSONRecordError.invalid
                }
                while index < end && bytes[index] >= 0x30 && bytes[index] <= 0x39 { index += 1 }
            }
        }

        private mutating func expectLiteral(_ literal: String) throws {
            let expected = Array(literal.utf8)
            guard index + expected.count <= end else { throw JSONRecordError.invalid }
            for byte in expected {
                guard bytes[index] == byte else { throw JSONRecordError.invalid }
                index += 1
            }
        }

        private mutating func skipWhitespace() {
            while index < end {
                switch bytes[index] {
                case 0x20, 0x09, 0x0A, 0x0D:
                    index += 1
                default:
                    return
                }
            }
        }

        private func peek() -> UInt8? {
            index < end ? bytes[index] : nil
        }
    }

    private static func jsonEncodedString(_ text: String) -> Data {
        var output = Data()
        output.reserveCapacity(text.utf8.count + 2)
        output.append(0x22)
        let hex = Array("0123456789abcdef".utf8)
        for byte in text.utf8 {
            switch byte {
            case 0x22:
                output.append(contentsOf: [0x5C, 0x22])
            case 0x5C:
                output.append(contentsOf: [0x5C, 0x5C])
            case 0x08:
                output.append(contentsOf: [0x5C, 0x62])
            case 0x0C:
                output.append(contentsOf: [0x5C, 0x66])
            case 0x0A:
                output.append(contentsOf: [0x5C, 0x6E])
            case 0x0D:
                output.append(contentsOf: [0x5C, 0x72])
            case 0x09:
                output.append(contentsOf: [0x5C, 0x74])
            case 0..<0x20:
                output.append(contentsOf: [0x5C, 0x75, 0x30, 0x30,
                                           hex[Int((byte >> 4) & 0xF)], hex[Int(byte & 0xF)]])
            default:
                output.append(byte)
            }
        }
        output.append(0x22)
        return output
    }
}
