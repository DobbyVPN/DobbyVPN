import Foundation
import NetworkExtension

struct VPNSetupFailure: LocalizedError {
    let operation: String
    let profile: String
    let original: Error

    var errorDescription: String? {
        let native = original as NSError
        let target = profile == "unknown" ? "VPN configurations" : "the \(profile) VPN configuration"
        return "Couldn’t \(operation) \(target). \(native.localizedDescription) (\(native.domain) \(native.code))."
    }
}

/// How far a readiness request may go in OS preferences.
enum VPNPreferenceAccess: Equatable {
    /// A user setup action: may create the profile (the iOS permission prompt).
    case setUp
    /// Passive readiness: never creates a profile; saves an existing one only
    /// when its control-mode defaults differ.
    case passive
    /// Readiness after a failed setup or before Stop: never writes preferences.
    case loadOnly
}

/// No usable provider profile exists, and this request may not create one.
struct VPNNotSetUp: Error {
    let reason: String
}

/// A prepared manager paired with whether this request may start it.
struct VPNPreparedManager {
    let manager: NETunnelProviderManager
    let canStart: Bool
}

/// Serial production preference workflow. Tests replace native API boundaries,
/// retaining real manager/protocol objects without invoking OS preference storage.
final class VPNPreferenceCoordinator {
    typealias Inventory = (@escaping ([NETunnelProviderManager]?, Error?) -> Void) -> Void
    typealias Operation = NativeVPNManagerPreferences.PreferenceOperation
    private let providerIdentifier: String
    private let name: String
    private let serverAddress: String
    private let loadInventory: Inventory
    private let save: Operation
    private let reload: Operation
    private let status: (NETunnelProviderManager) -> NEVPNStatus
    private let bind: (NETunnelProviderManager) -> Void
    private let log: (String, String) -> Void
    private let describeError: (Error) -> String
    private let preferenceQueue: DispatchQueue
    private var preferenceOperations: [(@escaping () -> Void) -> Void] = []
    private let intentLock = NSLock()
    private var onDemandEnableRevision: UInt64 = 0
    private var createManager: () -> NETunnelProviderManager
    private var applyDefaults: (NETunnelProviderManager) -> Void

    init(providerIdentifier: String, name: String, serverAddress: String,
         queue: DispatchQueue = DispatchQueue(label: "vpn.dobby.preferences"),
         load: @escaping Inventory = { NETunnelProviderManager.loadAllFromPreferences(completionHandler: $0) },
         save: @escaping Operation = { $0.saveToPreferences(completionHandler: $1) },
         reload: @escaping Operation = { $0.loadFromPreferences(completionHandler: $1) },
         status: @escaping (NETunnelProviderManager) -> NEVPNStatus = { $0.connection.status },
         create: (() -> NETunnelProviderManager)? = nil,
         apply: ((NETunnelProviderManager) -> Void)? = nil,
         bind: @escaping (NETunnelProviderManager) -> Void,
         log: @escaping (String, String) -> Void,
         describeError: @escaping (Error) -> String) {
        self.preferenceQueue = queue
        self.providerIdentifier = providerIdentifier
        self.name = name
        self.serverAddress = serverAddress
        self.loadInventory = load
        self.save = save
        self.reload = reload
        self.status = status
        self.bind = bind
        self.log = log
        self.describeError = describeError
        self.createManager = { NETunnelProviderManager() }
        self.applyDefaults = { _ in }
        self.createManager = create ?? { [unowned self] in self.makeManager() }
        self.applyDefaults = apply ?? { [unowned self] in self.applyProtocolDefaults(manager: $0) }
    }

    /// Cleanup does not wait for advisory preference callbacks. Unconfirmed
    /// delivery still disables native restart, but never acknowledges a row.
    func performStop(until deadline: TimeInterval, preferenceRevision: UInt64,
                     authorizeStop: @escaping () throws -> (Data, Bool),
                     acknowledgeStop: @escaping () throws -> Data) throws -> (Data, String?) {
        try performCommand(until: deadline) { complete in
            let initial = self.validateStop(until: deadline, authorizeStop)
            if case let .success(value) = initial, !value.1 {
                complete(.success((value.0, nil)))
                return
            }
            self.withPreferences { finished in
                let finish: (Result<(Data, String?), Error>) -> Void = { result in
                    complete(result)
                    finished()
                }
                let validation = initial.flatMap { _ in self.validateStop(until: deadline, authorizeStop) }
                if case let .success(value) = validation, !value.1 {
                    finish(.success((value.0, nil)))
                    return
                }
                guard self.stopPreferenceRevision() == preferenceRevision else {
                    finish(validation.map { ($0.0, Optional("Stop was superseded by a later Start")) })
                    return
                }
                self.performOnDemandChange(false) { error in
                    self.preferenceQueue.async {
                        self.finishStop(validation, preferenceError: error, until: deadline,
                                        acknowledgeStop: acknowledgeStop, complete: finish)
                    }
                }
            }
        }
    }

    private func validateStop(until deadline: TimeInterval, _ authorize: () throws -> (Data, Bool)) -> Result<(Data, Bool), Error> {
        Result {
            guard ProcessInfo.processInfo.systemUptime < deadline else { throw commandDeadlineError() }
            return try authorize()
        }
    }

    private func finishStop(_ validation: Result<(Data, Bool), Error>, preferenceError: Error?,
                            until deadline: TimeInterval, acknowledgeStop: () throws -> Data,
                            complete: (Result<(Data, String?), Error>) -> Void) {
        if let preferenceError {
            log("ERROR", "[provider] Stop could not disable On Demand:\n\(describeError(preferenceError))")
        }
        switch validation {
        case let .failure(error):
            complete(.failure(error))
        case let .success(value):
            if let preferenceError {
                complete(.success((value.0, describeError(preferenceError))))
                return
            }
            do {
                guard ProcessInfo.processInfo.systemUptime < deadline else { throw commandDeadlineError() }
                complete(.success((try acknowledgeStop(), nil)))
            } catch { complete(.failure(error)) }
        }
    }

    private func commandDeadlineError() -> NSError {
        NSError(domain: "DobbyVPN.OnDemand", code: 4,
                userInfo: [NSLocalizedDescriptionKey: "VPN preference operation did not complete before the command deadline"])
    }

    private func performCommand<T>(until deadline: TimeInterval,
                                   operation: @escaping (@escaping (Result<T, Error>) -> Void) -> Void) throws -> T {
        let completed = DispatchSemaphore(value: 0)
        let lock = NSLock()
        var result: Result<T, Error>?
        // This worker queue remains runnable while a native callback owns the
        // logical preference queue. Go cleanup never runs on the main thread.
        preferenceQueue.async {
            // A timed-out caller still owns native Stop cleanup, not acknowledgement.
            operation { value in
                lock.lock(); result = value; lock.unlock()
                completed.signal()
            }
        }
        guard completed.wait(timeout: .now() + max(0, deadline - ProcessInfo.processInfo.systemUptime)) == .success else {
            throw commandDeadlineError()
        }
        lock.lock(); defer { lock.unlock() }
        return try result!.get()
    }

    // A load/save/reload is one preference operation. Serializing only the
    // individual callbacks could let readiness save an old On Demand value
    // after an explicit Stop disabled it.
    private func withPreferences(_ operation: @escaping (@escaping () -> Void) -> Void) {
        preferenceQueue.async {
            self.preferenceOperations.append(operation)
            if self.preferenceOperations.count == 1 { self.runPreferenceOperation() }
        }
    }

    private func runPreferenceOperation() {
        guard let operation = preferenceOperations.first else { return }
        operation {
            self.preferenceQueue.async {
                self.preferenceOperations.removeFirst()
                self.runPreferenceOperation()
            }
        }
    }

    /// Loads the provider profile and prepares it for a control-mode start.
    /// Only `.setUp`, which follows an explicit user action and a short
    /// explanation, may create a profile; that save shows the iOS
    /// "Add VPN Configurations" prompt. Passive readiness never creates one.
    /// Load-only access binds an already-running saved provider before
    /// defaults migration, preserving passive observation without a start.
    /// `access` is read when the queued operation runs, so a request queued
    /// before a failed setup cannot save after it.
    func prepareManager(access: @escaping @autoclosure () -> VPNPreferenceAccess, trigger: String,
                        completion: @escaping (VPNPreparedManager?, Error?) -> Void) {
        withPreferences { finished in
            self.loadOrCreateManager(access: access, trigger: trigger) { prepared, error in
                completion(prepared, error)
                finished()
            }
        }
    }

    private func loadOrCreateManager(access currentAccess: @escaping () -> VPNPreferenceAccess, trigger: String,
                                     completion: @escaping (VPNPreparedManager?, Error?) -> Void) {
        let started = ProcessInfo.processInfo.systemUptime
        self.loadInventory { [weak self] managers, error in
            guard let self else { completion(nil, error); return }
            if let error {
                let failure = VPNSetupFailure(operation: "load", profile: "unknown", original: error)
                self.log("ERROR", "[provider] VPN setup trigger=\(trigger) operation=load profile=unknown elapsed=\(ProcessInfo.processInfo.systemUptime - started): \(self.describeError(error))")
                completion(nil, failure)
                return
            }
            let access = currentAccess()
            let matching = self.matchingManagers(managers ?? [])
            let selected: NETunnelProviderManager?
            do { selected = try self.selectManager(matching) }
            catch { completion(nil, error); return }
            if let existing = selected {
                if access == .loadOnly {
                    switch self.status(existing) {
                    case .connected, .connecting, .reasserting:
                        self.bind(existing)
                        completion(VPNPreparedManager(manager: existing, canStart: false), nil)
                        return
                    default:
                        break
                    }
                }
                let before = self.controlDefaults(existing)
                self.applyDefaults(existing)
                guard self.controlDefaults(existing) != before else {
                    self.bind(existing)
                    completion(VPNPreparedManager(manager: existing, canStart: true), nil)
                    return
                }
                guard access != .loadOnly else {
                    // Stop delivery and polling after setup failure cannot save defaults.
                    completion(nil, VPNNotSetUp(reason: "existing profile needs saved control-mode defaults"))
                    return
                }
                // Persist control-mode routing defaults before any start. An
                // in-memory fix is not sufficient because NetworkExtension
                // may reload the saved manager for the provider process. Save
                // only when they differ, so polling does not rewrite the profile.
                self.saveAndReload(existing, setup: (trigger, "existing", started)) { saved, error in
                    completion(saved.map { VPNPreparedManager(manager: $0, canStart: true) }, error)
                }
                return
            }
            guard access == .setUp else {
                completion(nil, VPNNotSetUp(reason: "no matching VPN configuration"))
                return
            }
            let created = self.createManager()
            self.saveAndReload(created, setup: (trigger, "new", started)) { saved, error in
                completion(saved.map { VPNPreparedManager(manager: $0, canStart: true) }, error)
            }
        }
    }

    /// Save completion acknowledges persistence. Reload that same native
    /// preference object before binding it for a subsequent start.
    private func saveAndReload(
        _ manager: NETunnelProviderManager,
        bind: Bool = true,
        setup: (trigger: String, profile: String, started: TimeInterval)? = nil,
        completion: @escaping (NETunnelProviderManager?, Error?) -> Void
    ) {
        let onDemand = manager.isOnDemandEnabled
        let ruleCount = manager.onDemandRules?.count ?? 0
        NativeVPNManagerPreferences.saveAndReload(
            manager,
            save: save, reload: reload,
            bind: bind ? self.bind : nil,
            completion: { saved, phase, error in
                if let error {
                    let operation = phase == .save ? "save" : "reload"
                    if let setup {
                        let elapsed = ProcessInfo.processInfo.systemUptime - setup.started
                        self.log("ERROR", "[provider] VPN setup trigger=\(setup.trigger) operation=\(operation) profile=\(setup.profile) " +
                                 "elapsed=\(elapsed) on_demand=\(onDemand) rule_count=\(ruleCount): \(self.describeError(error))")
                        completion(saved, VPNSetupFailure(operation: operation, profile: setup.profile, original: error))
                        return
                    }
                    self.log("ERROR", "[provider] preference \(operation) failed:\n\(self.describeError(error))")
                }
                completion(saved, error)
            }
        )
    }

    private func matchingManagers(_ managers: [NETunnelProviderManager]) -> [NETunnelProviderManager] {
        NativeVPNManagerPreferences.matching(managers, provider: providerIdentifier)
    }

    private func selectManager(_ matching: [NETunnelProviderManager]) throws -> NETunnelProviderManager? {
        try NativeVPNManagerPreferences.select(matching, status: status)
    }

    private func makeManager() -> NETunnelProviderManager {
        let manager = NETunnelProviderManager()
        manager.localizedDescription = name
        manager.protocolConfiguration = makeDefaultProtocol()
        manager.isEnabled = true
        manager.isOnDemandEnabled = false
        return manager
    }

    /// The fields `applyDefaults` controls, so an unchanged profile is not re-saved.
    private func controlDefaults(_ manager: NETunnelProviderManager) -> String {
        let proto = manager.protocolConfiguration as? NETunnelProviderProtocol
        let configuration = (proto?.providerConfiguration ?? [:]).map { "\($0.key)=\($0.value)" }.sorted()
        var fields = ["\(manager.isEnabled)", "\(proto != nil)", proto?.providerBundleIdentifier ?? "",
                      proto?.serverAddress ?? "", "\(configuration)", "\(proto?.includeAllNetworks ?? false)",
                      "\(proto?.excludeLocalNetworks ?? false)", "\(proto?.enforceRoutes ?? false)"]
        if #available(iOS 16.4, macOS 13.3, *) {
            fields += ["\(proto?.excludeCellularServices ?? false)", "\(proto?.excludeAPNs ?? false)"]
        }
        if #available(iOS 17.4, macOS 14.4, *) { fields.append("\(proto?.excludeDeviceCommunication ?? false)") }
        return fields.joined(separator: "|")
    }

    private func applyProtocolDefaults(manager: NETunnelProviderManager) {
        let proto = (manager.protocolConfiguration as? NETunnelProviderProtocol) ?? NETunnelProviderProtocol()
        applyProtocolDefaults(proto)
        manager.protocolConfiguration = proto
        manager.isEnabled = true
    }

    private func makeDefaultProtocol() -> NETunnelProviderProtocol {
        let proto = NETunnelProviderProtocol()
        proto.providerConfiguration = ["mode": "control"]
        applyProtocolDefaults(proto)
        return proto
    }

    private func applyProtocolDefaults(_ proto: NETunnelProviderProtocol) {
        proto.providerBundleIdentifier = providerIdentifier
        proto.serverAddress = serverAddress
        proto.providerConfiguration = ["mode": "control"]
        // Control mode must not claim all traffic before Go owns a generation
        // and the provider applies settings at its AcquireTunnel callback.
        proto.includeAllNetworks = false
        proto.excludeLocalNetworks = false
        proto.enforceRoutes = false
        if #available(iOS 16.4, macOS 13.3, *) {
            proto.excludeCellularServices = false
            proto.excludeAPNs = false
        }
        if #available(iOS 17.4, macOS 14.4, *) { proto.excludeDeviceCommunication = false }
    }

    /// Native enable intent only; Go remains authoritative for activation ownership.
    func stopPreferenceRevision() -> UInt64 {
        intentLock.lock()
        defer { intentLock.unlock() }
        return onDemandEnableRevision
    }

    func disableOnDemand(forStopRevision revision: UInt64, completion: @escaping (Error?) -> Void) {
        withPreferences { finished in
            guard self.stopPreferenceRevision() == revision else {
                completion(nil)
                finished()
                return
            }
            self.performOnDemandChange(false) { error in
                completion(error)
                finished()
            }
        }
    }

    func changeOnDemand(_ enabled: Bool, completion: @escaping (Error?) -> Void) {
        if enabled {
            intentLock.lock()
            onDemandEnableRevision &+= 1
            intentLock.unlock()
        }
        withPreferences { finished in
            self.performOnDemandChange(enabled) { error in
                completion(error)
                finished()
            }
        }
    }

    private func performOnDemandChange(_ enabled: Bool, completion: @escaping (Error?) -> Void) {
        self.loadInventory { [weak self] managers, error in
            guard let self else { completion(error); return }
            if let error { completion(error); return }
            let matching = self.matchingManagers(managers ?? [])
            if !enabled {
                self.disableOnDemand(matching, completion: completion)
                return
            }
            let manager: NETunnelProviderManager
            do {
                guard let selected = try self.selectManager(matching) else {
                    completion(NSError(domain: "DobbyVPN.OnDemand", code: 2,
                        userInfo: [NSLocalizedDescriptionKey: "Connect once to create the VPN configuration."]))
                    return
                }
                manager = selected
            } catch { completion(error); return }
            self.applyOnDemandRules(manager, enabled: true)
            self.saveOnDemand(manager, enabled: true, completion: completion)
        }
    }

    private func applyOnDemandRules(_ manager: NETunnelProviderManager, enabled: Bool) {
        let connect = NEOnDemandRuleConnect()
        connect.interfaceTypeMatch = .any
        manager.onDemandRules = [connect]
        manager.isOnDemandEnabled = enabled
    }

    private func saveOnDemand(_ manager: NETunnelProviderManager, enabled: Bool,
                              completion: @escaping (Error?) -> Void) {
        saveAndReload(manager, bind: enabled) { saved, error in
            if let error { completion(error); return }
            guard saved?.isOnDemandEnabled == enabled else {
                completion(NSError(domain: "DobbyVPN.OnDemand", code: 3,
                    userInfo: [NSLocalizedDescriptionKey: "Saved On Demand preference did not match the requested value."]))
                return
            }
            self.log("INFO", "[provider] On Demand enabled=\(enabled)")
            completion(nil)
        }
    }

    // Try every matching configuration, retaining every original failure. A
    // failed preference must never prevent disabling the remaining managers.
    private func disableOnDemand(_ managers: [NETunnelProviderManager],
                                 completion: @escaping (Error?) -> Void) {
        VPNPreferenceOperations.performSequentially(managers, perform: { index, manager, done in
            manager.isOnDemandEnabled = false
            self.saveOnDemand(manager, enabled: false) { error in
                if let error {
                    self.log("ERROR", "[provider] On Demand disable failed manager=\(index):\n\(self.describeError(error))")
                }
                done(error)
            }
        }, completion: { failures in
            if failures.isEmpty { completion(nil) }
            else {
                completion(NSError(domain: "DobbyVPN.OnDemand", code: 5,
                    userInfo: [NSLocalizedDescriptionKey: "Could not disable On Demand on every matching VPN configuration.",
                               "underlyingErrors": failures,
                               NSUnderlyingErrorKey: failures[0]]))
            }
        })
    }

}
