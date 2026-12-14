import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostSecrets
import XCTest
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// Reset Mail Storage over XPC (R4-F4) and its "Reset anyway" (phase 7 decision 6, P7-u2): the plain reset never
/// forces the core, Reset anyway always does, only the app may ask either, and the core's `calendar_busy` comes back
/// to the app typed so it can offer Reset anyway.
final class MailStorageResetXPCTests: XCTestCase {
    func testOnlyTheAppMayResetOrResetAnyway() {
        for method in [PlainpostServiceMethod.resetMailStorage, .resetMailStorageAnyway] {
            for capability in PlainpostClientCapability.allCases {
                XCTAssertEqual(PlainpostClientValidator.permits(method, for: capability), capability == .app, "\(method) for \(capability)")
            }
        }
    }

    func testTheResetPassesForceOnlyForResetAnyway() async {
        let forces = ResetForces()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), resetMailStorage: { force in forces.append(force) })
        let service = listener.exportedService(for: .app)
        let plain = await Self.reset(service, anyway: false)
        let anyway = await Self.reset(service, anyway: true)
        XCTAssertNil(plain)
        XCTAssertNil(anyway)
        XCTAssertEqual(forces.values, [false, true])
    }

    func testAnotherClientIsRefusedBeforeTheReset() async {
        let forces = ResetForces()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), resetMailStorage: { force in forces.append(force) })
        for anyway in [false, true] {
            let error = await Self.reset(listener.exportedService(for: .cli), anyway: anyway)
            XCTAssertEqual(error.map(PlainpostServiceClientError.init(dto:)), .clientUnauthorized)
        }
        XCTAssertEqual(forces.values, [])
    }

    func testCalendarBusyReachesTheAppTyped() async {
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), resetMailStorage: { _ in throw MailStorageCalendarBusy(steps: 3) })
        let error = await Self.reset(listener.exportedService(for: .app), anyway: false)
        XCTAssertEqual(error.map(PlainpostServiceClientError.init(dto:)), .calendarBusy)
        // The detail round-trips alone too, and stays apart from the other operationFailed details.
        XCTAssertEqual(PlainpostServiceClientError(dto: PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.calendarBusy)), .calendarBusy)
        XCTAssertNotEqual(PlainpostServiceClientError.calendarBusyDetail, PlainpostServiceClientError.deliveryUncertainDetail)
        XCTAssertNil(MailActionRefusal(rawValue: PlainpostServiceClientError.calendarBusyDetail))
        XCTAssertNil(AIProviderFailure(rawValue: PlainpostServiceClientError.calendarBusyDetail))
        XCTAssertNil(MicrosoftSetupFailure(rawValue: PlainpostServiceClientError.calendarBusyDetail))
    }

    /// STO-5: a damaged store reaches the app typed, whichever error carried it in the service, and the app's
    /// damaged-storage prompt hears it.
    func testADamagedStoreReachesTheAppTypedAndAsks() {
        MailStorageDamageMonitor.shared.clear()
        defer { MailStorageDamageMonitor.shared.clear() }
        for error in [MailStorageDamaged(detail: "malformed") as any Error, PlainpostServiceClientError.storeCorrupt] {
            let dto = PlainpostServiceErrorMapper.dto(from: error)
            XCTAssertEqual(dto.code, .operationFailed)
            XCTAssertEqual(dto.detail, PlainpostServiceClientError.storeCorruptDetail)
            XCTAssertEqual(PlainpostServiceClientError(dto: dto), .storeCorrupt)
        }
        XCTAssertTrue(MailStorageDamageMonitor.shared.isDamaged)
        let details = [PlainpostServiceClientError.deliveryUncertainDetail, PlainpostServiceClientError.calendarBusyDetail]
        XCTAssertFalse(details.contains(PlainpostServiceClientError.storeCorruptDetail))
        XCTAssertNil(MailActionRefusal(rawValue: PlainpostServiceClientError.storeCorruptDetail))
        XCTAssertNil(AIProviderFailure(rawValue: PlainpostServiceClientError.storeCorruptDetail))
        XCTAssertNil(MicrosoftSetupFailure(rawValue: PlainpostServiceClientError.storeCorruptDetail))
    }

    /// A mail action's known failure crosses XPC as its refusal, so the Mac app shows the
    /// iPhone's copy; an unknown one stays `operationFailed`, and a damaged store stays itself.
    func testAMailActionFailureCrossesXPCAsItsKind() {
        let cases: [(any Error, PlainpostServiceClientError)] = [
            (NodeMailModeStoreError.generationConflict, .mailActionRefused(.listOutOfDate)),
            (NodeMailModeStoreError.mirrorScopeChanged, .mailActionRefused(.accountSourceChanged)),
            (URLError(.notConnectedToInternet), .mailActionRefused(.offline)),
            (MailActionKnownFailure(.mayHaveGoneThrough), .mailActionRefused(.mayHaveGoneThrough)),
            (NodeMailModeStoreError.invalidMailIntent, .operationFailed),
            (PlainpostError.validationFailed(TrashDelete.noTrashMessage), .mailActionRefused(.noTrash)),
        ]
        for (error, expected) in cases {
            let dto = PlainpostServiceErrorMapper.dto(from: MailActionFailure.forTransport(error, action: "test"))
            XCTAssertEqual(PlainpostServiceClientError(dto: dto), expected, "\(error)")
        }
        let damaged = MailActionFailure.forTransport(MailStorageDamaged(detail: "malformed"), action: "test")
        XCTAssertTrue(damaged is MailStorageDamaged)
        for kind in MailActionFailureKind.allCases {
            // The kind crosses as its code, and reads back as the same kind.
            let dto = PlainpostServiceErrorMapper.dto(from: MailActionKnownFailure(kind))
            XCTAssertEqual(dto.detail, kind.refusal.rawValue)
            XCTAssertEqual(PlainpostServiceClientError(dto: dto), .mailActionRefused(kind.refusal))
            XCTAssertEqual(kind.refusal.failureKind, kind)
            XCTAssertEqual(kind.refusal.message, kind.message)
        }
        XCTAssertNil(MailActionRefusal.noTrash.failureKind)
    }

    private static func reset(_ service: PlainpostServiceXPCProtocol, anyway: Bool) async -> PlainpostXPCErrorDTO? {
        await withCheckedContinuation { continuation in
            if anyway {
                service.resetMailStorageAnyway { continuation.resume(returning: $0) }
            } else {
                service.resetMailStorage { continuation.resume(returning: $0) }
            }
        }
    }

    private static func coordinator() -> PlainpostServiceLifecycleCoordinator {
        PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: CoreChannelLockedVaultKeyProvider()),
            prepareForegroundUnlock: {}, beginVaultLockdown: {}, confirmVaultLocked: {}, reopenRuntimeConstruction: {}
        )
    }
}

private final class ResetForces: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [Bool] = []
    var values: [Bool] { lock.withLock { stored } }
    func append(_ force: Bool) { lock.withLock { stored.append(force) } }
}
