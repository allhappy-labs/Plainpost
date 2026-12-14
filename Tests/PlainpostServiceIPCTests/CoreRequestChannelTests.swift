import Foundation
import PlainpostProtocolTypes
import PlainpostSecrets
import XCTest
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime
import PlainpostNodeSeeding

/// The core channel (P4-f2): the app's core-api-v1 writes to the service's writer core as opaque JSON.
final class CoreRequestChannelTests: XCTestCase {
    private static func envelope(_ request: CoreAPIV1.Request) throws -> Data {
        try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: request))
    }

    private static let saveDraft = CoreAPIV1.Request.saveDraft(.init(draft: .init(
        id: "draft-1", accountID: "acct", from: "me@example.com", to: ["you@example.com"], cc: [], bcc: [],
        subject: "Hi", bodyPlain: "Body", createdBy: "user", aiGenerated: false, attachments: [])))

    // MARK: Policy

    func testCalendarIngestIsOnlyForwardedForTheApp() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let payload = try Self.envelope(.calendarIngest(.init(accountID: "acct", messageIDs: ["m"])))
        let refused = await Self.perform(listener.exportedService(for: .cli), payload, submit: true)
        XCTAssertNotNil(refused.error, "the service must reject a CLI bypassing client admission")
        XCTAssertTrue(core.requests.isEmpty)

        let connection = ExportConnection(service: listener.exportedService(for: .cli))
        let client = PlainpostServiceClient(connectionFactory: { connection }, capability: .cli)
        do {
            _ = try await client.performCoreRequest(payload, submit: true)
            XCTFail("the CLI client must refuse invitation ingest")
        } catch {
            XCTAssertEqual(error as? PlainpostServiceClientError, .invalidRequest)
        }
        XCTAssertTrue(core.requests.isEmpty)
        let app = await Self.perform(listener.exportedService(for: .app), payload, submit: true)
        XCTAssertNil(app.error)
        XCTAssertEqual(core.requests.count, 1)
    }

    /// A Google Calendar grant's install (SPEC-H 8.1) is the app's alone, and so is every other configure (the CLI
    /// sends none: security review S1).
    func testAGoogleCalendarGrantIsOnlyAdmittedForTheApp() throws {
        let grant = try Self.envelope(.calendarConfigure(.init(accountID: "acct", command: .googleGrant(.init(
            operationID: "op", expectedGeneration: 0,
            authorization: .init(authorizationCode: "code", codeVerifier: String(repeating: "v", count: 43), redirectURI: "http://127.0.0.1:5000/cb"))))))
        let held = try Self.envelope(.calendarConfigure(.init(accountID: "acct", command: .googleExistingGrant(.init(operationID: "op", expectedGeneration: 0)))))
        for capability in PlainpostClientCapability.allCases where capability != .app {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(grant, mode: .submit, capability: capability), "\(capability)")
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(held, mode: .submit, capability: capability), "\(capability)")
        }
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(grant, mode: .submit, capability: .app))
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(held, mode: .submit, capability: .app))
    }

    private static let ruleRecord = try! JSONDecoder().decode(CoreAPIV1.MailRuleRecord.self, from: Data(#"""
        {"kind":"mail_rule.v1","id":"tidy","name":"Tidy","isEnabled":true,"scope":{"type":"allAccounts"},
         "conditions":[{"id":"c1","field":"from","operator":"emailIs","value":"news@example.test"}],
         "actions":["skipInbox"],"labelIDs":[],"createdAt":"2026-11-01T10:00:00Z","updatedAt":"2026-11-01T10:00:00Z"}
        """#.utf8))

    func testThePolicyAdmitsTheAppsWritesInTheirOwnMode() throws {
        let calls: [CoreAPIV1.Request] = [
            Self.saveDraft,
            .deleteDraft(.init(draftID: "draft-1")),
            .denySend(.init(requestID: "req", actorID: "user")),
            .cancelSendRequest(.init(requestID: "req", actorID: "user")),
            .setClassification(.init(messageID: "m", category: "personal")),
            .setAILabels(.init(messageID: "m", labelIDs: [])),
            .markAutoDone(.init(messageID: "m", labelID: "l", accountID: "acct")),
            .setMessageLabel(.init(messageID: "m", labelID: "l", add: true)),
            .mailLabelWrite(.init(ops: [.deleteMailLabel(.init(labelID: "l"))])),
            .mailRuleRunWrite(.init(ops: [.cancelNodeRuleRunItems(.init(runID: "run"))])),
            // Apply to Existing in the core (#82): the run, Undo, and the app DB's runs handed over once.
            .applyRuleToExisting(.init(rule: Self.ruleRecord, nodeAccounts: true, availableAt: 1_794_400_011)),
            .cancelRuleRun(.init(runID: "run")),
            .importMailRuleRuns(.init(runs: [])),
            // The hosts' release store writes (P6-f).
            .accountStoreWrite(.init(ops: [.saveMailboxSyncPreference(.init(accountID: "acct", mailboxPath: "INBOX", mode: .recent))])),
            .hostMirrorWrite(.init(ops: [.markNodeBulkJobScheduled(.init(jobID: "job"))])),
            .hostQueuedWrite(.init(ops: [.showNodeMailRuleRun(.init(runID: "run", junkFolders: [], now: 0))])),
            // The definitions (P6-u3): the rules, splits, overrides, returns and policies, the one-time import, and
            // the rule kinds' activity for the core's user-record sync.
            .definitionWrite(.init(ops: [.deleteInboxSplit(.init(splitID: "receipts"))])),
            .importUserRecords(.init(records: [], markImported: true)),
            .setUserRecordKinds(.init(kinds: [.init(recordKind: "mail_rule.v1", active: true)])),
            // Swift's record kinds through the core's sync (P6-u4): their changes, the inbox handled, a restart, and
            // the one-time merge of Swift's old sync state.
            .putUserRecord(.init(recordKind: "mail_label.v1", recordID: "l", operationID: "op", payloadJSON: "{}")),
            .deleteUserRecord(.init(recordKind: "mail_label.v1", recordID: "l", operationID: "op")),
            .ackUserRecords(.init(acks: [.init(recordKind: "template.v1", through: 3)])),
            .setUserRecordKinds(.init(kinds: [.init(recordKind: "mail_label.v1", active: true, restart: true)])),
            .importUserRecordSyncState(.init(lastNodeID: "node", nodes: [.init(nodeID: "node", cursor: 4, uploaded: ["template.v1"], inactive: [])])),
        ]
        for request in calls {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .call, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
        }
        for submit: CoreAPIV1.Request in [
            .deliverApprovedSend(.init(requestID: "req", actorID: "user")),
            // The core's user-record sync pass, which the app runs until P6-h0's client does (P6-u3).
            .userRecordSync(.init(nodeAccountID: "acct", force: true)),
            // Undo Send on a Direct account (P6-j2): the job at Send, its cancel on Undo.
            .scheduleJob(.init(jobID: "undo-send-1", jobKind: .undoSend, accountID: "acct", dueAt: 1_794_400_011,
                               expectedSourceGeneration: 1, undoSend: .init(draftID: "draft-1", expectedHash: "hash"))),
            .cancelJob(.init(jobID: "undo-send-1")),
            // A Direct account's Remind Me on the device (P6-d1s): the snooze or reminder job, and Unsnooze / Remove
            // Reminder / Change Time's cancel.
            .scheduleJob(.init(jobID: "snooze-1", jobKind: .directSnooze, accountID: "acct", dueAt: 1_794_400_011,
                               expectedSourceGeneration: 1,
                               snooze: .init(messageID: "m", subject: "Plans", sender: "Ada", mode: .standard,
                                             conversationKey: "conv", ownAddresses: ["me@example.test"]))),
            .scheduleJob(.init(jobID: "remind-1", jobKind: .directRemind, accountID: "acct", dueAt: 1_794_400_011,
                               snooze: .init(messageID: "m", subject: "Plans", sender: "Ada", mode: .ifNoReply))),
            .cancelJob(.init(jobID: "snooze-1")),
        ] {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: submit), .submit, "\(submit)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(submit), mode: .submit))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(submit), mode: .call))
        }
    }

    /// The store-first mail actions, their undo and their cancel cross as core requests (client-runtime A5, O4): only
    /// as submits, only store first, and never an erase.
    func testThePolicyAdmitsStoreFirstMailIntentsUndoAndCancel() throws {
        let operationID = "0f3e5a7c-1111-4222-8333-444455556666"
        let admitted: [CoreAPIV1.Request] = [
            .mailboxAction(.init(accountID: "acct", messageID: "m", action: .archive, operationID: operationID,
                                 undoWindowMs: 4_000, undoTitle: "Done")),
            .mailboxAction(.init(accountID: "acct", messageID: "m", action: .flag, operationID: operationID)),
            .undo(.init(entryID: "entry", actor: .init(origin: .human, surface: .ui))),
            .cancelMailIntent(.init(operationID: operationID)),
        ]
        for request in admitted {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .submit, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
        }
        for refused: CoreAPIV1.Request in [
            // Provider first: a service operation, which checks the vault and the account's source.
            .mailboxAction(.init(accountID: "acct", messageID: "m", action: .archive)),
            .mailboxAction(.init(accountID: "acct", messageID: "m", action: .deletePermanently, operationID: operationID)),
            // The stack is a read on the app's own reader core.
            .undoStack(.init()),
        ] {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: refused), "\(refused)")
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(refused), mode: .submit)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(error)") }
            }
        }
    }

    /// An action (agent-actions slice 5) is the app's alone, as a person or Ask Mail, as a submit, and never with a grant:
    /// an outside agent's actor and grant come from the channel in slices 7 and 8, not from a payload.
    func testThePolicyAdmitsTheAppsActionsAsAPersonOrAskMailOnly() throws {
        func perform(_ actor: CoreAPIV1.ActionActor, grant: CoreAPIV1.ActionGrant? = nil) -> CoreAPIV1.Request {
            .performAction(.init(
                action: .mailArchive(.init(messageIDs: ["m"])), actor: actor, grant: grant,
                context: .init(attended: true, tainted: false), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69"))
        }
        let admitted: [CoreAPIV1.ActionActor] = [
            .init(origin: .human, surface: .ui), .init(origin: .human, surface: .shortcut),
            .init(origin: .agent, runID: "run-1", surface: .agentChat),
        ]
        for actor in admitted {
            let request = perform(actor)
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .submit, "\(actor)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .app))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: .app))
            for capability in PlainpostClientCapability.allCases where capability != .app {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
        }
        let grant = CoreAPIV1.ActionGrant(grantID: "g", capabilities: [.change], notBefore: 0, expiresAt: 4_102_444_800)
        let refused: [CoreAPIV1.Request] = [
            perform(.init(origin: .agent, surface: .mcp), grant: grant),
            perform(.init(origin: .agent, surface: .mcp)),
            perform(.init(origin: .agent, surface: .cli)),
            perform(.init(origin: .agent, surface: .localApi)),
            perform(.init(origin: .agent)),
            perform(.init(origin: .human)),
            perform(.init(origin: .human, surface: .agentChat)),
            perform(.init(origin: .rule, surface: .rule)),
            perform(.init(origin: .unknown("robot"), surface: .ui)),
            perform(.init(origin: .agent, surface: .agentChat), grant: grant),
        ]
        for request in refused {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "\(request)")
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .app))
        }
        // The catalogue and the reads are the app's own reader core's: never sent over the channel.
        for read: CoreAPIV1.Request in [
            .actionCatalog(.init()),
            .readAction(.init(action: .mailArchive(.init(messageIDs: ["m"])), actor: admitted[0], context: .init(attended: true, tainted: false))),
            .debugMailActionVector(.init(file: .policy, input: "{}")),
        ] {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: read), "\(read)")
        }
    }

    /// An MCP client's action (agent-actions slice 7; design section 8) comes only through the CLI's connection, only
    /// as the outside agent the service stamps for it (origin agent, surface mcp, no grantID of its own), and only
    /// naming its grant and carrying its signature, never with a grant object or an approval. No other connection sends
    /// one, and the CLI's person never signs (`testThePolicyAdmitsTheCLIsPersonUnsignedFromTheCLIOnly`).
    func testThePolicyAdmitsAnMCPClientsSignedActionFromTheCLIOnly() throws {
        let signature = CoreAPIV1.AgentRequestSignature(sequence: 1, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86))
        let grantID = "13d72948-17a8-51a7-bc6d-8898957ba049"
        func perform(
            _ actor: CoreAPIV1.ActionActor, grant: CoreAPIV1.ActionGrant? = nil, grantID: String? = grantID,
            signature: CoreAPIV1.AgentRequestSignature? = signature, approval: CoreAPIV1.ActionApproval? = nil
        ) -> CoreAPIV1.Request {
            .performAction(.init(
                action: .mailArchive(.init(messageIDs: ["m"])), actor: actor, grant: grant,
                context: .init(attended: false, tainted: true), approval: approval,
                idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69", grantID: grantID, signature: signature))
        }
        let mcp = CoreAPIV1.ActionActor(origin: .agent, surface: .mcp)
        XCTAssertEqual(PlainpostCoreRequestPolicy.stampedAgentActor(for: .cli), mcp)
        XCTAssertEqual(PlainpostCoreRequestPolicy.stampedAgentActor(for: .browserHost), .init(origin: .agent, surface: .localApi))
        for capability in [PlainpostClientCapability.app, .agent] {
            XCTAssertNil(PlainpostCoreRequestPolicy.stampedAgentActor(for: capability), "\(capability)")
        }
        for request in [perform(mcp), perform(.init(origin: .agent, runID: "run-1", surface: .mcp))] {
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .cli))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: .cli))
            for capability in PlainpostClientCapability.allCases where capability != .cli {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
            // The app's own channel never takes a signed request either (mode(of:) is the app's).
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request))
        }
        let grant = CoreAPIV1.ActionGrant(grantID: grantID, capabilities: [.change], notBefore: 0, expiresAt: 4_102_444_800)
        let forged: [(String, CoreAPIV1.Request)] = [
            ("a grant object in the payload", perform(mcp, grant: grant)),
            ("an actor naming its own grant", perform(.init(origin: .agent, surface: .mcp, grantID: grantID))),
            ("another surface", perform(.init(origin: .agent, surface: .cli))),
            ("the Local API's surface", perform(.init(origin: .agent, surface: .localApi))),
            ("Ask Mail's actor", perform(.init(origin: .agent, runID: "run-1", surface: .agentChat))),
            ("the CLI's person, signed", perform(.init(origin: .human, surface: .cli))),
            ("the CLI's person naming a grant", perform(.init(origin: .human, surface: .cli), signature: nil)),
            ("a person in the app", perform(.init(origin: .human, surface: .ui))),
            ("a rule", perform(.init(origin: .rule, surface: .rule))),
            ("no grant", perform(mcp, grantID: nil)),
            ("no signature", perform(mcp, signature: nil)),
            ("an unsigned agent", perform(mcp, grantID: nil, signature: nil)),
            ("an approval", perform(mcp, approval: .init(confirmationToken: "token"))),
        ]
        for (name, request) in forged {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .cli), name) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(name): \(error)") }
            }
        }
        // The app's actors never carry a grant ID or a signature.
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(
            Self.envelope(perform(.init(origin: .human, surface: .ui))), mode: .submit, capability: .app))
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(
            Self.envelope(perform(.init(origin: .human, surface: .ui), grantID: nil, signature: nil)), mode: .submit, capability: .app))
    }

    /// The browser extension's read state on open (agent-actions design, section 16) comes only through the native
    /// host's connection, only as the browser extension the service stamps for it (origin agent, surface local_api, no
    /// run, no grantID of its own), naming its grant and carrying its signature, never with a grant object or an
    /// approval. The person using the extension never speaks as a person here, and no other connection sends one.
    func testThePolicyAdmitsTheBrowserExtensionsSignedActionFromTheNativeHostOnly() throws {
        let signature = CoreAPIV1.AgentRequestSignature(sequence: 1, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86))
        let grantID = "13d72948-17a8-51a7-bc6d-8898957ba049"
        func perform(
            _ actor: CoreAPIV1.ActionActor, grant: CoreAPIV1.ActionGrant? = nil, grantID: String? = grantID,
            signature: CoreAPIV1.AgentRequestSignature? = signature, approval: CoreAPIV1.ActionApproval? = nil
        ) -> CoreAPIV1.Request {
            .performAction(.init(
                action: .mailMarkRead(.init(messageIDs: ["m"])), actor: actor, grant: grant,
                context: .init(attended: true, tainted: true), approval: approval,
                idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69", grantID: grantID, signature: signature))
        }
        let browser = CoreAPIV1.ActionActor(origin: .agent, surface: .localApi)
        XCTAssertEqual(PlainpostCoreRequestPolicy.browserExtensionActor, browser)
        let request = perform(browser)
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .browserHost))
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: .browserHost))
        for capability in PlainpostClientCapability.allCases where capability != .browserHost {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: capability)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
            }
        }
        let grant = CoreAPIV1.ActionGrant(grantID: grantID, capabilities: [.change], notBefore: 0, expiresAt: 4_102_444_800)
        let forged: [(String, CoreAPIV1.Request)] = [
            ("a grant object in the payload", perform(browser, grant: grant)),
            ("an actor naming its own grant", perform(.init(origin: .agent, surface: .localApi, grantID: grantID))),
            ("a run", perform(.init(origin: .agent, runID: "run-1", surface: .localApi))),
            ("MCP's surface", perform(.init(origin: .agent, surface: .mcp))),
            ("the CLI's surface", perform(.init(origin: .agent, surface: .cli))),
            ("Ask Mail's actor", perform(.init(origin: .agent, runID: "run-1", surface: .agentChat))),
            ("a person on the Local API", perform(.init(origin: .human, surface: .localApi))),
            ("a person on the Local API, unsigned", perform(.init(origin: .human, surface: .localApi), grantID: nil, signature: nil)),
            ("a person in the app", perform(.init(origin: .human, surface: .ui), grantID: nil, signature: nil)),
            ("the CLI's person", perform(.init(origin: .human, surface: .cli), grantID: nil, signature: nil)),
            ("a rule", perform(.init(origin: .rule, surface: .rule))),
            ("no grant", perform(browser, grantID: nil)),
            ("no signature", perform(browser, signature: nil)),
            ("an unsigned extension", perform(browser, grantID: nil, signature: nil)),
            ("an approval", perform(browser, approval: .init(confirmationToken: "token"))),
        ]
        for (name, request) in forged {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .browserHost), name) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(name): \(error)") }
            }
        }
    }

    /// Settings offers the browser grant's change class as "marks a message read when you open it" (security review
    /// S1): the native host's signed PerformAction is admitted only as `mail.mark_read`, so a change-class grant never
    /// lets the extension trash, move, label, archive or flag.
    func testTheNativeHostIsAdmittedOnlyMarkReadEvenUnderAChangeGrant() throws {
        let signature = CoreAPIV1.AgentRequestSignature(sequence: 1, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86))
        func perform(_ action: MailActionsV1.Action) -> CoreAPIV1.Request {
            .performAction(.init(
                action: action, actor: PlainpostCoreRequestPolicy.browserExtensionActor,
                context: .init(attended: true, tainted: true),
                idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69",
                grantID: "13d72948-17a8-51a7-bc6d-8898957ba049", signature: signature))
        }
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(
            Self.envelope(perform(.mailMarkRead(.init(messageIDs: ["m"])))), mode: .submit, capability: .browserHost))
        let refused: [(String, MailActionsV1.Action)] = [
            ("trash", .mailTrash(.init(messageIDs: ["m"]))),
            ("move", .mailMove(.init(messageIDs: ["m"], destination: "Archive/2026"))),
            ("label", .mailLabelAdd(.init(messageIDs: ["m"], labelID: "label-1"))),
            ("archive", .mailArchive(.init(messageIDs: ["m"]))),
            ("mark unread", .mailMarkUnread(.init(messageIDs: ["m"]))),
            ("spam", .mailSpam(.init(messageIDs: ["m"]))),
        ]
        for (name, action) in refused {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(perform(action)), mode: .submit, capability: .browserHost), name) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(name): \(error)") }
            }
        }
    }

    /// The native host sends the service one kind, its signed PerformAction (`CoreAPIV1.browserHostAdmission`, from
    /// the schema's `"browser_host"` annotation): no draft, send request, grant, approval answer, Undo or read.
    func testTheNativeHostIsAdmittedOnlyItsSignedPerformAction() throws {
        XCTAssertEqual(CoreAPIV1.browserHostAdmission, ["PerformAction": .submit])
        let refused: [(CoreAPIV1.Request, PlainpostCoreRequestPolicy.Mode)] = [
            (Self.saveDraft, .call),
            (.deleteDraft(.init(draftID: "draft-1")), .call),
            (.cancelSendRequest(.init(requestID: "req", actorID: "user")), .call),
            (.deliverApprovedSend(.init(requestID: "req", actorID: "user")), .submit),
            (.agentGrants(.init()), .call),
            (.revokeAgentGrant(.init(grantID: "13d72948-17a8-51a7-bc6d-8898957ba049", revokedBy: .init(origin: .human, surface: .ui))), .call),
            (.undo(.init(entryID: "e", actor: .init(origin: .agent, surface: .localApi))), .submit),
            (.mailboxAction(.init(accountID: "acct", messageID: "m", action: .markRead, operationID: UUID().uuidString.lowercased())), .submit),
        ]
        for (request, mode) in refused {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .browserHost), "\(request)") { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(request): \(error)") }
            }
        }
        XCTAssertTrue(PlainpostClientValidator.permits(.performCoreRequest, for: .browserHost))
        XCTAssertFalse(PlainpostClientValidator.permits(.cancelCoreRequest, for: .browserHost))
    }

    /// The native host's one service call is its signed PerformAction (Local API review N7): the old approved-reply
    /// call, open to the host and outside the grant gate, with no caller left, is gone from the XPC protocol and the
    /// export, so no connection can reach it.
    func testTheNativeHostHasNoApprovedReplyCallOutsideItsGrant() {
        let selector = NSSelectorFromString("sendBrowserApprovedReply:reply:")
        XCTAssertNil(protocol_getMethodDescription(PlainpostServiceXPCProtocol.self, selector, true, true).name)
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator())
        for capability in PlainpostClientCapability.allCases {
            XCTAssertFalse(listener.exportedService(for: capability).responds(to: selector), "\(capability)")
        }
    }

    func testTheServiceForwardsTheBrowserExtensionsSignedAction() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let signed = CoreAPIV1.PerformAction(
            action: .mailMarkRead(.init(messageIDs: ["m"])), actor: .init(origin: .agent, surface: .localApi),
            context: .init(attended: true, tainted: true), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69",
            grantID: "13d72948-17a8-51a7-bc6d-8898957ba049",
            signature: .init(sequence: 7, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86)))
        let admitted = await Self.perform(listener.exportedService(for: .browserHost), try Self.envelope(.performAction(signed)), submit: true)
        XCTAssertNil(admitted.error)
        let forwarded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: try XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(forwarded.request, .performAction(signed))
        // TF-14: the channel's actor is the extension the signature covers, with no run of its own (the core records
        // the grant it verifies as the run).
        XCTAssertEqual(forwarded.actor, PlainpostCoreRequestPolicy.browserExtensionActor)
        var person = signed
        person.actor = .init(origin: .human, surface: .localApi)
        let refused = await Self.perform(listener.exportedService(for: .browserHost), try Self.envelope(.performAction(person)), submit: true)
        XCTAssertNotNil(refused.error)
        XCTAssertEqual(core.requests.count, 1)
    }

    /// A grant binds its kind of client (Local API review N4): an MCP grant's key signs only as an MCP client from the
    /// CLI's connection, a browser grant's only as the extension from the native host's. The service reads the grants
    /// and refuses the other kind's before the core runs anything.
    func testTheServiceRefusesASignedActionUnderTheOtherKindsGrant() async throws {
        func grant(_ agentKey: String, _ kind: AgentClientKind) -> CoreAPIV1.AgentGrant {
            CoreAPIV1.AgentGrant(
                grantID: AgentGrantIdentity.grantID(agentKey: agentKey, kind: kind), label: "Client", clientName: "Client",
                agentKey: agentKey, capabilities: [.read, .change], logicalMailboxIDs: nil, notBefore: 0,
                expiresAt: 4_102_444_800, issuedAt: 0, issuedBy: .init(origin: .human, surface: .ui), revokedAt: nil, state: .active)
        }
        let mcp = grant("mcp-key", .mcp), browser = grant("browser-key", .browser)
        let core = FakeServiceCore(grants: [mcp, browser])
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        func perform(_ surface: CoreAPIV1.ActionActorSurface, _ grantID: String) throws -> Data {
            try Self.envelope(.performAction(.init(
                action: .mailMarkRead(.init(messageIDs: ["m"])), actor: .init(origin: .agent, surface: surface),
                context: .init(attended: true, tainted: true), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69",
                grantID: grantID,
                signature: .init(sequence: 7, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86)))))
        }
        let cli = listener.exportedService(for: .cli), host = listener.exportedService(for: .browserHost)
        var answer = await Self.perform(cli, try perform(.mcp, browser.grantID), submit: true)
        XCTAssertNotNil(answer.error, "an MCP client signing under the extension's grant")
        answer = await Self.perform(host, try perform(.localApi, mcp.grantID), submit: true)
        XCTAssertNotNil(answer.error, "the extension signing under an MCP client's grant")
        XCTAssertTrue(core.requests.isEmpty, "the core ran nothing")

        answer = await Self.perform(cli, try perform(.mcp, mcp.grantID), submit: true)
        XCTAssertNil(answer.error)
        answer = await Self.perform(host, try perform(.localApi, browser.grantID), submit: true)
        XCTAssertNil(answer.error)
        XCTAssertEqual(core.requests.count, 2)
        XCTAssertGreaterThanOrEqual(core.grantReads, 4, "every signed action reads the grants first")
    }

    /// The CLI's own mail commands (agent-actions slice 8; design section 14) are the person at the terminal: origin
    /// `human`, surface `cli`, unsigned, naming no grant and answering no card, from the CLI's connection alone. Ask
    /// Mail's actor, the app's person and an agent without a signature are refused from the CLI; MCP's path is unchanged.
    func testThePolicyAdmitsTheCLIsPersonUnsignedFromTheCLIOnly() throws {
        func perform(
            _ actor: CoreAPIV1.ActionActor, grantID: String? = nil, signature: CoreAPIV1.AgentRequestSignature? = nil,
            approval: CoreAPIV1.ActionApproval? = nil, grant: CoreAPIV1.ActionGrant? = nil
        ) -> CoreAPIV1.Request {
            .performAction(.init(
                action: .mailTrash(.init(messageIDs: ["m"])), actor: actor, grant: grant,
                context: .init(attended: true, tainted: false), approval: approval,
                idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69", grantID: grantID, signature: signature))
        }
        let person = PlainpostCoreRequestPolicy.cliPersonActor
        XCTAssertEqual(person, CoreAPIV1.ActionActor(origin: .human, surface: .cli))
        let request = perform(person)
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .cli))
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: .cli))
        for capability in PlainpostClientCapability.allCases where capability != .cli {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: capability)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
            }
        }
        XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "the app is never the terminal's person")

        let signature = CoreAPIV1.AgentRequestSignature(sequence: 1, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86))
        let grant = CoreAPIV1.ActionGrant(grantID: "g", capabilities: [.change], notBefore: 0, expiresAt: 4_102_444_800)
        let refused: [(String, CoreAPIV1.Request)] = [
            ("Ask Mail without a signature", perform(.init(origin: .agent, runID: "run-1", surface: .agentChat))),
            ("Ask Mail, signed", perform(.init(origin: .agent, runID: "run-1", surface: .agentChat), grantID: "g", signature: signature)),
            ("an MCP agent without a signature", perform(.init(origin: .agent, surface: .mcp))),
            ("an MCP agent naming a grant, unsigned", perform(.init(origin: .agent, surface: .mcp), grantID: "g")),
            ("an agent on the CLI's surface", perform(.init(origin: .agent, surface: .cli))),
            ("the app's person", perform(.init(origin: .human, surface: .ui))),
            ("a person at a key", perform(.init(origin: .human, surface: .shortcut))),
            ("a person with no surface", perform(.init(origin: .human))),
            ("a person on the Local API's surface", perform(.init(origin: .human, surface: .localApi))),
            ("the person in a run", perform(.init(origin: .human, runID: "run-1", surface: .cli))),
            ("the person naming a grant in the actor", perform(.init(origin: .human, surface: .cli, grantID: "g"))),
            ("the person naming a grant", perform(person, grantID: "g")),
            ("the person, signed", perform(person, grantID: "g", signature: signature)),
            ("the person with a signature only", perform(person, signature: signature)),
            ("the person answering a card", perform(person, approval: .init(confirmationToken: "token"))),
            ("the person with a grant object", perform(person, grant: grant)),
            ("a rule", perform(.init(origin: .rule, surface: .rule))),
        ]
        for (name, request) in refused {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit, capability: .cli), name) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(name): \(error)") }
            }
        }
    }

    /// Issuing, listing and revoking agent grants (in `CoreAPIV1.appAdmission`, never `cliAdmission`) is the app's alone, in its mode: no
    /// agent issues or revokes its own grant.
    func testAgentGrantRequestsAreAdmittedFromTheAppAlone() throws {
        for kind in ["AgentGrants", "IssueAgentGrant", "RevokeAgentGrant"] {
            XCTAssertNotNil(CoreAPIV1.appAdmission[kind], kind)
            XCTAssertNil(CoreAPIV1.cliAdmission[kind], kind)
        }
        let issue = CoreAPIV1.Request.issueAgentGrant(.init(
            idempotencyKey: "0f1e2d3c-4b5a-4968-8776-655443322110", label: "Claude Desktop", clientName: "claude-desktop",
            agentKey: "BJODLBL567OX-_r50Crfs-ZDbmEaZpFsahEX3o6_Eq6qhF0tJax6QHS8-99xbGEJoD8xMpJ_kZB332E83jho1bg",
            capabilities: [.read, .change], allMailboxes: true, expiresAt: 1_797_847_200, issuedBy: .init(origin: .human, surface: .ui)))
        let revoke = CoreAPIV1.Request.revokeAgentGrant(.init(
            grantID: "13d72948-17a8-51a7-bc6d-8898957ba049", revokedBy: .init(origin: .human, surface: .ui)))
        let list = CoreAPIV1.Request.agentGrants(.init())
        for (request, mode) in [(issue, PlainpostCoreRequestPolicy.Mode.submit), (revoke, .submit), (list, .call)] {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), mode, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .app))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode == .call ? .submit : .call, capability: .app)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
            for capability in PlainpostClientCapability.allCases where capability != .app {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
        }
    }

    /// The approval queue (#71): listing it and a person's answer are the app's alone, in their modes; no agent (the CLI,
    /// MCP, the browser host) answers a held change, so nothing held runs without the person.
    func testApprovalQueueRequestsAreAdmittedFromTheAppAlone() throws {
        for kind in ["ActionApprovals", "AnswerActionApproval"] {
            XCTAssertNotNil(CoreAPIV1.appAdmission[kind], kind)
            XCTAssertNil(CoreAPIV1.cliAdmission[kind], kind)
        }
        let list = CoreAPIV1.Request.actionApprovals(.init(states: [.waiting]))
        let answer = CoreAPIV1.Request.answerActionApproval(.init(
            approvalID: "ea3addeb-4a68-59e2-8c85-3e8ad44bdd04", answer: .approve, answeredBy: .init(origin: .human, surface: .ui)))
        for (request, mode) in [(list, PlainpostCoreRequestPolicy.Mode.call), (answer, .submit)] {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), mode, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .app))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode == .call ? .submit : .call, capability: .app)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
            for capability in PlainpostClientCapability.allCases where capability != .app {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
        }
    }

    /// Auto Done runs in the service's writer core (docs/plans/2026-11-29-auto-done-in-core-design.md): the app tells it
    /// the AI switch and its open conversations, and reads its failure line, as calls; no other client does.
    func testAutoDoneHostRequestsAreAdmittedFromTheAppAlone() throws {
        let host = CoreAPIV1.Request.setAutoDoneHost(.init(enabled: true, messageIDs: ["m1"], conversationKeys: ["t1"], holdSeconds: 180))
        let status = CoreAPIV1.Request.autoDoneStatus(.init())
        for request in [host, status] {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .call, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: .app))
            for capability in PlainpostClientCapability.allCases where capability != .app {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
        }
    }

    /// The service forwards an MCP client's signed request from the CLI's connection as it came (re-encoded, the actor
    /// and signature unchanged), and refuses a forged one and any grant request from the CLI before its core sees it.
    func testTheServiceForwardsAnMCPClientsSignedActionAndRefusesGrantRequestsFromTheCLI() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let signed = CoreAPIV1.PerformAction(
            action: .mailArchive(.init(messageIDs: ["m"])), actor: .init(origin: .agent, surface: .mcp),
            context: .init(attended: false, tainted: true), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69",
            grantID: "13d72948-17a8-51a7-bc6d-8898957ba049",
            signature: .init(sequence: 7, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86)))
        let admitted = await Self.perform(listener.exportedService(for: .cli), try Self.envelope(.performAction(signed)), submit: true)
        XCTAssertNil(admitted.error)
        XCTAssertEqual(core.requests.count, 1)
        let envelope = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: try XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(envelope.request, .performAction(signed))
        // TF-14: the channel's actor is the outside agent the signature covers, not the CLI's person.
        XCTAssertEqual(envelope.actor, .init(origin: .agent, surface: .mcp))

        var forged = signed
        forged.actor = .init(origin: .human, surface: .cli)
        let grants = CoreAPIV1.Request.agentGrants(.init())
        for (envelope, submit) in [(try Self.envelope(.performAction(forged)), true), (try Self.envelope(grants), false)] {
            let refused = await Self.perform(listener.exportedService(for: .cli), envelope, submit: submit)
            XCTAssertNotNil(refused.error)
        }
        XCTAssertEqual(core.requests.count, 1)
    }

    /// TF-14 with slice 8: the CLI's own mail command is the person at the terminal on the envelope too, not the MCP
    /// agent the connection stamps for a signed request.
    func testTheServiceForwardsTheCLIsPersonActionAsThePerson() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let person = CoreAPIV1.PerformAction(
            action: .mailTrash(.init(messageIDs: ["m"])), actor: PlainpostCoreRequestPolicy.cliPersonActor,
            context: .init(attended: true, tainted: false), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69")
        let admitted = await Self.perform(listener.exportedService(for: .cli), try Self.envelope(.performAction(person)), submit: true)
        XCTAssertNil(admitted.error)
        let envelope = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: try XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(envelope.request, .performAction(person))
        XCTAssertEqual(envelope.actor, PlainpostCoreRequestPolicy.cliPersonActor)
    }

    /// Undo runs as whoever pressed it (agent-actions design 3.1): the app's person or Ask Mail, never another client
    /// (the CLI has no Undo) and never an outside agent's actor from a payload.
    func testThePolicyAdmitsUndoAsTheAppsPersonOrAskMailOnly() throws {
        func undo(_ actor: CoreAPIV1.ActionActor) -> CoreAPIV1.Request { .undo(.init(entryID: "entry", actor: actor)) }
        for actor: CoreAPIV1.ActionActor in [
            .init(origin: .human, surface: .ui), .init(origin: .human, surface: .shortcut),
            .init(origin: .agent, runID: "run-1", surface: .agentChat),
        ] {
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(undo(actor)), mode: .submit, capability: .app))
            for capability in PlainpostClientCapability.allCases where capability != .app {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(undo(actor)), mode: .submit, capability: capability)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
                }
            }
        }
        for actor: CoreAPIV1.ActionActor in [
            .init(origin: .agent, surface: .mcp), .init(origin: .agent, surface: .cli), .init(origin: .human, surface: .cli),
            .init(origin: .human), .init(origin: .rule, surface: .rule),
        ] {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: undo(actor)), "\(actor)")
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(undo(actor)), mode: .submit, capability: .app))
        }
        // An Undo without its actor isn't a request at all.
        let bare = Data(#"{"request":{"kind":"Undo","entryID":"entry"}}"#.utf8)
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(bare, mode: .submit)) { error in
            guard case PlainpostCoreRequestPolicy.Refusal.undecodable = error else { return XCTFail("\(error)") }
        }
    }

    /// The CLI's connection is admitted only what the CLI sends (security review S1): its drafts and send requests into
    /// the moved tables (P4-f2) and an MCP client's signed PerformAction. Everything else the app sends, the person's
    /// own steps among them (an approved send's delivery, a denial, an account's removal, the Node lane, the user
    /// records, calendar and job scheduling), is refused from the CLI before its payload is looked at.
    func testTheCLIIsAdmittedOnlyTheKindsItSends() throws {
        XCTAssertEqual(CoreAPIV1.cliAdmission, [
            "CancelSendRequest": .call, "DeleteDraft": .call, "PerformAction": .submit, "RequestSend": .call, "SaveDraft": .call,
        ])
        for (kind, mode) in CoreAPIV1.cliAdmission {
            XCTAssertEqual(CoreAPIV1.appAdmission[kind], mode, "the CLI's kinds are the app's, in the app's mode: \(kind)")
        }
        for kind in CoreAPIV1.appAdmission.keys {
            let expected: PlainpostCoreRequestPolicy.Mode? = CoreAPIV1.cliAdmission[kind].map { $0 == .call ? .call : .submit }
            XCTAssertEqual(PlainpostCoreRequestPolicy.admittedMode(kind: kind, capability: .cli), expected, kind)
            XCTAssertNotNil(PlainpostCoreRequestPolicy.admittedMode(kind: kind, capability: .app), kind)
            XCTAssertNil(PlainpostCoreRequestPolicy.admittedMode(kind: kind, capability: .agent), kind)
            // The native host: only its signed PerformAction (`testTheNativeHostIsAdmittedOnlyItsSignedPerformAction`).
            XCTAssertEqual(PlainpostCoreRequestPolicy.admittedMode(kind: kind, capability: .browserHost),
                           kind == "PerformAction" ? .submit : nil, kind)
            
        }
        let personOnly: [(CoreAPIV1.Request, PlainpostCoreRequestPolicy.Mode)] = [
            (.deliverApprovedSend(.init(requestID: "req", actorID: "user")), .submit),
            (.denySend(.init(requestID: "req", actorID: "user")), .call),
            (Self.appProxy, .submit),
            (.userRecordSync(.init(nodeAccountID: "acct", force: true)), .submit),
            (.importUserRecords(.init(records: [], markImported: true)), .call),
            (.importUserRecordSyncState(.init(lastNodeID: "node", nodes: [])), .call),
            (.putUserRecord(.init(recordKind: "mail_label.v1", recordID: "l", operationID: "op", payloadJSON: "{}")), .call),
            (.scheduleJob(.init(jobID: "undo-send-1", jobKind: .undoSend, accountID: "acct", dueAt: 1_794_400_011,
                                expectedSourceGeneration: 1, undoSend: .init(draftID: "draft-1", expectedHash: "hash"))), .submit),
            (.cancelJob(.init(jobID: "undo-send-1")), .submit),
            (.calendarConfigure(.init(accountID: "acct", command: .googleExistingGrant(.init(operationID: "op", expectedGeneration: 0)))), .submit),
            (.accountStoreWrite(.init(ops: [.saveMailboxSyncPreference(.init(accountID: "acct", mailboxPath: "INBOX", mode: .recent))])), .call),
            (.setMessageLabel(.init(messageID: "m", labelID: "l", add: true)), .call),
            (.definitionWrite(.init(ops: [.deleteInboxSplit(.init(splitID: "receipts"))])), .call),
        ]
        for (request, mode) in personOnly {
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .app), "\(request)")
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .cli)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(request): \(error)") }
            }
        }
        // CR-6: the registry changes only through AddAccount, UpdateAccount and DeleteAccount; neither client sends RemoveAccount.
        for capability in [PlainpostClientCapability.app, .cli] {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(
                Self.envelope(.removeAccount(.init(accountID: "acct"))), mode: .call, capability: capability)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(capability): \(error)") }
            }
        }
        for (request, mode) in [(Self.saveDraft, PlainpostCoreRequestPolicy.Mode.call), (.deleteDraft(.init(draftID: "draft-1")), .call),
                                (.cancelSendRequest(.init(requestID: "req", actorID: "user")), .call)] {
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode, capability: .cli), "\(request)")
        }
    }

    /// Every kind the generated list admits names a request this build decodes (the annotation is on request `$def`s).
    func testTheGeneratedAdmissionListNamesRequests() {
        XCTAssertGreaterThan(CoreAPIV1.appAdmission.count, 40)
        for kind in CoreAPIV1.appAdmission.keys {
            let probe = Data(#"{"kind":"\#(kind)"}"#.utf8)
            // A request missing its required members fails on them, not on an unknown kind.
            do {
                _ = try JSONDecoder().decode(CoreAPIV1.Request.self, from: probe)
            } catch {
                XCTAssertFalse("\(error)".contains("unknown Request kind"), "\(kind): \(error)")
            }
        }
    }

    func testThePolicyRefusesReadsSyncDebugAndOtherJournalOps() throws {
        let refused: [CoreAPIV1.Request] = [
            .ping(.init()),
            .mailboxCount(.init(query: .init(list: .mailbox, path: "INBOX", accounts: .init(all: true, ids: []), limit: 1))),
            .changesSince(.init(seq: 0, limit: 10)),
            .trimChanges(.init(belowSeq: 0)),
            .syncNow(.init()),
            .debugPanic(.init()),
            .debugTrustCertificate(.init(certificateDER: "AA==")),
            // CR-6: the registry changes only through AddAccount, UpdateAccount and DeleteAccount.
            .removeAccount(.init(accountID: "acct")),
            .removeAccount(.init(accountID: "acct", deleteSecrets: true)),
            // The DEBUG-only store kinds are never the app's, whatever their ops (P6-f), nor an empty release write
            // or the seen intent (the app's mail actions record it through their service operations).
            .journalIntent(.init(ops: [.saveMailboxSyncPreference(.init(accountID: "acct", mailboxPath: "INBOX", mode: .recent))])),
            .applyMirrorBatch(.init(ops: [.markNodeBulkJobScheduled(.init(jobID: "job"))])),
            .queuedChange(.init(ops: [.showNodeMailRuleRun(.init(runID: "run", junkFolders: [], now: 0))])),
            .applyMirrorBatch(.init(ops: [.resetNodeMirror(.init(nodeID: "node"))])),
            .accountStoreWrite(.init(ops: [])),
            .hostMirrorWrite(.init(ops: [.recordDesiredSeen(.init(messageID: "m", desiredSeen: true))])),
            .hostQueuedWrite(.init(ops: [])),
            // The definitions and the Swift kinds' inbox are read on the app's own reader core (P6-u3, P6-u4).
            .definitions(.init(parts: [.inboxSplits])),
            .userRecordChanges(.init()),
            .userRecordChanges(.init(kinds: ["template.v1"], limit: 200)),
            // The jobs are read on the app's own reader core (P6-j2).
            .jobs(.init(accountID: "acct")),
            // So are the Direct reminders (P6-d1s).
            .snoozedMessages(.init(accountID: "acct")),
            .snoozedMessages(.init()),
        ]
        for request in refused {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "\(request)")
            for mode in [PlainpostCoreRequestPolicy.Mode.call, .submit] {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(error)") }
                }
            }
        }
    }

    // MARK: The Node client (P6-h0)

    private static let appProxy = CoreAPIV1.Request.nodeProxyRequest(.init(
        nodeAccountID: "node-account", caller: .app, method: .get, path: "/v1/status", body: ""))

    /// The app's Node traffic and mirror wakes are admitted in their own mode; the lifecycle the service runs is not.
    func testThePolicyAdmitsTheAppsNodeRequestsAndNeverTheClientsLifecycle() throws {
        let submits: [CoreAPIV1.Request] = [
            Self.appProxy,
            .nodeAttachmentFetch(.init(nodeAccountID: "node-account", path: "/v1/mail/attachments/A/1", destination: "/tmp/a")),
        ]
        for request in submits {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .submit, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
        }
        for request: CoreAPIV1.Request in [.nodeMirrorWake(.init(urgent: true)), .nodeMirrorPasses(.init())] {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .call, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit)) { error in
                guard case PlainpostCoreRequestPolicy.Refusal.wrongMode = error else { return XCTFail("\(error)") }
            }
        }
        let lifecycle: [CoreAPIV1.Request] = [
            .nodeClientStart(.init(configs: [.init(nodeAccountID: "node-account", nodeID: "node", policy: .production)])),
            .nodeClientStop(.init()),
            .nodeClientSetVaultOpen(.init(vaultOpen: true, lockdown: false)),
            .nodeMirrorPassBefore(.init(deadline: 1)),
            .nodeClientInvalidate(.init()),
        ]
        for request in lifecycle {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "\(request)")
            for mode in [PlainpostCoreRequestPolicy.Mode.call, .submit] {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(error)") }
                }
            }
        }
    }

    /// P6-n2 (decision 11, decision 21): the Mac's search sends its Node page to the service's writer core as a submit;
    /// the accounts the phase covers (`NodeSearchAccounts`) are a local read the app answers from its own reader core,
    /// so the channel refuses that in either mode.
    func testThePolicyAdmitsTheNodeSearchPageAsASubmitAndNeverItsAccountsRead() throws {
        let page = Self.nodeSearch(nodeAccountID: "node-account")
        XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: page), .submit)
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(page), mode: .submit))
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(page), mode: .call)) { error in
            XCTAssertEqual(error as? PlainpostCoreRequestPolicy.Refusal, .wrongMode("NodeSearch"))
        }
        let accounts = CoreAPIV1.Request.nodeSearchAccounts(.init(scope: .init(accountIDs: [], mailboxIDs: [])))
        XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: accounts))
        for mode in [PlainpostCoreRequestPolicy.Mode.call, .submit] {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(accounts), mode: mode)) { error in
                XCTAssertEqual(error as? PlainpostCoreRequestPolicy.Refusal, .notAdmitted("NodeSearchAccounts"))
            }
        }
    }

    /// P7-u1 (phase 7 decision 5): the Mac app's calendar reads its own reader core and sends its submits to the
    /// service's writer core; the reads (calls) are never the channel's.
    func testThePolicyAdmitsTheCalendarsSubmitsAndNeverItsReads() throws {
        let command = CoreAPIV1.CalendarWireCommand(operationID: "op", connectionID: "conn", generation: 1,
            eventID: "event", invitationID: "invite", revision: "r1", scope: .occurrence, response: .accepted)
        let submits: [CoreAPIV1.Request] = [
            .calendarCapabilities(.init(accountID: "acc")),
            .calendarConfigure(.init(accountID: "acc", command: .caldav(.init(operationID: "setup", expectedGeneration: 0,
                caldav: .init(endpoint: "https://dav.example.test/", username: "me", password: "test", approvedRedirectOrigins: []))))),
            .calendarCommand(.init(accountID: "acc", command: command)),
            .calendarFollowOperation(.init(accountID: "acc", operationID: "op", operation: .response, command: command)),
            .calendarIngest(.init(accountID: "acc", messageIDs: ["m"])),
            .calendarRefresh(.init(accountIDs: ["acc"], subscribe: true)),
            .calendarDisconnect(.init(accountID: "acc", operationID: "op", connectionID: "conn", expectedGeneration: 1)),
        ]
        for request in submits {
            XCTAssertEqual(PlainpostCoreRequestPolicy.mode(of: request), .submit, "\(request)")
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .submit))
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: .call))
            let forwarded = try PlainpostCoreRequestPolicy.forwardedEnvelope(Self.envelope(request), mode: .submit, nodeAttachmentsDirectory: nil)
            XCTAssertEqual(try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: forwarded).request, request)
        }
        let reads: [CoreAPIV1.Request] = [
            .calendarAccess(.init(accountID: "acc")),
            .calendarConnections(.init(accountIDs: ["acc"])),
            .calendarReceipts(.init(accountID: "acc", operationIDs: ["op"])),
            .calendarInvitations(.init(accountID: "acc", messageIDs: ["m"])),
        ]
        for request in reads { XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "\(request)") }
    }

    /// TF-14 (#24): the channel decides who a forwarded request is for. The app may name its person, Ask Mail in its
    /// run or a rule it runs, or none (the service core's channel, the person); any other actor it names is refused.
    /// The CLI is the person at a terminal, whatever its bytes say; the background agent and the browser host are
    /// admitted nothing (`cliAdmission` is the CLI's alone), so nothing of theirs is forwarded.
    func testTheServiceStampsEachClientsActorOnWhatItForwards() throws {
        func forwarded(_ actor: CoreAPIV1.ActionActor?, _ capability: PlainpostClientCapability) throws -> CoreAPIV1.ActionActor? {
            let bytes = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: Self.saveDraft, actor: actor))
            let out = try PlainpostCoreRequestPolicy.forwardedEnvelope(
                bytes, mode: .call, nodeAttachmentsDirectory: nil, capability: capability)
            return try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: out).actor
        }
        let askMail = CoreRequestActor.askMail(runID: "run-1")
        XCTAssertNil(try forwarded(nil, .app))
        XCTAssertEqual(try forwarded(askMail, .app), askMail)
        XCTAssertEqual(try forwarded(CoreRequestActor.rule, .app), CoreRequestActor.rule)
        XCTAssertEqual(try forwarded(.init(origin: .human, surface: .shortcut), .app), .init(origin: .human, surface: .shortcut))
        XCTAssertThrowsError(try forwarded(.init(origin: .agent, runID: "run-1", surface: .mcp), .app))
        XCTAssertThrowsError(try forwarded(.init(origin: .agent, surface: .agentChat), .app), "Ask Mail names its run")
        XCTAssertThrowsError(try forwarded(.init(origin: .human, surface: .cli), .app))
        XCTAssertEqual(try forwarded(askMail, .cli), .init(origin: .human, surface: .cli))
        XCTAssertThrowsError(try forwarded(nil, .agent))
        XCTAssertThrowsError(try forwarded(nil, .browserHost))
    }

    /// The Mac's Node search signs as the service's Node account (custody's record), whatever the app named, and keeps
    /// everything else it asked: the query, scope, mode, limit, cursor and trace ID.
    func testTheServiceStampsItsNodeAccountOnTheAppsNodeSearch() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler, nodeAccountID: { "member-1" })
        let asked = Self.nodeSearch(nodeAccountID: "someone-else")
        let answer = await Self.perform(listener.exportedService(for: .app),
                                        try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: asked, traceID: "trace-s")),
                                        submit: true)
        XCTAssertNil(answer.error)
        let forwarded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(forwarded.request, Self.nodeSearch(nodeAccountID: "member-1"))
        XCTAssertEqual(forwarded.traceID, "trace-s")
        XCTAssertEqual(core.requests.first?.submit, true)
        // Sent as a call, it never reaches the core.
        let refused = await Self.perform(listener.exportedService(for: .app), try Self.envelope(asked), submit: false)
        XCTAssertNotNil(refused.error)
        XCTAssertEqual(core.requests.count, 1)
    }

    /// #76: a Node search naming no Node account (what `CoreNodeSearchPhase` sends) reaches the core with none, so the
    /// core asks each account's own Node; nothing is stamped on it.
    func testTheServiceLeavesANodeSearchNamingNoNodeAccountToTheCore() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler, nodeAccountID: { "member-1" })
        let asked = CoreAPIV1.Request.nodeSearch(.init(
            nodeAccountID: nil, query: "lighthouse", scope: .init(accountIDs: ["acc-1"], mailboxIDs: []),
            mode: .conversations, limit: 50, cursor: "c1"))
        let answer = await Self.perform(listener.exportedService(for: .app), try Self.envelope(asked), submit: true)
        XCTAssertNil(answer.error)
        let forwarded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(forwarded.request, asked)
    }

    /// The app's user-record pass runs as the service's Node account, whatever the app named (P6-u4: the app's client
    /// holds a placeholder), keeping its `force`.
    func testTheServiceStampsItsNodeAccountOnTheAppsUserRecordSync() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler, nodeAccountID: { "member-1" })
        let asked = CoreAPIV1.Request.userRecordSync(.init(nodeAccountID: "service", force: true))
        let answer = await Self.perform(listener.exportedService(for: .app), try Self.envelope(asked), submit: true)
        XCTAssertNil(answer.error)
        let forwarded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(forwarded.request, .userRecordSync(.init(nodeAccountID: "member-1", force: true)))
    }

    private static func nodeSearch(nodeAccountID: String) -> CoreAPIV1.Request {
        .nodeSearch(.init(nodeAccountID: nodeAccountID, query: "lighthouse", scope: .init(accountIDs: ["acc-1"], mailboxIDs: []),
                          mode: .conversations, limit: 50, cursor: "c1"))
    }

    /// The caller is the channel's: a proxy the app sent as `service` reaches the core as `app`.
    func testTheServiceStampsTheAppCallerOnAProxy() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let forged = CoreAPIV1.Request.nodeProxyRequest(.init(
            nodeAccountID: "node-account", caller: .service, method: .post, path: "/v1/mutations", body: ""))
        let answer = await Self.perform(listener.exportedService(for: .app),
                                        try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: forged, traceID: "trace-1")),
                                        submit: true)
        XCTAssertNil(answer.error)
        let forwarded = try XCTUnwrap(core.requests.first?.envelope)
        let decoded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: forwarded)
        guard case .nodeProxyRequest(let proxy) = decoded.request else { return XCTFail("\(decoded.request)") }
        XCTAssertEqual(proxy.caller, .app)
        XCTAssertEqual(proxy.path, "/v1/mutations")
        XCTAssertEqual(decoded.traceID, "trace-1")
        // Already the app's: re-encoded to the same request (JSONEncoder promises no key order).
        let honest = try Self.envelope(Self.appProxy)
        _ = await Self.perform(listener.exportedService(for: .app), honest, submit: true)
        XCTAssertEqual(try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: XCTUnwrap(core.requests.last?.envelope)).request,
                       Self.appProxy)
    }

    /// P6-h2 (decision 21's review): the Mac app's mail intents go through the service's operations, which submit them
    /// on the service's own core, so none of the router's requests is admitted from the app; nor the switcher's, the
    /// scheduled-job relay (the app's Node session route reaches it), the lane's invalidation or the custody host's
    /// requests. A reader kind (`NodeClientStatus`) is the app's own reader core's.
    func testTheServicesNodeRequestsAreNeverTheApps() throws {
        let serviceOnly: [CoreAPIV1.Request] = [
            .performMailIntent(.init(messageID: "m", intent: .archive)),
            .saveNodeDraft(.init(draftID: "d")),
            .sendMailIntent(.init(draftID: "d")),
            .journalArchiveBatch(.init(messageIDs: ["m"], archiveMailbox: "Archive")),
            .dispatchArchiveBatch(.init(operationIDs: ["op"])),
            .approvedSendRoute(.init(sendRequestID: "r")),
            .submitScheduledJobOperation(.init(nodeAccountID: "node-account", body: "e30=")),
            .attachNodeAccount(.init(accountID: "a", nodeAccountID: "node-account")),
            .releaseNodeAccounts(.init()),
            .nodeSwitchDiagnosis(.init()),
            .importNodePendingSwitches(.init(plainpostAccountID: "device", entries: [])),
            .nodeClientInvalidate(.init(nodeAccountID: "node-account")),
            .nodeClientStatus(.init()),
        ]
        for request in serviceOnly {
            XCTAssertNil(PlainpostCoreRequestPolicy.mode(of: request), "\(request)")
            for mode in [PlainpostCoreRequestPolicy.Mode.call, .submit] {
                XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Self.envelope(request), mode: mode)) { error in
                    guard case PlainpostCoreRequestPolicy.Refusal.notAdmitted = error else { return XCTFail("\(error)") }
                }
            }
        }
    }

    /// P6-h2: the app's Node traffic names the service's Node account (custody's record), whatever the app said.
    func testTheServiceStampsItsNodeAccountOnTheAppsNodeTraffic() async throws {
        let core = FakeServiceCore()
        let root = try Self.sandbox()
        defer { try? FileManager.default.removeItem(at: root) }
        let attachments = PlainpostCoreRequestPolicy.nodeAttachmentsDirectory(besideDatabase: root.appendingPathComponent("Plainpost.sqlite"))
        try FileManager.default.createDirectory(at: attachments, withIntermediateDirectories: true)
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler,
            nodeAttachmentsDirectory: attachments, nodeAccountID: { "member-1" })
        let proxy = CoreAPIV1.Request.nodeProxyRequest(.init(
            nodeAccountID: "someone-else", caller: .app, method: .get, path: "/v1/status", body: ""))
        let fetch = CoreAPIV1.Request.nodeAttachmentFetch(.init(
            nodeAccountID: "someone-else", path: "/v1/mail/attachments/A/1",
            destination: attachments.appendingPathComponent("a.bin").path))
        for request in [proxy, fetch] {
            let answer = await Self.perform(listener.exportedService(for: .app), try Self.envelope(request), submit: true)
            XCTAssertNil(answer.error)
        }
        let forwarded = try core.requests.map { try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: $0.envelope).request }
        guard forwarded.count == 2, case .nodeProxyRequest(let sentProxy) = forwarded[0],
              case .nodeAttachmentFetch(let sentFetch) = forwarded[1] else { return XCTFail("\(forwarded)") }
        XCTAssertEqual(sentProxy.nodeAccountID, "member-1")
        XCTAssertEqual(sentFetch.nodeAccountID, "member-1")

        // Without a Node account the payload's stays; custody answers it only for the membership's ID.
        XCTAssertEqual(try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: PlainpostCoreRequestPolicy.forwardedEnvelope(
            Self.envelope(proxy), mode: .submit, nodeAttachmentsDirectory: nil, nodeAccountID: nil)).request, proxy)
    }

    /// #76: app traffic that names another live membership of this Mac (an account that membership's Node serves) keeps
    /// it; one naming no live membership still gets the service's.
    func testTheAppsTrafficForAnotherLiveMembershipKeepsIt() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler,
            nodeAccountID: { "member-1" }, liveNodeAccountIDs: { ["member-1", "member-2"] })
        for named in ["member-2", "someone-else"] {
            let proxy = CoreAPIV1.Request.nodeProxyRequest(.init(
                nodeAccountID: named, caller: .app, method: .post, path: "/v1/scheduled-jobs/read", body: ""))
            let answer = await Self.perform(listener.exportedService(for: .app), try Self.envelope(proxy), submit: true)
            XCTAssertNil(answer.error)
        }
        let forwarded = try core.requests.map { try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: $0.envelope).request }
        let named = forwarded.compactMap { request -> String? in
            if case .nodeProxyRequest(let proxy) = request { return proxy.nodeAccountID }
            return nil
        }
        XCTAssertEqual(named, ["member-2", "member-1"])
    }

    /// A duplicate key reads differently in Swift (the first) and Go (the last): the service forwards only what it
    /// decoded, so `{"caller":"app","caller":"service"}` reaches the core with one caller, `app`.
    func testADuplicateCallerKeyReachesTheCoreAsTheApp() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let duplicate = try Self.duplicateCallerEnvelope(path: "/v1/mutations")
        let answer = await Self.perform(listener.exportedService(for: .app), duplicate, submit: true)
        XCTAssertNil(answer.error)
        let forwarded = String(decoding: try XCTUnwrap(core.requests.first?.envelope), as: UTF8.self)
        XCTAssertEqual(forwarded.components(separatedBy: #""caller""#).count - 1, 1, forwarded)
        XCTAssertTrue(forwarded.contains(#""caller":"app""#), forwarded)
        XCTAssertFalse(forwarded.contains("service"), forwarded)
    }

    /// Every admitted request is re-encoded, not just a Node proxy: the core never sees the app's bytes.
    func testEveryAdmittedRequestIsReencoded() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let canonical = try Self.envelope(Self.saveDraft)
        var spaced = Data(" ".utf8)
        spaced.append(canonical)
        spaced.append(Data("\n".utf8))
        _ = await Self.perform(listener.exportedService(for: .app), spaced, submit: false)
        // Foundation's JSONEncoder doesn't promise a key order (macOS 27 varies it between encodes), so the check is
        // that the core got the service's own encoding of the same request, never the app's bytes.
        let forwarded = try XCTUnwrap(core.requests.first?.envelope)
        XCTAssertNotEqual(forwarded, spaced)
        XCTAssertFalse(forwarded.first == UInt8(ascii: " ") || forwarded.last == UInt8(ascii: "\n"))
        XCTAssertEqual(try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: forwarded).request, Self.saveDraft)
    }

    /// `{"request":{…"caller":"app","caller":"service"…}}`: Swift's decoder keeps the first, Go's the last.
    static func duplicateCallerEnvelope(path: String) throws -> Data {
        let honest = String(decoding: try envelope(.nodeProxyRequest(.init(
            nodeAccountID: "node-account", caller: .app, method: .post, path: path, body: ""))), as: UTF8.self)
        XCTAssertTrue(honest.contains(#""caller":"app""#), honest)
        return Data(honest.replacingOccurrences(of: #""caller":"app""#, with: #""caller":"app","caller":"service""#).utf8)
    }

    // MARK: Attachment destinations (P6-h0)

    func testAnAttachmentFetchMayWriteOnlyIntoTheNodeAttachmentsDirectory() throws {
        let sandbox = try Self.sandbox()
        defer { try? FileManager.default.removeItem(at: sandbox) }
        let attachments = sandbox.appendingPathComponent(PlainpostCoreRequestPolicy.nodeAttachmentsDirectoryName, isDirectory: true)
        let nested = attachments.appendingPathComponent("acct", isDirectory: true)
        let evil = sandbox.appendingPathComponent("NodeAttachments-evil", isDirectory: true)
        let outside = sandbox.appendingPathComponent("Outside", isDirectory: true)
        for directory in [attachments, nested, evil, outside] {
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        }
        // A link inside the attachments directory to a directory outside it.
        let link = attachments.appendingPathComponent("link")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: outside)

        let allowed = [
            attachments.appendingPathComponent("a.bin").path,
            nested.appendingPathComponent("a.bin").path,
        ]
        let refused = [
            attachments.path + "/../Plainpost.sqlite",
            attachments.path + "/acct/../../Plainpost.sqlite",
            attachments.path + "/./a.bin",
            link.appendingPathComponent("a.bin").path,
            outside.appendingPathComponent("a.bin").path,
            sandbox.appendingPathComponent("Plainpost.sqlite").path,
            evil.appendingPathComponent("a.bin").path,
            attachments.path,
            attachments.path + "/",
            attachments.appendingPathComponent("missing/a.bin").path,
            "NodeAttachments/a.bin",
            "",
        ]
        for destination in allowed {
            XCTAssertTrue(PlainpostCoreRequestPolicy.admitsAttachmentDestination(destination, in: attachments), destination)
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.forwardedEnvelope(
                Self.fetchEnvelope(destination), mode: .submit, nodeAttachmentsDirectory: attachments), destination)
        }
        for destination in refused {
            XCTAssertFalse(PlainpostCoreRequestPolicy.admitsAttachmentDestination(destination, in: attachments), destination)
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.forwardedEnvelope(
                Self.fetchEnvelope(destination), mode: .submit, nodeAttachmentsDirectory: attachments), destination) {
                XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .destinationNotAllowed)
            }
        }
        // A service without the directory refuses every fetch.
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.forwardedEnvelope(
            Self.fetchEnvelope(allowed[0]), mode: .submit, nodeAttachmentsDirectory: nil)) {
            XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .destinationNotAllowed)
        }
        XCTAssertEqual(PlainpostCoreRequestPolicy.nodeAttachmentsDirectory(besideDatabase: sandbox.appendingPathComponent("Plainpost.sqlite")),
                       attachments)
    }

    /// The listener refuses a fetch outside the directory before anything reaches the core, and forwards one inside.
    func testTheListenerChecksAnAttachmentFetchsDestination() async throws {
        let sandbox = try Self.sandbox()
        defer { try? FileManager.default.removeItem(at: sandbox) }
        let attachments = sandbox.appendingPathComponent("NodeAttachments", isDirectory: true)
        try FileManager.default.createDirectory(at: attachments, withIntermediateDirectories: true)
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler,
                                                nodeAttachmentsDirectory: attachments)
        let store = sandbox.appendingPathComponent("Plainpost.sqlite").path
        let refused = await Self.perform(listener.exportedService(for: .app), try Self.fetchEnvelope(store), submit: true)
        XCTAssertEqual(refused.error?.code, .invalidRequest)
        XCTAssertEqual(core.requests.count, 0)
        let inside = attachments.appendingPathComponent("a.bin").path
        let answer = await Self.perform(listener.exportedService(for: .app), try Self.fetchEnvelope(inside), submit: true)
        XCTAssertNil(answer.error)
        XCTAssertEqual(core.requests.count, 1)
        // A listener without the directory refuses every fetch.
        let bare = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let unconfigured = await Self.perform(bare.exportedService(for: .app), try Self.fetchEnvelope(inside), submit: true)
        XCTAssertEqual(unconfigured.error?.code, .invalidRequest)
        XCTAssertEqual(core.requests.count, 1)
    }

    private static func fetchEnvelope(_ destination: String) throws -> Data {
        try envelope(.nodeAttachmentFetch(.init(nodeAccountID: "node-account", path: "/v1/mail/attachments/A/1",
                                                destination: destination)))
    }

    private static func sandbox() throws -> URL {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-channel-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        return directory
    }

    func testThePolicyBoundsAndDecodesTheBytes() {
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Data(), mode: .call)) {
            XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .tooLarge)
        }
        let huge = Data(repeating: 0x20, count: PlainpostCoreRequestPolicy.maximumRequestSize + 1)
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(huge, mode: .call)) {
            XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .tooLarge)
        }
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(Data("{".utf8), mode: .call)) {
            XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .undecodable)
        }
        let unknownKind = Data(#"{"request":{"kind":"DropEverything"}}"#.utf8)
        XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(unknownKind, mode: .call)) {
            XCTAssertEqual($0 as? PlainpostCoreRequestPolicy.Refusal, .undecodable)
        }
    }

    // MARK: Listener

    func testTheInterfaceAdmitsOnlyData() {
        let interface = PlainpostServiceXPCInterface.make()
        let selector = #selector(PlainpostServiceXPCProtocol.performCoreRequest(_:submit:reply:))
        for ofReply in [false, true] {
            let classes = interface.classes(for: selector, argumentIndex: 0, ofReply: ofReply)
            XCTAssertEqual(classes.count, 1)
            XCTAssertTrue(classes.contains { ($0 as? AnyClass) == NSData.self })
        }
    }

    func testTheListenerForwardsOnlyAdmittedAppRequests() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let payload = try Self.envelope(Self.saveDraft)

        for capability in PlainpostClientCapability.allCases where capability != .app && capability != .cli {
            let answer = await Self.perform(listener.exportedService(for: capability), payload, submit: false)
            XCTAssertNil(answer.response)
            // The native host reaches the channel for its signed PerformAction alone: a draft is refused as a request.
            XCTAssertEqual(answer.error?.code, capability == .browserHost ? .invalidRequest : .clientUnauthorized, "\(capability)")
        }
        let read = try Self.envelope(.changesSince(.init(seq: 0, limit: 10)))
        let refused = await Self.perform(listener.exportedService(for: .app), read, submit: false)
        XCTAssertEqual(refused.error?.code, .invalidRequest)
        let wrongMode = await Self.perform(listener.exportedService(for: .app), payload, submit: true)
        XCTAssertEqual(wrongMode.error?.code, .invalidRequest)
        XCTAssertEqual(core.requests.count, 0, "nothing refused reaches the core")

        let answer = await Self.perform(listener.exportedService(for: .app), payload, submit: false)
        XCTAssertNil(answer.error)
        XCTAssertEqual(answer.response, FakeServiceCore.accepted)
        XCTAssertEqual(core.requests.map(\.submit), [false])
        // Re-encoded from what the policy decoded (JSON key order isn't stable between encodes): the same request.
        let forwarded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: XCTUnwrap(core.requests.first?.envelope))
        XCTAssertEqual(forwarded, try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: payload))
    }

    func testAListenerWithoutAWriterCoreAnswersUnavailable() async throws {
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator())
        let answer = await Self.perform(listener.exportedService(for: .app), try Self.envelope(Self.saveDraft), submit: false)
        XCTAssertNil(answer.response)
        XCTAssertEqual(answer.error?.code, .operationFailed)
    }

    // MARK: Client round trip

    func testTheClientRoundTripsCallsAndSubmitsThroughTheListener() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let connection = ExportConnection(service: listener.exportedService(for: .app))
        let client = PlainpostServiceClient(connectionFactory: { connection })

        let payload = try Self.envelope(Self.saveDraft)
        let blocking = try await Task.detached { try client.performCoreRequestBlocking(payload) }.value
        XCTAssertEqual(blocking, FakeServiceCore.accepted)
        let awaited = try await client.performCoreRequest(payload, submit: false)
        XCTAssertEqual(awaited, FakeServiceCore.accepted)
        let delivery = try Self.envelope(.deliverApprovedSend(.init(requestID: "req", actorID: "user")))
        _ = try await client.performCoreRequest(delivery, submit: true)
        XCTAssertEqual(core.requests.map(\.submit), [false, false, true])

        // The client refuses what the service would, without a round trip.
        let read = try Self.envelope(.changesSince(.init(seq: 0, limit: 10)))
        XCTAssertThrowsError(try client.performCoreRequestBlocking(read)) {
            XCTAssertEqual($0 as? PlainpostServiceClientError, .invalidRequest)
        }
        XCTAssertEqual(core.requests.count, 3)
    }

    /// The CLI's writes go over the channel too (P4-f2); the browser host and the agent are refused before
    /// anything is sent.
    func testOnlyTheAppTheCLIAndTheNativeHostMayUseTheChannel() async throws {
        let core = FakeServiceCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let agent = ExportConnection(service: listener.exportedService(for: .agent))
        XCTAssertThrowsError(try PlainpostServiceClient(connectionFactory: { agent }, capability: .agent)
            .performCoreRequestBlocking(Self.envelope(Self.saveDraft))) {
            XCTAssertEqual($0 as? PlainpostServiceClientError, .clientUnauthorized)
        }
        // The native host reaches the channel, and only for its signed PerformAction: a draft is refused before it's
        // sent, and by the listener when sent anyway.
        let host = ExportConnection(service: listener.exportedService(for: .browserHost))
        XCTAssertThrowsError(try PlainpostServiceClient(connectionFactory: { host }, capability: .browserHost)
            .performCoreRequestBlocking(Self.envelope(Self.saveDraft))) {
            XCTAssertEqual($0 as? PlainpostServiceClientError, .invalidRequest)
        }
        let refused = await Self.perform(listener.exportedService(for: .browserHost), try Self.envelope(Self.saveDraft), submit: false)
        XCTAssertNotNil(refused.error)
        XCTAssertEqual(core.requests.count, 0)
        let connection = ExportConnection(service: listener.exportedService(for: .cli))
        let client = PlainpostServiceClient(connectionFactory: { connection }, capability: .cli)
        XCTAssertNotNil(try client.performCoreRequestBlocking(Self.envelope(Self.saveDraft)))
        XCTAssertEqual(core.requests.count, 1)
    }

    // MARK: Helpers

    private static func coordinator() -> PlainpostServiceLifecycleCoordinator {
        PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: CoreChannelLockedVaultKeyProvider()),
            prepareForegroundUnlock: {}, beginVaultLockdown: {}, confirmVaultLocked: {}, reopenRuntimeConstruction: {}
        )
    }

    private static func perform(
        _ service: PlainpostServiceXPCProtocol, _ envelope: Data, submit: Bool
    ) async -> (response: Data?, error: PlainpostXPCErrorDTO?) {
        await withCheckedContinuation { continuation in
            service.performCoreRequest(envelope, submit: submit) { continuation.resume(returning: ($0, $1)) }
        }
    }
}

/// The service's writer core as the listener sees it: records each request and answers `Accepted`.
private final class FakeServiceCore: @unchecked Sendable {
    static let accepted = Data(#"{"ok":true,"result":{"kind":"Accepted"}}"#.utf8)
    private let lock = NSLock()
    private var recorded: [(envelope: Data, submit: Bool)] = []
    private var reads = 0
    private let grants: [CoreAPIV1.AgentGrant]

    /// Every request but the service's own `AgentGrants` reads, which `grantReads` counts.
    var requests: [(envelope: Data, submit: Bool)] { lock.withLock { recorded } }
    var grantReads: Int { lock.withLock { reads } }

    init(grants: [CoreAPIV1.AgentGrant] = []) { self.grants = grants }

    var handler: PlainpostCoreRequestHandler {
        { [self] envelope, submit in
            if !submit, case .agentGrants? = try? JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request {
                lock.withLock { reads += 1 }
                return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .agentGrantsResult(.init(grants: grants))))
            }
            lock.withLock { recorded.append((envelope, submit)) }
            return Self.accepted
        }
    }
}

/// A connection whose remote object is a listener's export, in process.
private final class ExportConnection: PlainpostServiceClientConnection, @unchecked Sendable {
    let service: PlainpostServiceXPCProtocol
    var interruptionHandler: (@Sendable () -> Void)?
    var invalidationHandler: (@Sendable () -> Void)?

    init(service: PlainpostServiceXPCProtocol) { self.service = service }
    func activate() {}
    func invalidate() {}
    func remoteService(errorHandler: @escaping @Sendable (Error) -> Void) -> PlainpostServiceXPCProtocol? { service }
}

struct CoreChannelLockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { nil }
    func countMatchingItems() async throws -> Int { 1 }
}
