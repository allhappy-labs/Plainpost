import Foundation
@testable import PlainpostCoreBridge
import PlainpostCore
import PlainpostProtocolTypes
import XCTest

/// STO-5: a core answer `store_corrupt` is the damaged-storage prompt's signal, whatever the request. The bridge
/// reports it (`MailStorageDamageMonitor.shared`) for a submit's CallResult, typed or raw, and its refusal carries
/// it (`MailStorageDamaged.isDamage`), so the Mac's service keeps it typed across XPC.
final class MailStorageDamageBridgeTests: XCTestCase {
    override func setUp() { MailStorageDamageMonitor.shared.clear() }
    override func tearDown() { MailStorageDamageMonitor.shared.clear() }

    private func callResult(callID: Int, code: String) -> Data {
        Data(#"{"seq":1,"event":{"kind":"CallResult","callID":\#(callID),"response":{"ok":false,"error":{"code":"\#(code)","message":"core store: read rows: database disk image is malformed"}}}}"#.utf8)
    }

    private func route(_ raw: [Data], session: CoreSession = CoreSession()) async {
        let diagnostics = CoreDiagnostics(dataDirectory: FileManager.default.temporaryDirectory, role: .reader)
        let buffer = CoreEventBuffer(onDrop: {})
        let (stream, sink) = AsyncStream<Data>.makeStream(bufferingPolicy: .unbounded)
        for data in raw { sink.yield(data) }
        sink.finish()
        await PlainpostCore.route(stream, session: session, diagnostics: diagnostics, into: buffer)
    }

    func testATypedSubmitsStoreCorruptReportsTheDamage() async {
        await route([callResult(callID: 7, code: "internal")])
        XCTAssertFalse(MailStorageDamageMonitor.shared.isDamaged, "another refusal says nothing about the store")
        await route([callResult(callID: 8, code: "store_corrupt")])
        XCTAssertTrue(MailStorageDamageMonitor.shared.isDamaged)
    }

    func testARawSubmitsStoreCorruptReportsTheDamage() async throws {
        let session = CoreSession()
        let answered = Task<Data, any Error> {
            try await withCheckedThrowingContinuation { continuation in
                session.register(callID: 9, pending: .raw(continuation))
            }
        }
        // The continuation registers before the event arrives.
        try await Task.sleep(for: .milliseconds(50))
        await route([callResult(callID: 9, code: "store_corrupt")], session: session)
        _ = try await answered.value
        XCTAssertTrue(MailStorageDamageMonitor.shared.isDamaged)
    }

    func testTheRefusalCarriesTheDamage() throws {
        XCTAssertTrue(MailStorageDamaged.isDamage(PlainpostCore.CoreError.failed(code: .storeCorrupt, message: "malformed")))
        XCTAssertFalse(MailStorageDamaged.isDamage(PlainpostCore.CoreError.failed(code: .storeUnavailable, message: "")))
        XCTAssertFalse(MailStorageDamaged.isDamage(PlainpostCore.CoreError.closed))
        XCTAssertTrue(MailStorageDamaged.isDamage(MailStorageDamaged(detail: "x")))
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: Data(
            #"{"ok":false,"error":{"code":"store_corrupt","message":"database disk image is malformed"}}"#.utf8))
        XCTAssertThrowsError(try PlainpostCore.result(of: response)) { error in
            XCTAssertTrue(MailStorageDamaged.isDamage(error))
        }
    }
}
