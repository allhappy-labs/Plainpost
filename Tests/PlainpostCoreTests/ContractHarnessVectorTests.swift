import Foundation
import PlainpostTestSupport
import XCTest

/// Reads the shared vector harness's self-test family (Protocol/contract-harness-v1), the Swift twin of
/// `TestVectorContractHarness` in Services/PlainpostGo/internal/contracttest. It runs on macOS and, through
/// Scripts/test-shared-ios.sh, on the iOS simulator, so it also proves `Protocol/` is found from both.
final class ContractHarnessVectorTests: XCTestCase {
    private struct Input: Decodable {
        let op: String
        let values: [ProtocolJSON]
    }

    private struct Expect: Decodable {
        let result: ProtocolJSON
    }

    private struct Unsupported: Error, CustomStringConvertible {
        let description: String
    }

    /// The family's tiny calculator. `multiply` is deliberately missing: its case is pending.
    private func calculate(_ input: Input) throws -> ProtocolJSON {
        switch input.op {
        case "add":
            return .integer(try input.values.reduce(Int64(0)) { sum, value in
                guard case .integer(let number) = value else { throw Unsupported(description: "add: \(value) is not an integer") }
                return sum + number
            })
        case "concat":
            return .string(try input.values.map { value in
                guard case .string(let text) = value else { throw Unsupported(description: "concat: \(value) is not a string") }
                return text
            }.joined())
        case "not":
            guard input.values.count == 1, case .bool(let flag) = input.values[0] else {
                throw Unsupported(description: "not: want one boolean, got \(input.values)")
            }
            return .bool(!flag)
        default:
            throw Unsupported(description: "unknown op \(input.op)")
        }
    }

    func testVectorContractHarness() throws {
        let run = try ProtocolVectors.forEachCase(family: "contract-harness-v1", file: "self-test.json") { vector in
            let expect = try vector.decodeExpect(Expect.self)
            try vector.expectEqual(try calculate(vector.decodeInput(Input.self)), expect.result)
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 5, skipped: 2, pendingIDs: ["multiply-not-built-yet", "add-pending-on-swift-only"]))
    }

    private struct LoaderInput: Decodable {
        let document: String
    }

    private struct LoaderExpect: Decodable {
        let accepted: Bool
    }

    /// Feeds each loader-v1 document to `ProtocolVectors.parse`; the Go twin is `TestVectorContractHarnessLoader`.
    func testVectorContractHarnessLoader() throws {
        let run = try ProtocolVectors.forEachCase(family: "contract-harness-v1", file: "loader-v1.json") { vector in
            let input = try vector.decodeInput(LoaderInput.self)
            let accepted: Bool
            var problem = ""
            do {
                _ = try ProtocolVectors.parse(Data(input.document.utf8), family: "x-v1", location: "x-v1/fixtures/f.json")
                accepted = true
            } catch {
                accepted = false
                problem = " (\(error))"
            }
            try vector.expectEqual(accepted, try vector.decodeExpect(LoaderExpect.self).accepted, "accepted\(problem)")
        }
        XCTAssertGreaterThan(run.ran, 0)
        XCTAssertEqual(run.skipped, 0)
    }

    func testPendingSides() throws {
        func pending(_ json: String) throws -> ProtocolVectorPending {
            try JSONDecoder().decode(ProtocolVectorPending.self, from: Data(json.utf8))
        }
        XCTAssertEqual(try pending(#""A-5""#), ProtocolVectorPending(go: "A-5", swift: "A-5"))
        XCTAssertEqual(try pending(#"{"go":"A-5"}"#), ProtocolVectorPending(go: "A-5", swift: nil))
        XCTAssertEqual(try pending(#"{"swift":"A-6"}"#), ProtocolVectorPending(go: nil, swift: "A-6"))
    }

    func testOutOfRangeIntegerIsRefused() {
        XCTAssertEqual(try JSONDecoder().decode(ProtocolJSON.self, from: Data("9223372036854775807".utf8)), .integer(.max))
        XCTAssertThrowsError(try JSONDecoder().decode(ProtocolJSON.self, from: Data("[1, {\"n\": 9223372036854775808}]".utf8)))
    }

    func testFailuresNameEveryFailingCase() throws {
        XCTAssertThrowsError(try ProtocolVectors.forEachCase(family: "contract-harness-v1", file: "self-test.json") { vector in
            if vector.id == "add-two-integers" { try vector.expectEqual(1, 2) }
            if vector.id == "concat-strings" { throw Unsupported(description: "boom") }
        }) { error in
            guard case .cases(let location, let failures)? = error as? ProtocolVectorError else {
                return XCTFail("unexpected error \(error)")
            }
            XCTAssertEqual(location, "contract-harness-v1/fixtures/self-test.json")
            XCTAssertEqual(failures.map(\.caseID), ["add-two-integers", "concat-strings"])
            XCTAssertTrue("\(error)".contains("[add-two-integers] result: got 1, want 2"), "\(error)")
            XCTAssertTrue("\(error)".contains("[concat-strings] boom"), "\(error)")
        }
    }

    func testJSONValuesKeepTheirTypes() throws {
        let value = try JSONDecoder().decode(ProtocolJSON.self, from: Data(#"[1, 1.5, true, false, null, "1", {"a": [0]}]"#.utf8))
        XCTAssertEqual(value, .array([.integer(1), .number(1.5), .bool(true), .bool(false), .null, .string("1"), .object(["a": .array([.integer(0)])])]))
        XCTAssertEqual(String(decoding: try value.data(), as: UTF8.self), #"[1,1.5,true,false,null,"1",{"a":[0]}]"#)
    }

    func testMissingFamilyNamesTheFile() {
        XCTAssertThrowsError(try ProtocolVectors.load(family: "no-such-family-v1", file: "x.json")) { error in
            XCTAssertTrue("\(error)".hasPrefix("no-such-family-v1/fixtures/x.json: can't read"), "\(error)")
        }
    }

    func testRunnableCasesLeaveOutPending() throws {
        let ids = try ProtocolVectors.runnableCases(family: "contract-harness-v1", file: "self-test.json").map(\.id)
        XCTAssertEqual(ids, ["add-two-integers", "add-negative-integer", "concat-strings", "not-keeps-booleans", "concat-pending-on-go-only"])
    }
}
