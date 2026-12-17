import Foundation
#if canImport(DobbyDiagnosticFiles)
import DobbyDiagnosticFiles
#endif

private func isJSONBoolean(_ number: NSNumber) -> Bool {
    String(cString: number.objCType) == "c"
}

public enum IOSProviderMessageError: String, Error, Equatable {
    case malformed = "SESSIONAPI_MALFORMED"
}

public enum IOSProviderResponseKind: String, Equatable {
    case go
    case transport
}

/// Timeout for one containing-app/provider exchange.
public enum IOSProviderTiming {
    public static let appMessageTimeout: TimeInterval = 30
}

/// Configuration stays in the shared Keychain item instead of the
/// NetworkExtension message. The request ID binds those bytes to one command.
public struct IOSConfigurationMailbox: Equatable {
    private static let header = Data("DobbyVPN configuration mailbox v1\n".utf8)
    private static let separator: UInt8 = 0x0A

    public let requestID: String
    public let configuration: Data

    public init(requestID: String, configuration: Data) throws {
        guard !requestID.isEmpty, !requestID.utf8.contains(Self.separator) else {
            throw IOSProviderMessageError.malformed
        }
        self.requestID = requestID
        self.configuration = configuration
    }

    public func encoded() -> Data {
        var bytes = Self.header
        bytes.append(contentsOf: requestID.utf8)
        bytes.append(Self.separator)
        bytes.append(configuration)
        return bytes
    }

    public static func decode(_ data: Data) throws -> Self {
        guard data.starts(with: Self.header) else {
            throw IOSProviderMessageError.malformed
        }
        let content = data.dropFirst(Self.header.count)
        guard let separatorIndex = content.firstIndex(of: Self.separator) else {
            throw IOSProviderMessageError.malformed
        }
        let requestIDBytes = content[..<separatorIndex]
        guard let requestID = String(data: requestIDBytes, encoding: .utf8), !requestID.isEmpty else {
            throw IOSProviderMessageError.malformed
        }
        let configurationStart = content.index(after: separatorIndex)
        return try Self(
            requestID: requestID,
            configuration: Data(content[configurationStart...])
        )
    }
}

/// Mailbox deletion policy shared by the app and provider. Any valid Go
/// result (success or typed failure) consumes the one-shot configuration;
/// transport timeout and malformed responses retain it.
public enum IOSMailboxLifecycle {
    /// A valid Go result, including a typed Go rejection, means the provider
    /// has consumed the mailbox. Transport and malformed responses retain it.
    public static func mayConsumeConfigurationResponse(_ response: Data) -> Bool {
        guard let root = try? JSONSerialization.jsonObject(with: response) as? [String: Any],
              let ok = root["ok"] as? Bool else { return false }
        if ok { return root["result"] is [String: Any] }
        guard let error = root["error"] as? [String: Any],
              let code = error["code"] as? String else { return false }
        return !code.isEmpty
    }
}

/// Provider command envelope. `method` and `params` keep the same shape as the
/// desktop Go dispatcher; the remaining fields correlate the NetworkExtension
/// transport exchange.
public struct IOSProviderCommand: Equatable {
    public static let version = 3

    public let method: String
    public let requestID: String
    public let params: Data
    /// The operation identity the containing app minted for this command. It
    /// rides the real app-to-provider boundary so app and provider stage
    /// records of one user operation share one identity. Lifecycle commands
    /// require it; other commands (Snapshot polls, diagnostics flush) carry
    /// none so they cannot replace the current operation identity.
    public let attemptID: String?
    public let subscriptionRequestID: String?

    public static let cancelSubscriptionConfigure = "CancelSubscriptionConfigure"

    static func subscriptionIdentity(_ value: Any?) -> String? {
        guard let id = value as? String, id.hasPrefix("ios-Configure-"),
              UUID(uuidString: String(id.dropFirst("ios-Configure-".count))) != nil else { return nil }
        return id
    }

    /// Commands that represent one user operation and therefore carry an
    /// attempt identity.
    public static func isLifecycleCommand(_ method: String) -> Bool {
        ["Start", "Stop", "Configure"].contains(method)
    }

    /// One attempt identity: 32 lowercase hex characters.
    static func isAttemptIdentity(_ value: String) -> Bool {
        value.count == 32
            && value.allSatisfy { ("0"..."9").contains($0) || ("a"..."f").contains($0) }
    }

    public init(
        method: String,
        requestID: String,
        params: Data,
        attemptID: String? = nil, subscriptionRequestID: String? = nil
    ) throws {
        guard !method.isEmpty, !requestID.isEmpty else {
            throw IOSProviderMessageError.malformed
        }
        if let attemptID {
            guard Self.isAttemptIdentity(attemptID) else {
                throw IOSProviderMessageError.malformed
            }
        } else if Self.isLifecycleCommand(method) {
            throw IOSProviderMessageError.malformed
        }
        guard (try? JSONSerialization.jsonObject(with: params, options: [.fragmentsAllowed])) != nil else {
            throw IOSProviderMessageError.malformed
        }
        self.method = method
        self.requestID = requestID
        self.params = params
        self.attemptID = attemptID?.lowercased()
        self.subscriptionRequestID = Self.subscriptionIdentity(subscriptionRequestID)
    }

    public var requiresSubscriptionPath: Bool {
        if method == "RefreshSubscription" { return true }
        guard method == "Configure",
              let parameters = try? JSONSerialization.jsonObject(with: params) as? [String: Any],
              let manual = parameters["manual_refresh"] as? NSNumber, isJSONBoolean(manual) else { return false }
        return manual.boolValue
    }

    /// Correlate the native envelope with Go's existing session and generation.
    public var diagnosticIdentity: String {
        let object = (try? JSONSerialization.jsonObject(with: params)) as? [String: Any]
        let session = object?["session_id"] as? String ?? ""
        let generation = object?["generation"].map { String(describing: $0) } ?? "unavailable"
        return "request_id=\(requestID) method=\(method) session_id=\(String(reflecting: session)) generation=\(generation)"
    }

    /// The iOS Stop transaction first asks Go to fence the captured activation
    /// (or pre-activation generation) and clean up without acknowledging failure.
    /// Only the acknowledgement flag changes; cleanup and acknowledgement retain the user's request/attempt identity.
    /// An already guarded cleanup has no preference or acknowledgement phase.
    func guardedStopCleanup() throws -> Self? {
        guard method == "Stop",
              var parameters = try JSONSerialization.jsonObject(with: params) as? [String: Any] else {
            throw IOSProviderMessageError.malformed
        }
        if let acknowledgement = parameters["acknowledge_failure"], !(acknowledgement is NSNull) {
            guard let number = acknowledgement as? NSNumber, isJSONBoolean(number) else {
                throw IOSProviderMessageError.malformed
            }
            if !number.boolValue { return nil }
        }
        parameters["acknowledge_failure"] = false
        return try Self(method: method, requestID: requestID,
                        params: JSONSerialization.data(withJSONObject: parameters, options: [.sortedKeys, .withoutEscapingSlashes]),
                        attemptID: attemptID)
    }

    public func encoded() throws -> Data {
        let parameters = try JSONSerialization.jsonObject(with: params, options: [.fragmentsAllowed])
        var value: [String: Any] = [
            "method": method,
            "params": parameters,
            "request_id": requestID,
            "version": Self.version,
        ]
        if let attemptID { value["attempt_id"] = attemptID }
        if let subscriptionRequestID { value["subscription_request_id"] = subscriptionRequestID }
        return try JSONSerialization.data(
            withJSONObject: value,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
    }

    public static func decode(_ data: Data) throws -> Self {
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let version = try int64(object["version"]),
              version == Int64(Self.version),
              let method = object["method"] as? String,
              let requestID = object["request_id"] as? String,
              let parameters = object["params"] else {
            throw IOSProviderMessageError.malformed
        }
        let attemptID = object["attempt_id"] as? String
        if let attemptID, !isAttemptIdentity(attemptID) {
            throw IOSProviderMessageError.malformed
        }
        let params = try JSONSerialization.data(
            withJSONObject: parameters,
            options: [.sortedKeys, .withoutEscapingSlashes, .fragmentsAllowed]
        )
        return try Self(method: method, requestID: requestID, params: params, attemptID: attemptID,
                        subscriptionRequestID: subscriptionIdentity(object["subscription_request_id"]))
    }

    fileprivate static func int64(_ value: Any?) throws -> Int64? {
        guard let value else { return nil }
        guard let number = value as? NSNumber,
              !isJSONBoolean(number),
              number.doubleValue.isFinite else {
            throw IOSProviderMessageError.malformed
        }
        let integer = number.int64Value
        guard number.compare(NSNumber(value: integer)) == .orderedSame else {
            throw IOSProviderMessageError.malformed
        }
        return integer
    }
}

/// Provider response envelope. The payload is the exact UTF-8
/// byte sequence returned by Go, carried as base64 so Swift never reserializes
/// or changes the inner JSON. The containing app validates this envelope and
/// then returns only the untouched inner Go bytes to the SwiftUI front-end.
public struct IOSProviderResponse: Equatable {
    public static let version = 1

    public let requestID: String
    public let kind: IOSProviderResponseKind
    public let payload: Data
    public let subscriptionRequestID: String?

    public init(requestID: String, kind: IOSProviderResponseKind = .go, payload: Data,
                subscriptionRequestID: String? = nil) throws {
        guard !requestID.isEmpty else {
            throw IOSProviderMessageError.malformed
        }
        self.requestID = requestID
        self.kind = kind
        self.payload = payload
        self.subscriptionRequestID = IOSProviderCommand.subscriptionIdentity(subscriptionRequestID)
    }

    public func encoded() throws -> Data {
        try jsonData()
    }

    public static func decode(
        _ data: Data,
        expectedRequestID: String
    ) throws -> Self {
        guard !expectedRequestID.isEmpty else {
            throw IOSProviderMessageError.malformed
        }
        guard let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let version = try IOSProviderCommand.int64(object["version"]),
              version == Int64(Self.version),
              let requestID = object["request_id"] as? String,
              let kindRaw = object["kind"] as? String,
              let kind = IOSProviderResponseKind(rawValue: kindRaw),
              let encodedPayload = object["payload"] as? String,
              !requestID.isEmpty,
              requestID == expectedRequestID,
              let payload = Data(base64Encoded: encodedPayload) else {
            throw IOSProviderMessageError.malformed
        }
        return try Self(requestID: requestID, kind: kind, payload: payload,
                        subscriptionRequestID: IOSProviderCommand.subscriptionIdentity(object["subscription_request_id"]))
    }

    private func jsonData() throws -> Data {
        var value: [String: Any] = [
            "kind": kind.rawValue,
            "payload": payload.base64EncodedString(),
            "request_id": requestID,
            "version": Self.version,
        ]
        if let subscriptionRequestID { value["subscription_request_id"] = subscriptionRequestID }
        return try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys, .withoutEscapingSlashes])
    }
}
