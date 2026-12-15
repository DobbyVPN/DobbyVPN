import Darwin
import DobbyVPNRuntime
import Foundation
import IOSIntegration
import Network
import NetworkExtension

extension PacketTunnelProvider {
    func handleGoPublishedState(sessionID: String?, generation: Int64, state: String?, failureCode: String?) {
        logResources("state-\(state ?? "unknown")")
        // State is a wake hint only. ReleaseTunnel is the sole settings cleanup path.
        logs.writeLog(log: "Go state session=\(sessionID ?? "") generation=\(generation) state=\(state ?? "") failure=\(failureCode ?? "")")
    }

    private func tunnelResult(fd: Int32? = nil, error: Error? = nil, pending: Bool) -> String {
        var result: [String: Any] = ["cleanup_pending": pending]
        if let fd { result["fd"] = fd }
        if let error { result["error"] = diagnosticErrorDescription(error) }
        do {
            return String(decoding: try JSONSerialization.data(withJSONObject: result), as: UTF8.self)
        } catch {
            logs.writeLog(level: "ERROR", log: "encode tunnel result: \(String(reflecting: error))")
            return ""
        }
    }

    func acquireTunnel(sessionID: String?, generation: Int64, dnsServersJSON: String?) -> String {
        settingsQueue.sync {
            guard networkSession == nil else {
                let error = NSError(domain: "DobbyVPN.TUN", code: 2, userInfo: [NSLocalizedDescriptionKey: "Tunnel network is already owned"])
                return tunnelResult(error: error, pending: true)
            }
            let dnsServers: [String]
            do {
                dnsServers = try parseDnsServers(dnsServersJSON)
                _ = try physicalNetworkContext()
            } catch {
                logs.writeLog(level: "ERROR", log: "prepare tunnel network context: \(diagnosticErrorDescription(error))")
                return tunnelResult(error: error, pending: false)
            }
            networkSession = sessionID
            networkGeneration = generation
            let error = settingsOwner.apply(session: sessionID ?? "", generation: generation) { completed in
                self.setTunnelNetworkSettings(self.fixedTunnelSettings(dnsServers: dnsServers), completionHandler: completed)
            }
            if let error { return tunnelResult(error: error, pending: true) }
            let rawDescriptor = DobbyvpnGetTunnelFileDescriptor()
            guard rawDescriptor >= 0, rawDescriptor <= Int(Int32.max) else {
                let error = NSError(domain: "DobbyVPN.TUN", code: 1, userInfo: [NSLocalizedDescriptionKey: "TUN descriptor unavailable: \(rawDescriptor)"])
                return tunnelResult(error: error, pending: true)
            }
            let descriptor = dup(Int32(rawDescriptor))
            guard descriptor >= 0 else {
                return tunnelResult(error: NSError(domain: NSPOSIXErrorDomain, code: Int(errno)), pending: true)
            }
            recordProtection(true, sessionID: sessionID, generation: generation)
            return tunnelResult(fd: descriptor, pending: true)
        }
    }

    func releaseTunnel(sessionID: String?, generation: Int64, timeoutMillis: Int64) -> String {
        settingsQueue.sync {
            let attempt = DiagnosticsAttempt.current
            let started = DiagnosticFiles.monotonicNow()
            // The OS settings release can block on the system; record that it
            // was entered before calling it, then its outcome after.
            logs.writeStage(
                operation: "os-teardown", stage: "tun-settings-release", role: "ios-tunnel",
                phase: "begin", attemptID: attempt)
            let error = settingsOwner.release(session: sessionID ?? "", generation: generation, timeout: Double(timeoutMillis) / 1000) { completed in
                self.setTunnelNetworkSettings(nil, completionHandler: completed)
            }
            logs.writeStage(
                operation: "os-teardown", stage: "tun-settings-release", role: "ios-tunnel",
                phase: "end", attemptID: attempt,
                fields: error.map { ["error": String(reflecting: $0)] } ?? [:],
                result: error == nil ? "ok" : "failed",
                elapsedMs: DiagnosticFiles.elapsedMs(since: started))
            if error == nil && networkSession == sessionID && networkGeneration == generation {
                networkSession = nil
                networkGeneration = -1
                recordProtection(false)
            }
            return tunnelResult(error: error, pending: error != nil)
        }
    }

    func underlyingNetwork(sessionID: String?, generation: Int64) -> String {
        settingsQueue.sync {
            do {
                guard networkSession == sessionID && networkGeneration == generation else {
                    throw NSError(domain: "DobbyVPN.DNS", code: 3, userInfo: [NSLocalizedDescriptionKey: "Underlying network owner is obsolete"])
                }
                return String(decoding: try JSONSerialization.data(withJSONObject: physicalNetworkContext()), as: UTF8.self)
            } catch {
                logs.writeLog(level: "ERROR", log: "underlying resolver context: \(diagnosticErrorDescription(error))")
                return tunnelResult(error: error, pending: networkSession != nil)
            }
        }
    }

    private func physicalNetworkContext() throws -> [String: Any] {
        if let path = pathMonitor?.currentPath { updatePhysicalPath(path) }
        physicalPathLock.lock()
        defer { physicalPathLock.unlock() }
        guard let path = physicalPath, path.status == .satisfied,
              let interface = path.availableInterfaces.first(where: {
                  $0.type != .loopback && !$0.name.hasPrefix("utun") && path.usesInterfaceType($0.type)
              }) else {
            throw NSError(domain: "DobbyVPN.DNS", code: 4, userInfo: [NSLocalizedDescriptionKey: "Physical network is unavailable"])
        }
        return ["revision": "\(physicalRevision):\(interface.index)", "interface_index": interface.index]
    }

    @discardableResult
    private func updatePhysicalPath(_ path: Network.NWPath) -> UInt64 {
        physicalPathLock.lock()
        if physicalPath != path {
            physicalPath = path
            physicalRevision += 1
        }
        let revision = physicalRevision
        physicalPathLock.unlock()
        return revision
    }

    private func fixedTunnelSettings(dnsServers: [String]) -> NEPacketTunnelNetworkSettings {
        let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "254.1.1.1")
        settings.mtu = 1280 // IPv6 minimum; matches the shared packet stack.
        settings.ipv4Settings = NEIPv4Settings(
            addresses: ["198.18.0.1"],
            subnetMasks: ["255.255.0.0"]
        )
        settings.ipv4Settings?.includedRoutes = [NEIPv4Route.default()]
        settings.ipv6Settings = NEIPv6Settings(
            addresses: ["fd00:dbb::1"],
            networkPrefixLengths: [NSNumber(value: 128)]
        )
        settings.ipv6Settings?.includedRoutes = [NEIPv6Route.default()]
        settings.dnsSettings = NEDNSSettings(servers: dnsServers)
        settings.dnsSettings?.matchDomains = [""]
        return settings
    }

    private func parseDnsServers(_ dnsServersJSON: String?) throws -> [String] {
        guard let raw = dnsServersJSON, let data = raw.data(using: .utf8) else {
            throw NSError(
                domain: "DobbyVPN.DNS",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "VPN DNS server list is missing"]
            )
        }
        let value = try JSONSerialization.jsonObject(with: data)
        guard let servers = value as? [String], !servers.isEmpty,
              servers.allSatisfy({ !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }) else {
            throw NSError(
                domain: "DobbyVPN.DNS",
                code: 2,
                userInfo: [NSLocalizedDescriptionKey: "VPN DNS server list is invalid or empty"]
            )
        }
        return servers
    }

    func startPathLogging() {
        // Resolver ownership follows the provider's physical path, independently
        // of the retained packet-tunnel settings and the active protocol.
        let monitor = Network.NWPathMonitor()
        let pathQueue = DispatchQueue(label: "vpn.dobby.app.tunnel.path.\(tunnelId)")
        pathMonitor = monitor
        let monitorID = ObjectIdentifier(monitor)
        subscriptionPathLock.lock()
        subscriptionPathMonitor = monitorID
        subscriptionPath = nil
        subscriptionPathLock.unlock()

        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let revision = self.updatePhysicalPath(path)
            self.subscriptionPathLock.lock()
            if self.subscriptionPathMonitor == monitorID {
                // This only cancels manual subscription I/O. It cannot wait behind
                // the command queue, which may be waiting for the old connection.
                if let previous = self.subscriptionPath, previous != path {
                    DobbyvpnSubscriptionPathChanged()
                }
                self.subscriptionPath = path
            }
            self.subscriptionPathLock.unlock()
            let status = path.status
            let ifaces = path.availableInterfaces.map { "\($0.name)[\(self.interfaceTypeKey($0.type))]" }.joined(separator: ",")
            let expensive = path.isExpensive
            let constrained = path.isConstrained
            let signature = "status=\(status) ifaces=[\(ifaces)] expensive=\(expensive) " +
                "constrained=\(constrained) supportsIPv4=\(path.supportsIPv4) " +
                "supportsIPv6=\(path.supportsIPv6)"
            let uplink = path.availableInterfaces.first {
                $0.type != .loopback && !$0.name.hasPrefix("utun") && path.usesInterfaceType($0.type)
            }
            let flowPath = "\(status):\(uplink?.index ?? 0):\(path.supportsIPv4):\(path.supportsIPv6)"
            if let previous = self.lastFlowPath, previous != flowPath {
                self.retirePhysicalPathFlows(revision: revision)
            }
            self.lastFlowPath = flowPath
            if self.lastPathSignature != signature {
                let previous = self.lastPathSignature ?? "(none)"
                self.lastPathSignature = signature
                if previous != "(none)" {
                    self.logs.writeLog(log: "[tunnel:\(self.tunnelId)] [Interfaces] NETWORK_CHANGED: \(previous) -> \(signature)")
                }
                self.logs.writeLog(log: "[tunnel:\(self.tunnelId)] PATH_UPDATE \(signature)")
                if expensive && constrained {
                    self.logs.writeLog(level: "WARN", log: "[tunnel:\(self.tunnelId)] path is both expensive and constrained")
                }
                if status == .unsatisfied {
                    self.logs.writeLog(level: "WARN", log: "[tunnel:\(self.tunnelId)] path is unsatisfied")
                }
                for iface in path.availableInterfaces {
                    self.logs.writeLog(
                        log: "[tunnel:\(self.tunnelId)] [Interfaces] INTERFACE name=\(iface.name) " +
                            "type=\(self.interfaceTypeKey(iface.type)) raw=\(iface.type)"
                    )
                }
            }
        }

        monitor.start(queue: pathQueue)
        logs.writeLog(log: "[tunnel:\(tunnelId)] NWPathMonitor started")
    }

    func logInitialNetworkPath(timeout: TimeInterval) {
        let monitor = Network.NWPathMonitor()
        let startupPathQueue = DispatchQueue(label: "vpn.dobby.app.tunnel.startup-path.\(tunnelId)")
        let semaphore = DispatchSemaphore(value: 0)
        let lock = NSLock()
        var captured = false

        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            self.updatePhysicalPath(path)
            lock.lock()
            if captured {
                lock.unlock()
                self.logs.writeLog(log: "[tunnel:\(self.tunnelId)] STARTUP_NETWORK: duplicate path update ignored")
                return
            }
            captured = true
            lock.unlock()

            let ifaces = path.availableInterfaces.map { "\($0.name):\(self.interfaceTypeKey($0.type))" }.joined(separator: ",")
            self.logs.writeLog(
                log: "[tunnel:\(self.tunnelId)] STARTUP_NETWORK status=\(path.status) ifaces=[\(ifaces)] " +
                    "expensive=\(path.isExpensive) constrained=\(path.isConstrained) " +
                    "supportsIPv4=\(path.supportsIPv4) supportsIPv6=\(path.supportsIPv6)"
            )
            semaphore.signal()
        }

        logs.writeLog(log: "[tunnel:\(tunnelId)] STARTUP_NETWORK: starting temporary NWPathMonitor timeoutMs=\(Int(timeout * 1000))")
        monitor.start(queue: startupPathQueue)
        if semaphore.wait(timeout: .now() + timeout) == .timedOut {
            logs.writeLog(level: "WARN", log: "[tunnel:\(tunnelId)] timed out waiting for initial network path")
        } else {
            logs.writeLog(log: "[tunnel:\(tunnelId)] STARTUP_NETWORK: initial path captured")
        }
        monitor.cancel()
        logs.writeLog(log: "[tunnel:\(tunnelId)] STARTUP_NETWORK: temporary NWPathMonitor cancelled")
    }

    private func interfaceTypeKey(_ type: Network.NWInterface.InterfaceType) -> String {
        switch type {
        case .wifi:
            return "wifi"
        case .cellular:
            return "cellular"
        case .wiredEthernet:
            return "ethernet"
        case .loopback:
            return "loopback"
        case .other:
            return "other"
        @unknown default:
            return "unknown"
        }
    }

    func teardownForStop(reason: String, operationID: String = "ios-stop-\(UUID().uuidString)", completionHandler: @escaping () -> Void) async {
        let started = ProcessInfo.processInfo.systemUptime
        logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] begin operation_id=\(operationID) reason=\(reason)")
        // The app's Stop command set the attempt; a stop the OS started keeps
        // the identity of the attempt whose resources are being released.
        let attempt = DiagnosticsAttempt.current
        logs.writeStage(operation: "os-teardown", stage: "teardown", role: "ios-tunnel",
                        phase: "begin", attemptID: attempt)
        IOSProviderStopBoundary.perform(
            stopGoSessionAndWait: {
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] Go stop begin operation_id=\(operationID)")
                let failure = DobbyvpnStopSessionAndWait(operationID)
                logs.writeLog(level: failure.isEmpty ? "INFO" : "ERROR", log: "[tunnel:\(tunnelId)] [teardown] Go stop end operation_id=\(operationID) elapsed=\(ProcessInfo.processInfo.systemUptime - started) error=\(failure)")
                return failure
            },
            releasePlatformCallbacks: {
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] callback release begin operation_id=\(operationID)")
                callbackBridge = nil
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] callback release end operation_id=\(operationID)")
            },
            stopPathMonitoring: {
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] path stop begin operation_id=\(operationID)")
                subscriptionPathLock.lock()
                subscriptionPathMonitor = nil
                subscriptionPath = nil
                subscriptionPathLock.unlock()
                pathMonitor?.cancel()
                pathMonitor = nil
                lastPathSignature = nil
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] path stop end operation_id=\(operationID)")
            },
            completeOSStop: { failure in
                if !failure.isEmpty {
                    logs.writeLog(level: "ERROR", log: "[tunnel:\(tunnelId)] Go shutdown retains resources operation_id=\(operationID): \(failure)")
                }
                logs.writeLog(log: "[tunnel:\(tunnelId)] [teardown] end operation_id=\(operationID) reason=\(reason) cleanup_complete=\(failure.isEmpty) elapsed=\(ProcessInfo.processInfo.systemUptime - started)")
                logs.writeStage(operation: "os-teardown", stage: "teardown", role: "ios-tunnel",
                                phase: "end", attemptID: attempt,
                                result: failure.isEmpty ? "ok" : "failed",
                                elapsedMs: DiagnosticFiles.elapsedMs(since: started))
                logs.writeLog(log: "[tunnel:\(tunnelId)] stopTunnel completion begin operation_id=\(operationID)")
                completionHandler()
                logs.writeLog(log: "[tunnel:\(tunnelId)] stopTunnel completion end operation_id=\(operationID)")
            },
            recordStage: { stage, phase, result, elapsedMs, extra in
                self.logs.writeStage(operation: "os-teardown", stage: stage, role: "ios-tunnel",
                                     phase: phase, attemptID: attempt, fields: extra,
                                     result: result, elapsedMs: elapsedMs)
            }
        )
    }
}
