import Foundation
import XCTest
@testable import DobbyIOSLifecycleCore

final class IOSMemoryBoundaryTests: XCTestCase {
    func testPressureRequiresPositiveRecoveryMargin() {
        let mib: UInt64 = 1024 * 1024
        var pressure = IOSFlowPressure.effective(system: .normal, availableBytes: 2 * mib)
        XCTAssertEqual(pressure, .critical)
        pressure = .effective(system: .normal, availableBytes: 0, footprintBytes: 48_000_000, previous: pressure)
        XCTAssertEqual(pressure, .critical)
        pressure = .effective(system: .normal, availableBytes: 0, previous: pressure)
        XCTAssertEqual(pressure, .critical)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 8 * mib, previous: pressure), .critical)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 12 * mib, previous: pressure), .normal)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 0), .normal)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 4 * mib), .warning)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 8 * mib), .normal)
        XCTAssertEqual(IOSFlowPressure.effective(system: .critical, availableBytes: 20 * mib), .critical)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 0, footprintBytes: 50_000_000 - 4 * mib), .critical)
        XCTAssertEqual(IOSFlowPressure.effective(system: .normal, availableBytes: 0, footprintBytes: 50_000_000 - 8 * mib), .warning)
    }

    func testMailboxConfigurationLimitAndEmptyConfiguration() throws {
        let limit = IOSProviderLimits.configurationBytes
        for size in [0, limit - 1, limit] {
            let mailbox = try IOSConfigurationMailbox(requestID: "request", configuration: Data(repeating: 1, count: size))
            XCTAssertEqual(try IOSConfigurationMailbox.decode(mailbox.encoded()), mailbox)
        }
        XCTAssertThrowsError(try IOSConfigurationMailbox(requestID: "request", configuration: Data(count: limit + 1)))
        let mailbox = try IOSConfigurationMailbox(requestID: "request", configuration: Data(count: limit))
        var oversized = mailbox.encoded()
        oversized.append(0)
        XCTAssertThrowsError(try IOSConfigurationMailbox.decode(oversized))
        XCTAssertThrowsError(try IOSConfigurationMailbox(requestID: String(repeating: "a", count: IOSProviderLimits.requestIDBytes + 1), configuration: Data()))
    }

    func testOversizedMailboxDoesNotDispatchToGo() throws {
        let command = try IOSProviderCommand(method: "Configure", requestID: "request", params: Data("{}".utf8), attemptID: String(repeating: "a", count: 32))
        var mailbox = try IOSConfigurationMailbox(requestID: "request", configuration: Data(count: IOSProviderLimits.configurationBytes)).encoded()
        mailbox.append(0)
        var calls = 0
        _ = IOSProviderCommandHandler.dispatch(try command.encoded(), trace: false, tunnelID: "test",
            adoptAttempt: { _ in }, loadMailbox: { mailbox },
            callGo: { _, _, _, _ in calls += 1; return Data() },
            failure: { _, _ in Data("{\"ok\":false}".utf8) }, log: { _, _ in })
        XCTAssertEqual(calls, 0)
        XCTAssertThrowsError(try IOSProviderCommand.decode(Data(count: IOSProviderLimits.envelopeBytes + 1)))
    }
}
