import Foundation
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// mail-actions-v1's Swift reader, through the core (agent-actions slice 5): every case of `validate.json`,
/// `policy.json`, `undo.json` and `taint.json` goes to the core's own rules (`core/policy/actionpolicy`, the one
/// implementation every app and the Node use) through `DebugMailActionVector`, on macOS and the iOS simulator, and the
/// answer must be the case's `expect`. The app never decides an action's policy itself: what this pins is that the core
/// the apps link answers the contract as the vectors say. An accepted action also round-trips through the generated
/// Swift type (`MailActionsV1.Action`), so what the apps encode is what the core reads.
final class MailActionsBridgeVectorTests: XCTestCase {
    private static let family = "mail-actions-v1"

    private var directory: URL?

    override func tearDown() {
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    private func openCore() throws -> PlainpostCore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mail-actions-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        return try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader, debugHooks: true))
    }

    private func run(_ file: CoreAPIV1.DebugMailActionVectorFile, _ name: String, _ core: PlainpostCore) throws {
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: name) { vector in
            let input = try String(decoding: JSONEncoder().encode(vector.input), as: UTF8.self)
            guard case .debugMailActionVectorResult(let answer) = try core.coreCall(.debugMailActionVector(.init(file: file, input: input))) else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "not a DebugMailActionVectorResult")
            }
            let got = try JSONDecoder().decode(ProtocolJSON.self, from: Data(answer.expect.utf8))
            try vector.expectEqual(got, vector.expect, "expect")
        }
        XCTAssertGreaterThan(result.ran, 0, name)
        XCTAssertEqual(result.skipped, 0, "\(name): every case runs on Swift through the bridge")
    }

    func testValidateThroughTheCore() throws { try run(.validate, "validate.json", openCore()) }
    func testPolicyThroughTheCore() throws { try run(.policy, "policy.json", openCore()) }
    func testUndoThroughTheCore() throws { try run(.undo, "undo.json", openCore()) }
    func testTaintThroughTheCore() throws { try run(.taint, "taint.json", openCore()) }

    /// An action the core accepts decodes into the generated Swift type and encodes to the same JSON.
    func testAcceptedActionsRoundTripThroughTheSwiftType() throws {
        struct Input: Decodable { let json: ProtocolJSON }
        struct Expect: Decodable { let accepted: ProtocolJSON? }
        var accepted = 0
        _ = try ProtocolVectors.forEachCase(family: Self.family, file: "validate.json") { vector in
            guard let want = try vector.decodeExpect(Expect.self).accepted else { return }
            let action = try JSONDecoder().decode(MailActionsV1.Action.self, from: vector.decodeInput(Input.self).json.data())
            let got = try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(action))
            try vector.expectEqual(got, want, "encoded")
            accepted += 1
        }
        XCTAssertGreaterThan(accepted, 10)
    }

    /// The reader's request is a debug hook: a core without them refuses it.
    func testTheVectorRequestNeedsDebugHooks() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mail-actions-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader))
        XCTAssertThrowsError(try core.coreCall(.debugMailActionVector(.init(file: .taint, input: "{}"))))
    }
}
