import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostTestSupport

/// Integration-target ownership runs the language-neutral Task 4 corpus
/// through the shared strict decoder and then real semantic transports.
final class ProviderFixtureConformanceTests: XCTestCase {
    func testStrictlyDecodesEverySharedFixture() throws {
        for name in Self.documents {
            let document = try ProviderFixtureDocumentDecoder.load(name)
            XCTAssertEqual(document.schemaVersion, 1, name)
            XCTAssertEqual(document.caseIDs.count, document.cases.count, name)
            switch document.kind {
            case .imap:
                XCTAssertEqual(Set(try ProviderFixtureDocumentDecoder.imapOperations(document).map(\.id)), document.caseIDs, name)
            case .smtp:
                XCTAssertEqual(Set(try ProviderFixtureDocumentDecoder.smtpOperations(document).map(\.id)), document.caseIDs, name)
            case .mime:
                XCTAssertTrue(document.operations.isEmpty, name)
            }
        }
    }

    func testMIMEFixtureDecoderRejectsMalformedGeneratorShapes() throws {
        let validGenerator: [String: Any] = [
            "kind": "repeated_parts",
            "dimension": "attachment_count",
            "accepted": 256,
            "rejected": 257,
        ]
        let malformedPluralShapes: [(String, Any)] = [
            ("wrong-type", "repeated_parts"),
            ("empty", [] as [Any]),
            ("multiple", [validGenerator, validGenerator, validGenerator]),
            ("unknown", [validGenerator.merging(["unexpected": true]) { _, replacement in replacement }]),
        ]
        for (name, shape) in malformedPluralShapes {
            var root = try Self.root("mime-corpus.json")
            var cases = try Self.rawCases(root)
            guard let index = cases.firstIndex(where: { $0["inputBase64"] != nil }) else {
                throw FixtureError.invalid
            }
            cases[index]["generators"] = shape
            root["cases"] = cases

            XCTAssertThrowsError(try Self.document(root, named: "mime-corpus.json"), name)
        }

        let malformedSingularShapes: [(String, Any)] = [
            ("wrong-type", "repeated_parts"),
            ("empty", [String: Any]()),
            ("multiple", [validGenerator, validGenerator]),
            ("unknown", validGenerator.merging(["unexpected": true]) { _, replacement in replacement }),
            ("unknown-kind", [
                "kind": "unknown",
                "dimension": "part_count",
                "accepted": 2_000,
                "rejected": 2_001,
            ]),
            ("malformed-attachment-boundaries", [
                "kind": "repeated_parts",
                "dimension": "attachment_boundaries",
                "attachmentCount": ["accepted": 256, "rejected": 257],
                "attachmentMetadataBytes": ["accepted": 65_536, "rejected": 65_538],
            ]),
        ]
        for (name, shape) in malformedSingularShapes {
            var root = try Self.root("mime-corpus.json")
            var cases = try Self.rawCases(root)
            guard let index = cases.firstIndex(where: {
                $0["id"] as? String == "attachments-256-and-metadata-64kib-boundaries"
            }) else { throw FixtureError.invalid }
            cases[index].removeValue(forKey: "generators")
            cases[index]["generator"] = shape
            root["cases"] = cases

            XCTAssertThrowsError(try Self.document(root, named: "mime-corpus.json"), name)
        }
    }

    func testIMAPSemanticDecoderRejectsCrossActionProperty() throws {
        var root = try Self.root("imap-transcripts.json")
        var operations = try Self.rawOperations(root)
        guard let index = operations.firstIndex(where: {
            $0["id"] as? String == "gmail-oauth-refresh-rotation-symbolic"
        }), var input = operations[index]["input"] as? [String: Any]
        else { throw FixtureError.invalid }
        input["destination"] = "Archive"
        operations[index]["input"] = input
        root["operations"] = operations

        let document = try Self.document(root, named: "imap-transcripts.json")
        XCTAssertThrowsError(try ProviderFixtureDocumentDecoder.imapOperations(document))
    }

    func testTypedIMAPInputUsesAnActionVariant() {
        let common = ProviderFixtureSemanticOperation.Common(
            provider: "generic",
            transport: "loopback_fixture",
            authentication: "password",
            peer: .init(
                capabilities: [],
                mailboxes: [],
                uidValidity: 1,
                idleBehavior: "unsupported",
                appendResponses: [],
                disconnect: "none",
                catalogBehavior: "normal",
                security: "verified",
                oauthBehavior: "none"
            )
        )
        let input: ProviderFixtureSemanticOperation.Input = .discover(common)
        guard case .discover = input else {
            return XCTFail("discover must be represented by its closed input variant")
        }
    }

    func testIMAPSemanticDecoderRejectsSubmitOnlySentCopy() throws {
        var root = try Self.root("imap-transcripts.json")
        var operations = try Self.rawOperations(root)
        guard let index = operations.firstIndex(where: {
            $0["id"] as? String == "gmail-provider-managed-sent-no-append"
        }), var expected = operations[index]["expected"] as? [String: Any],
              var result = expected["result"] as? [String: Any],
              var mutation = result["mutation"] as? [String: Any],
              var outcomes = mutation["outcomes"] as? [[String: Any]],
              !outcomes.isEmpty
        else { throw FixtureError.invalid }
        outcomes[0]["sentCopy"] = "provider_managed"
        mutation["outcomes"] = outcomes
        result["mutation"] = mutation
        expected["result"] = result
        operations[index]["expected"] = expected
        root["operations"] = operations

        let document = try Self.document(root, named: "imap-transcripts.json")
        XCTAssertThrowsError(try ProviderFixtureDocumentDecoder.imapOperations(document))
    }

    func testIMAPSemanticDecoderAcceptsFrozenOutcomeAndScanCheckpoint() throws {
        var root = try Self.root("imap-transcripts.json")
        var operations = try Self.rawOperations(root)
        guard let moveIndex = operations.firstIndex(where: {
            $0["id"] as? String == "move-without-safe-expunge-is-unsupported"
        }), var moveExpected = operations[moveIndex]["expected"] as? [String: Any],
              var moveResult = moveExpected["result"] as? [String: Any],
              var moveMutation = moveResult["mutation"] as? [String: Any],
              var moveOutcomes = moveMutation["outcomes"] as? [[String: Any]],
              !moveOutcomes.isEmpty,
              let syncIndex = operations.firstIndex(where: {
                  $0["id"] as? String == "generic-incremental-cursor-page"
              }), var syncExpected = operations[syncIndex]["expected"] as? [String: Any],
              var syncResult = syncExpected["result"] as? [String: Any],
              var page = syncResult["page"] as? [String: Any],
              var cursor = page["nextCursor"] as? [String: Any]
        else { throw FixtureError.invalid }
        moveOutcomes[0]["code"] = "not_found"
        moveMutation["outcomes"] = moveOutcomes
        moveResult["mutation"] = moveMutation
        moveExpected["result"] = moveResult
        operations[moveIndex]["expected"] = moveExpected
        cursor["lastUID"] = 4
        cursor["scanUID"] = 2
        page["nextCursor"] = cursor
        syncResult["page"] = page
        syncExpected["result"] = syncResult
        operations[syncIndex]["expected"] = syncExpected
        root["operations"] = operations

        let document = try Self.document(root, named: "imap-transcripts.json")
        XCTAssertNoThrow(try ProviderFixtureDocumentDecoder.imapOperations(document))
    }

    func testSMTPAcceptanceExpectations() async throws {
        let document = try ProviderFixtureDocumentDecoder.load("smtp-transcripts.json")
        try await Self.assertSMTPTranscript("smtp-transcripts.json")
        try await ProviderFixtureSMTPSemanticHarness.run(
            operations: ProviderFixtureDocumentDecoder.smtpOperations(document),
            fixtureIDs: document.caseIDs
        )
    }

    /// The stateless SubmitSMTP transcripts (`submitCases`) through the apps' SMTP client (`CoreSMTPClient`) and the
    /// real core: the normalized outcome must match. A case Swift doesn't meet yet would carry `{"swift": …}`.
    func testSMTPSubmitTranscriptsReplayThroughTheCore() async throws {
        let document = try ProviderFixtureDocumentDecoder.load("smtp-transcripts.json")
        var ran = 0
        for submitCase in document.submitCases {
            if submitCase.swiftPending != nil { continue }
            ran += 1
            do {
                let actual = try await ProviderFixtureTransportHarness.replaySMTP(
                    script: submitCase.script,
                    security: submitCase.security,
                    mechanism: submitCase.mechanism,
                    credential: submitCase.credential
                )
                XCTAssertEqual(actual as NSDictionary, submitCase.normalized as NSDictionary, submitCase.id)
            } catch {
                XCTFail("smtp-transcripts.json submit case \(submitCase.id): \(error)")
            }
        }
        XCTAssertGreaterThan(ran, 0)
        print("submit cases: \(ran) ran, \(document.submitCases.count - ran) pending for swift")
    }

    func testSMTPTranscriptRejectsMutatedClientWire() async throws {
        guard var fixture = try Self.rawCases(Self.root("smtp-transcripts.json")).first,
              var script = fixture["script"] as? [[String: Any]],
              let index = script.firstIndex(where: {
                  $0["kind"] as? String == "wire" && $0["direction"] as? String == "client"
              })
        else { throw FixtureError.invalid }
        script[index]["bytesBase64"] = Data("EHLO altered.invalid\r\n".utf8).base64EncodedString()
        fixture["script"] = script
        do {
            _ = try await ProviderFixtureTransportHarness.replaySMTP(script: script)
            XCTFail("mutated SMTP client wire was accepted by transcript replay")
        } catch let ProviderFixtureTransportHarness.FixtureHarnessError.transcript(message) {
            XCTAssertTrue(message.contains("client wire mismatch"), message)
        } catch {
            XCTFail("mutated SMTP client wire failed for an unrelated reason: \(error)")
        }
    }

    func testSMTPSemanticOperationIgnoresMutatedTranscriptFinalClientWire() async throws {
        var root = try Self.root("smtp-transcripts.json")
        var cases = try Self.rawCases(root)
        guard let fixtureIndex = cases.firstIndex(where: {
            $0["id"] as? String == "final-250-then-quit-drop-is-applied"
        }) else { throw FixtureError.invalid }
        var fixture = cases[fixtureIndex]
        guard var script = fixture["script"] as? [[String: Any]],
              let index = script.lastIndex(where: {
                  $0["kind"] as? String == "wire" && $0["direction"] as? String == "client"
              })
        else { throw FixtureError.invalid }
        script[index]["bytesBase64"] = Data("QUIT MUTATED\r\n".utf8).base64EncodedString()
        fixture["script"] = script
        cases[fixtureIndex] = fixture
        root["cases"] = cases
        let document = try Self.document(root, named: "smtp-transcripts.json")
        guard let operation = try ProviderFixtureDocumentDecoder.smtpOperations(document).first(where: {
            $0.id == "final-250-then-quit-drop-is-applied"
        }) else { throw FixtureError.invalid }
        try await ProviderFixtureSMTPSemanticHarness.assertOperation(operation)
    }

    func testSMTPSemanticExpectedOutcomeMutationFailsWithoutChangingPeerInput() async throws {
        let document = try ProviderFixtureDocumentDecoder.load("smtp-transcripts.json")
        let operation = try XCTUnwrap(ProviderFixtureDocumentDecoder.smtpOperations(document).first(where: {
            $0.id == "final-250-then-quit-drop-is-applied"
        }))
        let mutated = ProviderFixtureSMTPSemanticOperation(
            id: operation.id,
            input: operation.input,
            expected: .init(result: .outcome(.init(
                    state: "rejected",
                    code: "provider_rejected",
                    providerReference: "",
                    sentCopy: "not_applicable",
                    destinationRawID: ""
                )))
        )
        do {
            try await ProviderFixtureSMTPSemanticHarness.assertOperation(mutated)
            XCTFail("expected-only SMTP outcome mutation was accepted")
        } catch ProviderFixtureTransportHarness.FixtureHarnessError.transcript {
            // The input-driven server still accepts the message; the altered
            // oracle cannot change that behavior and is rejected afterward.
        }
    }

    func testSMTPSemanticPeerCapabilitiesMutationFailsAgainstFixedExpectedResult() async throws {
        let document = try ProviderFixtureDocumentDecoder.load("smtp-transcripts.json")
        let operation = try XCTUnwrap(ProviderFixtureDocumentDecoder.smtpOperations(document).first(where: {
            $0.id == "smtputf8-required-but-missing-rejects-before-data"
        }))
        let mutated = ProviderFixtureSMTPSemanticOperation(
            id: operation.id,
            input: .init(
                provider: operation.input.provider,
                transport: operation.input.transport,
                authentication: operation.input.authentication,
                envelopeFrom: operation.input.envelopeFrom,
                recipients: operation.input.recipients,
                messageID: operation.input.messageID,
                messageBase64: operation.input.messageBase64,
                scenario: operation.input.scenario,
                capabilities: ["STARTTLS", "SMTPUTF8", "AUTH PLAIN"],
                sentBehavior: operation.input.sentBehavior,
                cancellation: operation.input.cancellation,
                authRejections: operation.input.authRejections
            ),
            expected: operation.expected
        )
        do {
            try await ProviderFixtureSMTPSemanticHarness.assertOperation(mutated)
            XCTFail("peer capability mutation was accepted by fixed expected result")
        } catch ProviderFixtureTransportHarness.FixtureHarnessError.transcript {
            // The changed peer capability permits the real SMTPUTF8 envelope;
            // only the unchanged oracle makes this deliberately fail.
        }
    }

    func testFixtureDocumentsContainNoCredentialValues() throws {
        let prohibited = ["accesstoken", "refreshtoken", "\\\"password\\\"", "authorization", "imap.gmail.com", "smtp.gmail.com"]
        for name in Self.documents {
            let content = try String(contentsOf: Self.url(name), encoding: .utf8).lowercased()
            for value in prohibited { XCTAssertFalse(content.contains(value), "\(name) contains forbidden fixture material") }
        }
    }

    private static let documents = ["imap-transcripts.json", "smtp-transcripts.json", "mime-corpus.json"]
    private enum FixtureError: Error { case invalid }
    private static func url(_ name: String) -> URL { ProtocolVectors.protocolDirectory.appendingPathComponent("provider-fixtures/\(name)") }
    private static func root(_ name: String) throws -> [String: Any] {
        guard let value = try JSONSerialization.jsonObject(with: Data(contentsOf: url(name))) as? [String: Any] else { throw FixtureError.invalid }
        return value
    }
    private static func document(
        _ root: [String: Any],
        named name: String
    ) throws -> ProviderFixtureDocumentDecoder.Document {
        guard JSONSerialization.isValidJSONObject(root) else { throw FixtureError.invalid }
        return try ProviderFixtureDocumentDecoder.decode(
            JSONSerialization.data(withJSONObject: root),
            named: name
        )
    }

    // Mutation tests need a raw document solely to alter byte transcripts;
    // their semantic shape is subsequently revalidated by the shared decoder.
    private static func rawCases(_ root: [String: Any]) throws -> [[String: Any]] {
        guard let cases = root["cases"] as? [[String: Any]], !cases.isEmpty else { throw FixtureError.invalid }
        return cases
    }

    private static func rawOperations(_ root: [String: Any]) throws -> [[String: Any]] {
        guard let operations = root["operations"] as? [[String: Any]], !operations.isEmpty else { throw FixtureError.invalid }
        return operations
    }

    private static func assertSMTPTranscript(_ name: String) async throws {
        for fixture in try rawCases(try root(name)) {
            guard let expected = fixture["expected"] as? [String: Any],
                  let normalized = expected["normalized"] as? [String: Any],
                  let script = fixture["script"] as? [[String: Any]] else { throw FixtureError.invalid }
            let id = fixture["id"] as? String ?? ""
            // As Go's replay: an `oauth_bearer` case authenticates with XOAUTH2, every other with a password (the
            // core sends only a mechanism the server advertised).
            let mechanism = fixture["authentication"] as? String == "oauth_bearer" ? "xoauth2" : "plain"
            do {
                let actual = try await ProviderFixtureTransportHarness.replaySMTP(script: script, mechanism: mechanism)
                XCTAssertEqual(actual as NSDictionary, normalized as NSDictionary, id)
            } catch {
                XCTFail("\(name) fixture \(id): \(error)")
            }
        }
    }
}
