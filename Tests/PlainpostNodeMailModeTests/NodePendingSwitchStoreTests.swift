import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostNodeMailMode

/// The pending switches the app keeps per Plainpost Account (the core's switcher decides and runs them, P6-sw):
/// what is recorded, kept and cleared, and how often the app checks while one waits.
@MainActor
final class NodePendingSwitchStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var defaults: UserDefaults!
    private var suite = ""

    override func setUp() {
        super.setUp()
        suite = "NodePendingSwitchStoreTests.\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suite)
    }

    override func tearDown() {
        defaults.removePersistentDomain(forName: suite)
        super.tearDown()
    }

    private func store(_ plainpostAccountID: String = "pp-1") -> NodePendingSwitchStore {
        NodePendingSwitchStore(defaults: defaults, plainpostAccountID: plainpostAccountID)
    }

    private let olhapi = AccountID("o")
    private let gmail = AccountID("g")

    /// A Direct account the Node also serves gets a pending switch once: one already waiting
    /// keeps its time, one stopped keeps its problem.
    func testRecordIfAbsentAddsOnlyNewAccounts() {
        store().record(olhapi, at: now)
        store().setProblem(.init(message: "Stopped", code: "provider_kind"), for: olhapi)
        store().recordIfAbsent([olhapi, gmail], at: now.addingTimeInterval(60))
        let entries = store().load()
        XCTAssertEqual(entries.map(\.accountID), [olhapi, gmail])
        XCTAssertEqual(entries[0].problem?.code, "provider_kind")
        XCTAssertEqual(entries[0].recordedAt, now)
        XCTAssertEqual(entries[1].recordedAt, now.addingTimeInterval(60))
        store().recordIfAbsent([gmail], at: now.addingTimeInterval(120))
        XCTAssertEqual(store().load()[1].recordedAt, now.addingTimeInterval(60))
    }

    func testTheStoreKeepsPendingSwitchesPerPlainpostAccountWithoutAddresses() throws {
        store().record(olhapi, at: now)
        store().record(gmail, at: now)
        XCTAssertEqual(store().load().map(\.accountID), [olhapi, gmail])
        XCTAssertTrue(store("pp-2").load().isEmpty, "another Plainpost Account doesn't inherit them")
        store().setProblem(.init(message: "Stopped", code: "provider_kind"), for: olhapi)
        XCTAssertEqual(store().load().first?.problem?.code, "provider_kind")
        store().record(olhapi, at: now)
        XCTAssertNil(store().load().first { $0.accountID == olhapi }?.problem, "moving again clears the problem")
        let raw = try XCTUnwrap(defaults.data(forKey: "plainpost.sync-node.pending-switch.v1.pp-1"))
        XCTAssertFalse(String(decoding: raw, as: UTF8.self).contains("@"), "no address is stored")
        store().clear(olhapi)
        store().clear(gmail)
        XCTAssertNil(defaults.data(forKey: "plainpost.sync-node.pending-switch.v1.pp-1"))
    }
}
