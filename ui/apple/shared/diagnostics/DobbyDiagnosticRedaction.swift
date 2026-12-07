import Foundation

/// Text-only counterpart of Android DiagnosticRedaction and core/log/redact.go.
/// The diagnostic writers call this on messages and string field values before
/// persistence. Keep the patterns and pass order aligned; validation never
/// resolves a host.
public enum DobbyDiagnosticRedaction {
    private static let redacted = "[redacted]"
    private static let url = expression(#"[A-Za-z][A-Za-z0-9+.\-]*://(?:\\[^\r\n]|[^\s"\\])+"#)
    private static let bracketIPv6 = expression(#"\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?\]"#)
    private static let ipv6Token = expression(#"[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?"#)
    private static let macAddress = expression(#"\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b"#)
    private static let dottedIPv4 = expression(#"\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b"#)
    private static let dottedName = expression(#"[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+"#)
    private static let typeConvention = expression(#"^(?:[A-Z][A-Za-z]*)?(?:Error|Exception)$"#)
    private static let lettersOnly = expression(#"^(?:[A-Za-z]{2,}|[Xx][Nn]--[A-Za-z0-9-]+)$"#)

    public static func redact(_ text: String) -> String {
        var result = replacing(url, in: text) { _, _ in redacted }
        result = replacing(bracketIPv6, in: result) { _, _ in redacted }
        result = replacing(ipv6Token, in: result) { token, range in
            let units = result.utf16
            let start = units.index(units.startIndex, offsetBy: range.location)
            let end = units.index(start, offsetBy: range.length)
            if start != units.startIndex && isAddressByte(units[units.index(before: start)])
                || end != units.endIndex && isAddressByte(units[end]) { return nil }
            let address = token.dropLast(token.reversed().prefix(while: { $0 == "." }).count)
            guard isIPv6Address(address) else { return nil }
            return redacted + token.suffix(token.count - address.count)
        }
        result = replacing(macAddress, in: result) { _, _ in redacted }
        result = replacing(dottedIPv4, in: result) { _, _ in redacted }
        return replacing(dottedName, in: result) { token, _ in
            guard let separator = token.lastIndex(of: ".") else { return nil }
            let label = String(token[token.index(after: separator)...])
            let fullRange = NSRange(location: 0, length: label.utf16.count)
            guard lettersOnly.firstMatch(in: label, range: fullRange) != nil,
                  typeConvention.firstMatch(in: label, range: fullRange) == nil else { return nil }
            return redacted
        }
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
