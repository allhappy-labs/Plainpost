#if DEBUG
import Combine
import CryptoKit
import Foundation
import OSLog
import PlainpostAccountProtocol
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeSeeding
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostUI
import SwiftUI

extension Notification.Name {
    /// Posted on the main actor with the fixture's description of each accepted mutation.
    static let plainpostDebugNodeMutation = Notification.Name("PlainpostDebugNodeMutation")
}

/// In-app two-account Sync Node for the multi-account UI acceptance fixture
/// (`PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE`). It serves `ada@example.test`
/// (primary) and `grace@example.test`, each with its own mailboxes and one
/// message, through the production codecs. Mutations are signed with a
/// placeholder signature for mailboxes whose authority epoch was installed,
/// accepted only for a listed account, and reported to the visible
/// `DebugNodeMutationLog` so a UI test can see which account an action used.
///
/// Optional failure modes, each behind its own launch environment variable:
/// - `failsSend` (`PLAINPOST_DEBUG_NODE_FAILING_SEND`): every send is rejected
///   and logged as "send rejected <account>".
/// - `dropsPrimaryAfterRejectedSend`
///   (`PLAINPOST_DEBUG_NODE_DROP_PRIMARY_AFTER_REJECTED_SEND`): once a send was
///   rejected, the account catalog stops listing the primary account, as when
///   it is removed on the Mac. Its mail stays readable.
/// - `singleAccount` (`PLAINPOST_DEBUG_NODE_SINGLE_ACCOUNT`): the catalog lists
///   only the primary account.
/// - `signInRequired` (`PLAINPOST_DEBUG_NODE_SIGN_IN_REQUIRED`): the catalog lists the
///   account with this address as `authentication_required`, as when the Node's Google
///   grant has expired.
///
/// Open-speed measurement (`Scripts/measure-ios-open.sh`), each optional:
/// - `latency` (`PLAINPOST_DEBUG_NODE_LATENCY_MS`): every request waits this long first,
///   like a round trip to a real Node.
/// - `bulkCount` (`PLAINPOST_DEBUG_NODE_BULK_MESSAGES`): grace's Inbox also holds this many
///   older messages, so the mirror and the list have a real mailbox's size.
/// - `lateMessageID` (`PLAINPOST_DEBUG_NODE_LATE_MESSAGE`): a new message to grace, with this
///   id, reaches the Node only at `deliverLateMessage()`, as new mail does just before its push.
///
/// - `providerSearch` (`PLAINPOST_DEBUG_NODE_PROVIDER_SEARCH`): the Node lists
///   `provider_search.v1` and `hosted.v1`, and a search finds one message of grace's at her
///   provider ("Lighthouse tour", never in the mirror's snapshot) with `bodySearched: true`.
///   It is served on the scoped message route, so the phone can mirror the hit.
///
/// - `conversation` (`PLAINPOST_DEBUG_NODE_CONVERSATION`): grace's Inbox also holds two replies to
///   her fixture message, as one Gmail conversation: `conv.reply` names the fixture message in
///   In-Reply-To and References, and `conv.late` names only `conv.reply` in In-Reply-To and is
///   listed first, so the mirror commits it before its parent. The core keeps a Sync Node
///   account's header grouping (P5-h2), so all three are one conversation.
///
/// Every search is answered as search v2, as every Node does.
///
/// It also serves the mirror's routes (deltas and coordinates): an accepted
/// read, archive or delete changes the fixture message and publishes an
/// upsert, as the Node does, so the phone's mirror follows it.
actor DebugTwoAccountNodeSender: NodeSessionRequestSending, NodePendingRequestReconciling, NodeMutationOperationSigning,
    NodeAuthorityEpochUpdating {
    private struct Account {
        let logicalMailboxID: LogicalMailboxID
        let identity: String
        let primary: Bool
        let mailboxes: [(displayName: String, handle: String, role: String)]
        let messageID: String
        let subject: String
    }

    private let accounts = [
        Account(
            logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 1, count: 32))!,
            identity: "ada@example.test", primary: true,
            mailboxes: [("Inbox", "INBOX", "inbox"), ("Drafts", "[Gmail]/Drafts", "drafts")],
            messageID: "ada-fixture-message", subject: "Analytical engine notes"
        ),
        Account(
            logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 2, count: 32))!,
            identity: "grace@example.test", primary: false,
            mailboxes: [("Inbox", "INBOX", "inbox"), ("Drafts", "Drafts", "drafts"), ("Receipts", "Receipts", "other")],
            messageID: "gm2.00000000000000000000000000000000000000a2", subject: "Compiler review"
        ),
    ]
    private let url = URL(string: "https://node.example.ts.net:443")!
    /// The fixture Node's device id, as its signed operations name it. A canonical (version 4) UUID: the core's
    /// custody signs every request to it (P6-h1), and a signed request names only canonical UUIDs.
    static let nodeID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
    private nonisolated let epochs = DebugAuthorityEpochs()
    private let failsSend: Bool
    private let dropsPrimaryAfterRejectedSend: Bool
    private let singleAccount: Bool
    private let signInRequired: String?
    private let providerSearch: Bool
    private let conversation: Bool
    /// grace's replies to her fixture message (`conversation`), in the order the Node lists them.
    static let conversationIDs = ["conv.late", "conv.reply"]
    /// The Gmail thread ID (`gm2.` form) the Node gives the conversation's replies.
    static let conversationThreadID = "gm2." + String(repeating: "c", count: 40)
    /// grace's message that only her provider's search finds (`providerSearch`).
    private static let providerHitID = "gm2.lighthouse"
    private var rejectedSend = false
    /// Drafts saved through this fixture, so a send can read their state.
    private var savedDraftIDs: Set<String> = []
    /// Each fixture message's folder and flags, changed by accepted mutations.
    private var placement: [String: (path: String, flags: [String])] = [:]
    /// Other folders a fixture message is also in (Gmail's All Mail), set by `placeForTest`.
    private var alsoIn: [String: [String]] = [:]
    /// Published changes, oldest first; a delta cursor is "d:<count>".
    private var changes: [NodeSyncChange] = []
    private let latency: Duration
    private let bulkCount: Int
    private let lateMessageID: String?
    private var lateDeliveredAt: Date?
    private var lateMessageDelivered: Bool { lateDeliveredAt != nil }
    /// Delta cursors name this launch, so a cursor a previous launch's fixture Node
    /// issued (a kept measurement database) restarts at this launch's first change.
    private let launchID = UUID().uuidString.prefix(8)

    init(
        failsSend: Bool = false, dropsPrimaryAfterRejectedSend: Bool = false, singleAccount: Bool = false,
        signInRequired: String? = nil, latency: Duration = .zero, bulkCount: Int = 0, lateMessageID: String? = nil,
        providerSearch: Bool = false, conversation: Bool = false
    ) {
        self.providerSearch = providerSearch
        self.conversation = conversation
        self.failsSend = failsSend
        self.dropsPrimaryAfterRejectedSend = dropsPrimaryAfterRejectedSend
        self.singleAccount = singleAccount
        self.signInRequired = signInRequired
        self.latency = latency
        self.bulkCount = bulkCount
        self.lateMessageID = lateMessageID
    }

    /// The fixture Node's address: made up, so only `DebugRouteNodeToHost` reaches it.
    static let endpoint = "https://node.example.ts.net:443"

    /// The phone's Node client for this fixture (P6-h1): the core's lane and client, the wire served here
    /// (`DebugRouteNodeToHost`). The writer core opens with debugHooks for a fixture launch.
    static func coreNodeClient(serving sender: DebugTwoAccountNodeSender, databaseURL: URL) -> IOSCoreNodeClient? {
        do {
            return try IOSCoreNodeClient.debugFixture(nodeID: nodeID, endpoint: endpoint) { method, path, body in
                try await sender.send(method: method, path: path, body: body, maximumResponseBytes: 50 << 20)
            }
        } catch {
            assertionFailure("The fixture Node's client couldn't be made: \(error)")
            return nil
        }
    }

    /// Reads the failure modes from the launch environment.
    static func fromEnvironment(_ environment: [String: String] = ProcessInfo.processInfo.environment) -> DebugTwoAccountNodeSender {
        DebugTwoAccountNodeSender(
            failsSend: environment["PLAINPOST_DEBUG_NODE_FAILING_SEND"] == "1",
            dropsPrimaryAfterRejectedSend: environment["PLAINPOST_DEBUG_NODE_DROP_PRIMARY_AFTER_REJECTED_SEND"] == "1",
            singleAccount: environment["PLAINPOST_DEBUG_NODE_SINGLE_ACCOUNT"] == "1",
            signInRequired: environment["PLAINPOST_DEBUG_NODE_SIGN_IN_REQUIRED"],
            latency: .milliseconds(Int(environment["PLAINPOST_DEBUG_NODE_LATENCY_MS"] ?? "") ?? 0),
            bulkCount: Int(environment["PLAINPOST_DEBUG_NODE_BULK_MESSAGES"] ?? "") ?? 0,
            lateMessageID: environment["PLAINPOST_DEBUG_NODE_LATE_MESSAGE"],
            providerSearch: environment["PLAINPOST_DEBUG_NODE_PROVIDER_SEARCH"] == "1",
            conversation: environment["PLAINPOST_DEBUG_NODE_CONVERSATION"] == "1"
        )
    }

    /// New mail reaches the Node: the late message is published as an upsert to grace.
    func deliverLateMessage() throws {
        guard let lateMessageID, !lateMessageDelivered, let grace = accounts.first(where: { !$0.primary }) else { return }
        lateDeliveredAt = Date()
        changes.append(try NodeSyncChange(
            kind: "upsert", logicalMailboxID: grace.logicalMailboxID,
            messageID: lateMessageID, threadID: "thread-\(lateMessageID)"
        ))
    }

    /// Every message the Node holds for `account`: its fixture message and, for grace, the
    /// late message once delivered and the bulk mail.
    private func messages(_ account: Account) -> [NodeSyncMessage] {
        var listed: [NodeSyncMessage] = []
        if place(account).path != "Trash" { listed.append(message(account)) }
        if !account.primary {
            if lateMessageDelivered, let lateMessageID, let late = graceExtra(lateMessageID) { listed.append(late) }
            if conversation { listed += Self.conversationIDs.compactMap(graceExtra) }
            listed += (0..<bulkCount).map(bulkMessage)
        }
        return listed
    }

    private static let bulkPrefix = "bulk."
    private static let requestLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "perf-node")

    /// grace's measurement mail beyond the fixture message: the late message and the bulk mail.
    private func graceExtra(_ id: String) -> NodeSyncMessage? {
        if conversation, let index = Self.conversationIDs.firstIndex(of: id),
           let grace = accounts.first(where: { !$0.primary }) {
            let stamp = index == 0 ? "2026-09-14T12:00:00Z" : "2026-09-14T11:00:00Z"
            let parent = index == 0 ? "<conv.reply@fixture.test>" : "<\(grace.messageID)@fixture.test>"
            return NodeSyncMessage(
                attachments: [], bcc: [], cc: [], conversationKey: Self.conversationKey(id), flags: [],
                from: [NodeSyncAddress(displayName: index == 0 ? "Ada Lovelace" : "Grace Hopper",
                                       mailbox: index == 0 ? "lovelace@example.test" : "hopper@example.test")],
                htmlBody: NodeSyncBody(state: .absent, value: nil),
                id: id, inReplyTo: [parent], labels: ["inbox"], receivedAt: stamp, references: index == 0 ? [] : [parent],
                replyTo: [], sentAt: stamp, subject: "Re: \(grace.subject)",
                textBody: NodeSyncBody(state: .complete, value: "Reply \(index) to the compiler review."),
                threadID: Self.conversationThreadID, to: [NodeSyncAddress(displayName: "", mailbox: grace.identity)]
            )
        }
        if providerSearch, id == Self.providerHitID {
            let stamp = "2025-03-02T09:00:00Z"
            return NodeSyncMessage(
                attachments: [], bcc: [], cc: [], conversationKey: Self.conversationKey(id), flags: ["seen"],
                from: [NodeSyncAddress(displayName: "Harbour Tours", mailbox: "tours@example.test")],
                htmlBody: NodeSyncBody(state: .absent, value: nil),
                id: id, inReplyTo: [], labels: ["inbox"], receivedAt: stamp, references: [],
                replyTo: [], sentAt: stamp, subject: "Lighthouse tour",
                textBody: NodeSyncBody(state: .complete, value: "Your lighthouse tour starts at the north pier."),
                threadID: "thread-\(id)", to: [NodeSyncAddress(displayName: "", mailbox: "grace@example.test")]
            )
        }
        if id == lateMessageID, lateMessageDelivered {
            let stamp = (lateDeliveredAt ?? Date()).formatted(.iso8601)
            return NodeSyncMessage(
                attachments: [], bcc: [], cc: [], conversationKey: Self.conversationKey(id), flags: [],
                from: [NodeSyncAddress(displayName: "Grace Hopper", mailbox: "hopper@example.test")],
                htmlBody: NodeSyncBody(state: .complete, value: "<html><body><p>The compiler review is attached below.</p><p>"
                    + String(repeating: "Notes on the new release and what changed since last week. ", count: 30) + "</p></body></html>"),
                id: id, inReplyTo: [], labels: ["inbox"], receivedAt: stamp, references: [],
                replyTo: [], sentAt: stamp, subject: "Compiler review (new)",
                textBody: NodeSyncBody(state: .complete, value: "The compiler review is attached below."),
                threadID: "thread-\(id)", to: [NodeSyncAddress(displayName: "", mailbox: "grace@example.test")]
            )
        }
        guard id.hasPrefix(Self.bulkPrefix), let index = Int(id.dropFirst(Self.bulkPrefix.count)), index < bulkCount else { return nil }
        return bulkMessage(index)
    }

    /// The fixture Node's conversation key for a message: a local key (`cvl_`) of its Node message ID, unique per
    /// message, as a real Node would send for mail without a Message-ID, Date or From (conversation-key-v1).
    private static func conversationKey(_ id: String) -> String {
        "cvl_" + SHA256.hash(data: Data(id.utf8)).map { String(format: "%02x", $0) }.joined().prefix(40)
    }

    private func bulkMessage(_ index: Int) -> NodeSyncMessage {
        let received = Date(timeIntervalSince1970: 1_757_000_000 - Double(index) * 3_600)
        let stamp = received.formatted(.iso8601)
        return NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: Self.conversationKey(Self.bulkPrefix + String(index)),
            flags: index % 3 == 0 ? [] : ["seen"],
            from: [NodeSyncAddress(displayName: "Sender \(index % 40)", mailbox: "sender\(index % 40)@example.test")],
            htmlBody: NodeSyncBody(state: .complete, value: "<html><body><p>Bulk message \(index).</p><p>"
                + String(repeating: "Some ordinary newsletter text. ", count: 40) + "</p></body></html>"),
            id: Self.bulkPrefix + String(index), inReplyTo: [], labels: ["inbox"], receivedAt: stamp, references: [],
            replyTo: [], sentAt: stamp, subject: "Bulk message \(index)",
            textBody: NodeSyncBody(state: .complete, value: "Bulk message \(index)."),
            threadID: "thread-bulk-\(index)", to: [NodeSyncAddress(displayName: "", mailbox: "grace@example.test")]
        )
    }


    private var listedAccounts: [Account] {
        if singleAccount { return accounts.filter(\.primary) }
        return dropsPrimaryAfterRejectedSend && rejectedSend ? accounts.filter { !$0.primary } : accounts
    }

    func reconcilePendingRequest() async throws -> NodeHTTPResponse? { nil }

    nonisolated func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {
        epochs.set(epoch, for: logicalMailboxID)
    }

    nonisolated func signMutation(variant: NodeSyncOperationVariant, logicalMailboxID: LogicalMailboxID, idempotencyKey: String, issuedAt: String) throws -> Data {
        guard let epoch = epochs.epoch(for: logicalMailboxID) else { throw NodeSyncError.invalidValue }
        let unsigned = try NodeSyncUnsignedOperation(
            accountID: "00112233-4455-6677-8899-aabbccddeeff", authorityEpoch: epoch,
            clientID: "11111111-2222-3333-8444-555555555555", idempotencyKey: idempotencyKey,
            issuedAt: issuedAt, logicalMailboxID: logicalMailboxID,
            nodeID: Self.nodeID, operation: variant, trustEpoch: "1"
        )
        return try NodeSyncCodec.encodeOperation(try NodeSyncOperation(unsigned: unsigned, signature: Data(repeating: 0x42, count: 64)))
    }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        if latency > .zero { try await Task.sleep(for: latency) }
        if latency > .zero { Self.requestLogger.notice("node_request \(path.split(separator: "/").prefix(4).joined(separator: "/"), privacy: .public)") }
        return try await answer(path: path, body: body)
    }

    private func answer(path: String, body: Data) async throws -> NodeHTTPResponse {
        switch path {
        case "/v1/mail/capabilities":
            return ok(try NodeSyncMailModeCodec.encodeMailCapabilities(NodeSyncMailCapabilities(
                googleImport: false, imapImport: false, mirrorCoordinates: true, multiAccount: true
            )))
        case "/v1/mail/accounts":
            let listed = try listedAccounts.map {
                try NodeSyncMailAccount(
                    assignments: try assignments($0), logicalMailboxID: $0.logicalMailboxID, primary: $0.primary,
                    providerIdentity: $0.identity, providerKind: "gmail",
                    state: $0.identity == signInRequired ? .authenticationRequired : .ready,
                    reason: $0.identity == signInRequired ? .providerAuthentication : nil
                )
            }
            let primaryState: NodeSyncMailPrimaryState = listed.contains(where: \.primary) ? .available : .unavailable
            return ok(try NodeSyncMailModeCodec.encodeMailAccountsResult(try NodeSyncMailAccountsResult(accounts: listed, primaryState: primaryState)))
        case "/v1/mail/snapshot":
            let request = try NodeSyncMailModeCodec.decodeAccountSnapshotRequest(body)
            guard let account = accounts.first(where: { $0.logicalMailboxID == request.logicalMailboxID }) else { return status(403) }
            let all = messages(account)
            let start = Int(request.after) ?? 0
            let end = min(all.count, start + Int(request.limit))
            return ok(try NodeSyncCodec.encodeSnapshotPage(try NodeSyncSnapshotPage(
                messages: Array(all[min(start, end)..<end]), nextCursor: end < all.count ? String(end) : "", revision: "1"
            )))
        case "/v1/mail/deltas":
            let request = try NodeSyncCodec.decodeDeltaRequest(body)
            // "d:<launch>:<count>"; another launch's cursor starts at this launch's first change.
            let parts = request.after.split(separator: ":")
            let start = request.after.isEmpty ? changes.count
                : parts.count == 3 && parts[1] == launchID ? Int(parts[2]) ?? 0 : 0
            let page = Array(changes.dropFirst(start).prefix(Int(request.limit)))
            return ok(try NodeSyncMailModeCodec.encodeMailDeltaPage(try NodeSyncMailDeltaPage(
                changes: request.after.isEmpty ? [] : page, nextCursor: "d:\(launchID):\(start + (request.after.isEmpty ? 0 : page.count))",
                revision: String(changes.count + 1), waitingAccounts: []
            )))
        case "/v1/mail/mirror/coordinates":
            let request = try NodeSyncMailModeCodec.decodeMirrorCoordinatesRequest(body)
            let records = try request.messageIDs.compactMap { id -> NodeSyncMirrorCoordinate? in
                if let extra = graceExtra(id), let grace = accounts.first(where: { !$0.primary }) {
                    // Each run's late message is new mail with its own UID, after every earlier one.
                    let uid = id == Self.providerHitID ? 50_000
                        : Self.conversationIDs.firstIndex(of: id).map { 60_000 + $0 } ?? (id == lateMessageID
                        ? 100_000 + Int(lateDeliveredAt.map { $0.timeIntervalSince1970 - 1_792_000_000 } ?? 0)
                        : 1_000 + (Int(id.dropFirst(Self.bulkPrefix.count)) ?? 0))
                    return try NodeSyncMirrorCoordinate(memberships: [try NodeSyncMirrorMembership(
                        flags: extra.flags, logicalMailboxID: grace.logicalMailboxID, mailboxPath: "INBOX",
                        uid: UInt32(uid), uidValidity: 1
                    )], messageID: id, rfcMessageID: "<\(id)@fixture.test>")
                }
                guard let index = accounts.firstIndex(where: { $0.messageID == id }) else { return nil }
                let account = accounts[index]
                let current = place(account)
                let extra = try (alsoIn[account.messageID] ?? []).enumerated().map { offset, path in
                    try NodeSyncMirrorMembership(
                        flags: current.flags, logicalMailboxID: account.logicalMailboxID, mailboxPath: path,
                        uid: UInt32(100 + index * 10 + offset), uidValidity: 1
                    )
                }
                return try NodeSyncMirrorCoordinate(memberships: [try NodeSyncMirrorMembership(
                    flags: current.flags, logicalMailboxID: account.logicalMailboxID, mailboxPath: current.path,
                    uid: UInt32(index + 1), uidValidity: 1
                )] + extra, messageID: id, rfcMessageID: "<\(id)@fixture.test>")
            }
            return ok(try NodeSyncMailModeCodec.encodeMirrorCoordinatesResult(try NodeSyncMirrorCoordinatesResult(records: records)))
        case "/v1/status":
            let primary = accounts.first(where: \.primary)!
            return ok(try NodeSyncCodec.encodeStatusResult(try NodeSyncStatusResult(
                revision: "1", state: "ready", version: "node-sync-v1", reachability: "reachable", syncLag: "0",
                storage: "managed", providerIdentity: primary.identity, assignments: try assignments(primary),
                backup: "not_reported", endpoint: "session-scoped", updateStatus: "current"
            )))
        case "/v1/mailboxes/assignments":
            let primary = accounts.first(where: \.primary)!
            return ok(try NodeSyncCodec.encodeMailboxAssignmentsResult(try NodeSyncMailboxAssignmentsResult(assignments: try assignments(primary))))
        case "/v1/mutations":
            let operation = try NodeSyncCodec.decodeOperation(NodeSyncCodec.decodeMutationRequest(body).canonicalOperation)
            guard let account = accounts.first(where: { $0.logicalMailboxID == operation.unsigned.logicalMailboxID }) else { return status(403) }
            if failsSend, case .send = operation.unsigned.operation {
                rejectedSend = true
                let entry = "send rejected \(account.identity)"
                await MainActor.run { NotificationCenter.default.post(name: .plainpostDebugNodeMutation, object: entry) }
                // As the Node answers a send it refuses: a definite rejection, nothing sent.
                return ok(try NodeSyncCodec.encodeMutationResult(try NodeSyncMutationResult(
                    idempotencyKey: operation.unsigned.idempotencyKey, state: "rejected"
                )))
            }
            if case let .saveDraft(draftID, _, _, _, _) = operation.unsigned.operation {
                savedDraftIDs.insert(draftID)
            }
            try apply(operation.unsigned.operation, to: account)
            let entry = "\(Self.kind(of: operation.unsigned.operation)) \(account.identity)"
            await MainActor.run { NotificationCenter.default.post(name: .plainpostDebugNodeMutation, object: entry) }
            return ok(try NodeSyncCodec.encodeMutationResult(try NodeSyncMutationResult(
                idempotencyKey: operation.unsigned.idempotencyKey, state: "applied"
            )))
        case let path where path.hasPrefix("/v1/drafts/"):
            let draftID = String(path.dropFirst("/v1/drafts/".count))
            guard savedDraftIDs.contains(draftID) else { return status(404) }
            return ok(try NodeSyncCodec.encodeDraftState(try NodeSyncDraftState(draftID: draftID, revision: "1", state: "appended")))
        case "/v1/capabilities" where providerSearch:
            return ok(try NodeSyncPlatformCodec.encodeCapabilities(try NodeSyncCapabilities(
                features: [NodeSyncCapabilities.hosted, NodeSyncCapabilities.providerSearch]
            )))
        case "/v1/search":
            let request = try NodeSyncCodec.decodeSearchRequestV2(body)
            let grace = accounts.first(where: { !$0.primary })!
            let words = request.query.lowercased().split(separator: " ")
            let hit = providerSearch && request.logicalMailboxIDs.contains(grace.logicalMailboxID)
                && !words.isEmpty && words.allSatisfy { "lighthouse tour".contains($0) }
            let messages = hit ? graceExtra(Self.providerHitID).map { [$0] } ?? [] : []
            return ok(try NodeSyncCodec.encodeSearchPageV2(try NodeSyncSearchPage(
                messages: messages, nextCursor: "", revision: "1", bodySearched: true,
                owners: messages.map { _ in grace.logicalMailboxID }
            )))
        case let path where path.hasPrefix("/v1/messages/"):
            guard let messageID = Self.decodeMessageToken(String(path.dropFirst("/v1/messages/".count))),
                  let account = accounts.first(where: { $0.messageID == messageID }) else { return status(404) }
            return ok(try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: message(account))))
        case let path where path.hasPrefix("/v1/mail/messages/"):
            // Scoped read: like the Node, a message of another account is
            // not found through this account's logical mailbox.
            let segments = path.dropFirst("/v1/mail/messages/".count).split(separator: "/", omittingEmptySubsequences: false)
            guard segments.count == 2,
                  let scope = try? NodeSyncCodec.decodeLogicalMailboxID(String(segments[0])),
                  let messageID = Self.decodeMessageToken(String(segments[1])) else { return status(404) }
            if let extra = graceExtra(messageID), accounts.contains(where: { !$0.primary && $0.logicalMailboxID == scope }) {
                return ok(try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: extra)))
            }
            guard let account = accounts.first(where: { $0.logicalMailboxID == scope && $0.messageID == messageID }) else { return status(404) }
            return ok(try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: message(account))))
        default:
            return status(404)
        }
    }

    private func place(_ account: Account) -> (path: String, flags: [String]) {
        placement[account.messageID] ?? ("INBOX", [])
    }

    /// UI tests: files the fixture message `messageID` in `path`, as the real Node's snooze
    /// move would, and publishes the change so the phone's mirror follows it. On Gmail a
    /// message out of the Inbox is still in All Mail, so the account shows its `/` delimiter.
    func placeForTest(messageID: String, path: String) throws {
        for account in accounts where account.messageID == messageID {
            placement[account.messageID] = (path: path, flags: place(account).flags)
            alsoIn[account.messageID] = ["[Gmail]/All Mail"]
            changes.append(try NodeSyncChange(
                kind: "upsert", logicalMailboxID: account.logicalMailboxID,
                messageID: account.messageID, threadID: "thread-\(account.messageID)"
            ))
        }
    }

    /// A read, archive or delete changes the message as the Node would, and publishes it.
    private func apply(_ operation: NodeSyncOperationVariant, to account: Account) throws {
        var current = place(account)
        switch operation {
        case let .setRead(_, read):
            current.flags = (read ? ["seen"] : []) + current.flags.filter { $0 == "flagged" }
        case .archive:
            current.path = "Archive"
        case .delete:
            current.path = "Trash"
        case let .setFlagged(_, flagged):
            current.flags = flagged ? Array(Set(current.flags + ["flagged"])).sorted() : current.flags.filter { $0 != "flagged" }
        case let .move(_, path):
            current.path = path
        default:
            return
        }
        placement[account.messageID] = current
        changes.append(try NodeSyncChange(
            kind: "upsert", logicalMailboxID: account.logicalMailboxID,
            messageID: account.messageID, threadID: "thread-\(account.messageID)"
        ))
    }

    private static func decodeMessageToken(_ token: String) -> String? {
        var base64 = token.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        base64 += String(repeating: "=", count: (4 - base64.count % 4) % 4)
        return Data(base64Encoded: base64).flatMap { String(data: $0, encoding: .utf8) }
    }

    private static func kind(of operation: NodeSyncOperationVariant) -> String {
        switch operation {
        case .saveDraft, .saveDraftReference: "saveDraft"
        case .deleteDraft: "deleteDraft"
        case .send: "send"
        case .setLabels: "setLabels"
        case let .setRead(_, read): read ? "markRead" : "markUnread"
        case .archive: "archive"
        case .delete: "delete"
        case let .setFlagged(_, flagged): flagged ? "flag" : "unflag"
        case .move: "move"
        case .scheduleJob: "scheduleJob"
        case .updateScheduledJob: "updateScheduledJob"
        case .cancelScheduledJob: "cancelScheduledJob"
        }
    }

    private func assignments(_ account: Account) throws -> [NodeSyncDiscoveredMailbox] {
        try account.mailboxes.map {
            try NodeSyncDiscoveredMailbox(
                displayName: $0.displayName, logicalMailboxID: account.logicalMailboxID,
                mailboxHandle: $0.handle, role: $0.role, authorityEpoch: "1"
            )
        }
    }

    private func message(_ account: Account) -> NodeSyncMessage {
        NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: Self.conversationKey(account.messageID), flags: place(account).flags,
            from: [NodeSyncAddress(displayName: "Plainpost fixture", mailbox: "fixture@example.test")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: account.messageID,
            inReplyTo: [], labels: ["inbox"], receivedAt: "2026-09-14T10:00:00Z", references: [],
            replyTo: [], sentAt: "2026-09-14T10:00:00Z", subject: account.subject,
            textBody: NodeSyncBody(state: .complete, value: "Fixture message for \(account.identity)."),
            threadID: "thread-\(account.messageID)",
            to: [NodeSyncAddress(displayName: "", mailbox: account.identity)]
        )
    }

    private func ok(_ body: Data) -> NodeHTTPResponse {
        NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body)
    }

    private func status(_ code: Int) -> NodeHTTPResponse {
        NodeHTTPResponse(statusCode: code, url: url, headers: [:], body: Data())
    }
}

private final class DebugAuthorityEpochs: @unchecked Sendable {
    private let lock = NSLock()
    private var epochs: [LogicalMailboxID: String] = [:]

    /// Monotonic, like `NodeSessionTransport`.
    func set(_ epoch: String, for logicalMailboxID: LogicalMailboxID) {
        lock.lock(); defer { lock.unlock() }
        if let installed = epochs[logicalMailboxID].flatMap(UInt64.init), let incoming = UInt64(epoch), installed >= incoming { return }
        epochs[logicalMailboxID] = epoch
    }

    func epoch(for logicalMailboxID: LogicalMailboxID) -> String? {
        lock.lock(); defer { lock.unlock() }
        return epochs[logicalMailboxID]
    }
}

/// Exposes the last mutation the fixture Node accepted, as "<kind> <account>", to UI tests.
/// It is read through accessibility only and draws nothing, so it never covers the bottom bar
/// or shows in a screenshot.
struct DebugNodeMutationLog: ViewModifier {
    let isEnabled: Bool
    @State private var last: String?

    func body(content: Content) -> some View {
        content
            .overlay(alignment: .topLeading) {
                if isEnabled, let last {
                    Text(last)
                        .font(.caption2)
                        .foregroundStyle(.clear)
                        .frame(width: 1, height: 1)
                        .allowsHitTesting(false)
                        .accessibilityIdentifier("debug.node-mutation.last")
                }
            }
            .onReceive(NotificationCenter.default.publisher(for: .plainpostDebugNodeMutation)) { notification in
                guard isEnabled, let entry = notification.object as? String else { return }
                last = entry
            }
    }
}

/// UI acceptance (`PLAINPOST_UI_TEST_STORE_COUNTS`): the store's message rows and mail actions, at launch
/// and now, for a test that must prove it changed nothing.
struct DebugStoreCounts: ViewModifier {
    let runtime: PlainpostAppRuntime?
    @State private var first: SQLiteMailStore.UIAcceptanceRowCounts?
    @State private var now: SQLiteMailStore.UIAcceptanceRowCounts?
    private var isEnabled: Bool { ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_STORE_COUNTS"] == "1" }

    func body(content: Content) -> some View {
        content
            .overlay(alignment: .topTrailing) {
                if isEnabled, let first, let now {
                    Text("messages=\(first.messages)/\(now.messages) actions=\(first.actions)/\(now.actions)")
                        .font(.caption2)
                        .foregroundStyle(.clear)
                        .frame(width: 1, height: 1)
                        .allowsHitTesting(false)
                        .accessibilityIdentifier("debug.store.counts")
                }
            }
            .task(id: runtime.map(ObjectIdentifier.init)) {
                guard isEnabled, let runtime else { return }
                while !Task.isCancelled {
                    if let counts = try? runtime.store.uiAcceptanceRowCounts() {
                        if first == nil { first = counts }
                        now = counts
                    }
                    try? await Task.sleep(for: .milliseconds(500))
                }
            }
    }
}

/// Removes every debug UI-acceptance fixture database left by a previous launch, before this
/// launch seeds its own. Each of the fixtures below (and the local-mail acceptance flow) seeds
/// a fresh, UUID-named directory under Application Support on every debug launch and never
/// removes it, so a simulator used for UI tests collects one directory per launch. Ledger Task 8.
enum DebugUIAcceptanceFixtures {
    private static let directoryPrefixes = [
        "Plainpost-approval-acceptance-",
        "Plainpost-search-acceptance-",
        "Plainpost-realistic-acceptance-",
        "Plainpost-ask-mail-acceptance-",
        "Plainpost-local-acceptance-",
        "Plainpost-mailbox-acceptance-",
    ]

    static func removeStale() {
        guard let root = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first,
              let entries = try? FileManager.default.contentsOfDirectory(at: root, includingPropertiesForKeys: nil)
        else { return }
        for entry in entries where directoryPrefixes.contains(where: { entry.lastPathComponent.hasPrefix($0) }) {
            try? FileManager.default.removeItem(at: entry)
        }
    }
}

/// The UI fixtures seed as the app runs (P5-r0b): the phone's writer core opens first, beside the fixture's
/// database, so the seed's store attaches the core's file (a DEBUG seeding attach while the app seeds:
/// `CoreStoreSeeding.debugApp`) and reads the moved tables through that core (`IOSCoreMailEngine.installReader`),
/// as every later store does. The app's own open after the seed gets the same core.
enum DebugFixtureCore {
    static func open(databaseURL: URL) throws {
        if let notice = MobileLocalMailLaunchModel.startWriterCore(databaseURL: databaseURL) { throw notice }
    }
}

/// Seeds a pending agent request in the isolated UI acceptance database.
/// The test only reads this request; the fixture never invokes delivery.
@MainActor
enum DebugApprovalQueueFixture {
    static func seed(databaseURL: URL) throws {
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        try DebugFixtureCore.open(databaseURL: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        if !(try store.approvalQueueRequests).isEmpty { return }
        let agent = Actor(
            id: "fixture-agent", kind: .mcpAgent, displayName: "Fixture Agent",
            permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true)
        )
        let draft = try store.createDraft(
            Draft(
                id: DraftID("draft_ui_approval"),
                // The fixture Node's primary account, as the phone adds it from the Node.
                accountID: AccountID.stableAccountID(email: EmailAddress("ada@example.test"), scope: .personal),
                from: EmailAddress("ada@example.test"),
                to: [EmailAddress("reviewer@example.test")], cc: [], bcc: [],
                subject: "Review the quarterly plan",
                bodyPlain: "Please review the attached quarterly plan.",
                createdBy: agent.id, aiGenerated: false, sourceThreadID: nil,
                attachments: [DraftAttachment(
                    id: "quarterly-plan", filename: "Quarterly plan.txt",
                    mimeType: "text/plain", data: Data("Fixture attachment".utf8)
                )]
            ),
            actor: agent
        )
        _ = try store.requestSend(draftID: draft.id, actor: agent, reason: "Review before sending")
    }
}

enum DebugLocalSearchFixture {
    static func seed(databaseURL: URL) throws {
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        try DebugFixtureCore.open(databaseURL: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let account = Account(
            id: AccountID("post-search-fixture"), displayName: "Search Fixture",
            email: EmailAddress("reader@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("post-search-inbox"), accountID: account.id,
                           name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        _ = try store.commitIncomingMessage(
            MessageSummary(
                id: MessageID("post-search-message"), threadID: nil,
                from: EmailAddress("notifications@post.example.test"),
                fromDisplayName: "Post CH Ltd", subject: "Parcel update",
                preview: "Your parcel is on its way", smartCategory: .personal
            ),
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
            ),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1,
            uid: 1, notificationEligible: false
        )
    }
}

/// A Direct account with four unread messages, for the Ask Mail clean-up
/// acceptance ("Group my unread emails"). Smart Inbox may reclassify the
/// seeded categories at launch (on the iPhone Air simulator 3 of 4 stay
/// automated); the acceptance relies only on the Automated block existing.
enum DebugAskMailFixture {
    static func seed(databaseURL: URL) throws {
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        try DebugFixtureCore.open(databaseURL: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let account = Account(
            id: AccountID("ask-mail-fixture"), displayName: "Ask Mail Fixture",
            email: EmailAddress("reader@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("ask-mail-inbox"), accountID: account.id,
                           name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        let messages: [(String, String, String, SmartCategory)] = [
            ("digest@news.example.test", "Weekly Digest", "This week in design", .newsletter),
            ("letters@news.example.test", "Morning Letter", "Five stories for today", .newsletter),
            ("alerts@service.example.test", "Service Alerts", "Your backup finished", .notification),
            ("ada@example.test", "Ada Lovelace", "Lunch on Friday?", .personal),
        ]
        for (index, message) in messages.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID("ask-mail-message-\(index)"), threadID: nil,
                    from: EmailAddress(message.0), fromDisplayName: message.1,
                    subject: message.2, preview: message.2, smartCategory: message.3
                ),
                metadata: IncomingMessageSearchMetadata(
                    to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
                ),
                accountID: account.id, mailboxPath: "INBOX", uidValidity: 1,
                uid: index + 1, notificationEligible: false
            )
        }
    }
}

/// A realistic Direct-mail corpus for the iPhone UI suite, ported from the 2026-09-28 QA
/// audit's seed script: a three-message thread, people, newsletters, receipts, notifications,
/// an invitation, a raw-header sender, a long and an empty subject, and Sent, Archive and
/// Trash folders. The account has no server; its mail is already in the store.
enum DebugRealisticMailFixture {
    static let accountID = AccountID("realistic-fixture")

    private struct Seed {
        let id: String
        let from: String
        let name: String?
        let subject: String
        let body: String
        let category: SmartCategory
        let hoursAgo: Double
        var isSeen = false
        var mailbox = "INBOX"
        var thread: String?
    }

    private static let seeds: [Seed] = [
        Seed(id: "plan-1", from: "maria.chen@northwind.example", name: "Maria Chen", subject: "Quarterly planning — draft agenda",
             body: "Hi,\n\nAttached is the draft agenda for Thursday. Could you look at section 3 (hiring) and tell me if the numbers look right?\n\nThanks,\nMaria",
             category: .personal, hoursAgo: 50, isSeen: true, thread: "plan"),
        Seed(id: "plan-2", from: "reader@example.test", name: "Reader", subject: "Re: Quarterly planning — draft agenda",
             body: "Looks good overall. Section 3 is missing the two contractor roles.\n\n> Could you look at section 3",
             category: .personal, hoursAgo: 48, isSeen: true, mailbox: "Sent", thread: "plan"),
        Seed(id: "plan-3", from: "maria.chen@northwind.example", name: "Maria Chen", subject: "Re: Quarterly planning — draft agenda",
             body: "Good catch — updated. See you Thursday at 10:00 in the Harbour room.\n\nMaria",
             category: .personal, hoursAgo: 3, thread: "plan"),
        Seed(id: "dinner", from: "tom@okafor.example", name: "Tom Okafor", subject: "Dinner on Saturday?",
             body: "Hey! Are you free Saturday evening? Thinking of the new Georgian place on Main St. 7pm?\n\nTom",
             category: .personal, hoursAgo: 5),
        Seed(id: "appointment", from: "elena.rossi@clinic.example", name: "Dr. Elena Rossi", subject: "Your appointment is confirmed",
             body: "Dear Reader,\n\nYour appointment on Tuesday 6 October at 09:30 is confirmed. Please arrive 10 minutes early.\n\nKind regards,\nDr. Rossi",
             category: .personal, hoursAgo: 20),
        Seed(id: "boiler", from: "peter.novak@lettings.example", name: "Landlord — Peter Novak", subject: "Boiler service next week",
             body: "Hello,\n\nThe engineer will come on Wednesday between 8 and 12 to service the boiler. Please make sure someone is home.\n\nPeter",
             category: .personal, hoursAgo: 30, isSeen: true),
        Seed(id: "brief", from: "brief@news.example", name: "The Morning Brief", subject: "Tuesday: markets rally, a new comet, and what to cook tonight",
             body: "Markets rallied on Tuesday. A new comet is visible after dusk.", category: .newsletter, hoursAgo: 8),
        Seed(id: "producthunt", from: "hello@producthunt.example", name: "Product Hunt Daily", subject: "Top 5 launches today",
             body: "Five launches worth a look today.", category: .newsletter, hoursAgo: 12),
        Seed(id: "figma", from: "no-reply@figma.example", name: "Figma", subject: "What’s new in Figma this month",
             body: "New features for teams this month.", category: .newsletter, hoursAgo: 40, isSeen: true),
        Seed(id: "order", from: "auto-confirm@amazon.example", name: "Amazon.example", subject: "Your order #114-2231 has shipped",
             body: "Your package with 2 items is on the way. Arriving Thursday.", category: .receipt, hoursAgo: 15),
        Seed(id: "uber", from: "receipts@uber.example", name: "Uber Receipts", subject: "Your Thursday evening trip with Uber",
             body: "Total: CHF 23.40\nThanks for riding.", category: .receipt, hoursAgo: 44, isSeen: true),
        Seed(id: "parcel", from: "noreply@post.example", name: "Swiss Post", subject: "Parcel update: out for delivery",
             body: "Your parcel 99.00.123456.7890 is out for delivery today.", category: .notification, hoursAgo: 2),
        Seed(id: "github", from: "notifications@github.example", name: "GitHub", subject: "[plainpost/app] Fix compact navigation (#412)",
             body: "@olhapi requested your review on this pull request.", category: .notification, hoursAgo: 1),
        Seed(id: "invite", from: "calendar-notification@google.example", name: "Google Calendar", subject: "Invitation: Design review @ Fri 2 Oct 14:00",
             body: "You have been invited to Design review.", category: .invitation, hoursAgo: 26),
        Seed(id: "bank", from: "alerts@bank.example", name: "Bank of Example", subject: "Security alert: new sign-in",
             body: "We noticed a new sign-in to your account from Safari on macOS.", category: .security, hoursAgo: 4),
        Seed(id: "vercel", from: "Vercel <notifications@vercel.example>", name: nil, subject: "Deployment ready",
             body: "Your deployment is ready.", category: .notification, hoursAgo: 7),
        Seed(id: "long", from: "someone.with.a.really.long.address@subdomain.long-domain.example",
             name: "Very Long Sender Name That Keeps Going And Going",
             subject: "This is an extremely long subject line that should be truncated gracefully in the list view without breaking the layout of the row",
             body: String(repeating: "Paragraph. ", count: 80), category: .unknown, hoursAgo: 36, isSeen: true),
        Seed(id: "nosubject", from: "anon@example.test", name: "Anonymous", subject: "",
             body: "A message with no subject.", category: .personal, hoursAgo: 110, isSeen: true),
        Seed(id: "promo-0", from: "deals0@shop0.example", name: "Promo 0", subject: "🔥 20% off everything this weekend only",
             body: "Sale! Don’t miss out.", category: .newsletter, hoursAgo: 120, isSeen: true),
        Seed(id: "promo-1", from: "deals1@shop1.example", name: "Promo 1", subject: "🔥 25% off everything this weekend only",
             body: "Sale! Don’t miss out.", category: .newsletter, hoursAgo: 127, isSeen: true),
        Seed(id: "promo-2", from: "deals2@shop2.example", name: "Promo 2", subject: "🔥 30% off everything this weekend only",
             body: "Sale! Don’t miss out.", category: .newsletter, hoursAgo: 134, isSeen: true),
        Seed(id: "archived", from: "no-reply@figma.example", name: "Figma", subject: "Your weekly Figma digest",
             body: "This week in Figma.", category: .newsletter, hoursAgo: 200, isSeen: true, mailbox: "Archive"),
        Seed(id: "trashed", from: "deals9@shop9.example", name: "Promo 9", subject: "Last chance: 50% off",
             body: "Last chance.", category: .newsletter, hoursAgo: 300, isSeen: true, mailbox: "Trash"),
    ]

    /// A sign-in code mail, for the verification-code banner acceptance.
    private static let verificationCodeSeed = Seed(
        id: "code", from: "noreply@github.example", name: "GitHub", subject: "[GitHub] Please verify your device",
        body: "Hey Reader!\n\nA sign in attempt requires further verification because we did not recognize your device. "
            + "To complete the sign in, enter the verification code on the unrecognized device.\n\n"
            + "Verification code: 482913\n\nIf you did not attempt to sign in to your account, your password may be compromised.",
        category: .security, hoursAgo: 0.5
    )

    /// A second Direct account, for the Settings account-switch acceptance.
    static let secondAccountID = AccountID("realistic-fixture-work")

    /// The clock the fixture dates its mail by: now, or `PLAINPOST_UI_TEST_FIXTURE_NOW` — `noon` (today at 12:00, so
    /// "Today" holds the same rows at any hour a test runs) or an ISO 8601 time (to try a test at a given hour).
    static func fixtureNow(_ environment: [String: String], now: Date = Date(), calendar: Calendar = .current) -> Date {
        switch environment["PLAINPOST_UI_TEST_FIXTURE_NOW"] {
        case "noon": calendar.date(bySettingHour: 12, minute: 0, second: 0, of: now) ?? now
        case let value?: ISO8601DateFormatter().date(from: value) ?? now
        case nil: now
        }
    }

    static func seed(
        databaseURL: URL, now: Date = Date(), secondAccount: Bool = false, verificationCodeMail: Bool = false
    ) throws {
        try IOSLocalDatabaseProtection.prepare(url: databaseURL)
        try DebugFixtureCore.open(databaseURL: databaseURL)
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        if secondAccount { try seedSecondAccount(store, now: now) }
        // The hand checks' key takes effect on a launch over a fixture an earlier launch seeded too (the same
        // directory), not only on a fresh one: the corpus goes in once.
        guard !store.accounts.contains(where: { $0.id == accountID }) else {
            if DebugHandCheckCorpus.isRequested(), let existing = store.accounts.first(where: { $0.id == accountID }) {
                try IOSCoreMailEngine.seedingThroughWriter {
                    try DebugHandCheckCorpus.seedIfNeeded(store: store, account: existing, now: now)
                }
            }
            return
        }
        // UI acceptance: a sender already muted, for the Muted view's senders.
        if let muted = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_MUTED_SENDER"] {
            // A rule is the core's definition (P6-u3): written through the writer core, not into the app DB.
            try IOSCoreMailEngine.seedingThroughWriter {
                try store.saveMailRule(CoreMailRulePolicy(store: store).muteRule(for: .sender(address: muted), now: now))
            }
        }
        let account = Account(
            id: accountID, displayName: "Reader", email: EmailAddress("reader@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("realistic-inbox"), accountID: accountID, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: accountID, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("realistic-sent"), accountID: accountID, name: "Sent", path: "Sent", specialUse: "\\Sent"),
            Mailbox(id: MailboxID("realistic-archive"), accountID: accountID, name: "Archive", path: "Archive", specialUse: "\\Archive"),
            Mailbox(id: MailboxID("realistic-trash"), accountID: accountID, name: "Trash", path: "Trash", specialUse: "\\Trash"),
            Mailbox(id: MailboxID("realistic-drafts"), accountID: accountID, name: "Drafts", path: "Drafts", specialUse: "\\Drafts"),
        ])
        try store.cacheThread(MailThread(
            id: ThreadID("realistic-thread-plan"), accountID: accountID, subjectNormalized: "quarterly planning — draft agenda",
            participantEmails: [EmailAddress("maria.chen@northwind.example"), account.email]
        ))
        for (index, seed) in (seeds + (verificationCodeMail ? [verificationCodeSeed] : [])).enumerated() {
            // Old enough for Get Me To Zero to have something to offer.
            let ageFactor: Double = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_OLD_MAIL"] == "1" ? 20 : 1
            let recipient = EmailAddress(seed.mailbox == "Sent" ? "maria.chen@northwind.example" : "reader@example.test")
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID("realistic-\(seed.id)"),
                    threadID: seed.thread.map { ThreadID("realistic-thread-\($0)") },
                    from: EmailAddress(seed.from), fromDisplayName: seed.name,
                    subject: seed.subject, preview: seed.body, smartCategory: seed.category,
                    labels: [], isSeen: seed.isSeen, mailboxPath: seed.mailbox, isDeleted: false,
                    body: seed.body, sentAt: now.addingTimeInterval(-seed.hoursAgo * 3600 * ageFactor),
                    rfcMessageID: "<\(seed.id)@fixture.example>", to: [recipient]
                ).withListUnsubscribe(seed.category == .newsletter
                    ? ListUnsubscribe(httpsURL: URL(string: "https://news.example/unsubscribe"), mailto: nil, oneClick: false) : nil),
                metadata: IncomingMessageSearchMetadata(to: [recipient], cc: [], bcc: [], attachments: [], messageIdentifiers: ["<\(seed.id)@fixture.example>"]),
                accountID: accountID, mailboxPath: seed.mailbox, uidValidity: 1,
                uid: index + 1, notificationEligible: false
            )
        }
        let environment = ProcessInfo.processInfo.environment
        if environment["PLAINPOST_UI_TEST_PEOPLE_MAIL"] == "1" { try seedPeopleMail(store, now: now) }
        if environment["PLAINPOST_UI_TEST_SIGNATURES"] == "1" { try seedSignatures(store, address: account.email.rawValue, now: now) }
        if environment["PLAINPOST_UI_TEST_AUTO_DRAFT"] == "1" { try seedAutoDraft(store, now: now) }
        if environment["PLAINPOST_UI_TEST_GMAIL_ACCOUNT"] == "1" { try seedGmailAccount(store, now: now) }
        // A count of extra old messages; `PLAINPOST_UI_TEST_OLD_MAIL=1` ages the seeds instead.
        if let count = environment["PLAINPOST_UI_TEST_OLD_MAIL_COUNT"].flatMap(Int.init) {
            try seedOldMail(store, count: count, recipient: account.email, now: now)
        }
        // The cutover's hand checks (`PLAINPOST_SEEDED_HAND_CHECKS=1`): the Mac's seeded store seeds the same corpus.
        if DebugHandCheckCorpus.isRequested(environment) {
            try IOSCoreMailEngine.seedingThroughWriter {
                try DebugHandCheckCorpus.seedIfNeeded(store: store, account: account, now: now)
            }
        }
        // Scroll past the window (`PLAINPOST_UI_TEST_OLDER_MAIL=work`, with the second account): the core takes the
        // second account for a windowed one (a Sync Node account) whose mail from before a day ago is still on its
        // server, so All Inboxes ends at that edge with the older-mail footer. The made-up Node it names never
        // answers: a load shows "Couldn't load older mail".
        if environment["PLAINPOST_UI_TEST_OLDER_MAIL"] == "work", secondAccount {
            guard let core = PlainpostCoreRuntime.current else {
                throw PlainpostError.validationFailed("The UI fixture's writer core is not running.")
            }
            _ = try core.call(.debugSeedMailbox(.init(messages: [], olderMail: [
                .init(accountID: secondAccountID.rawValue, cut: now.addingTimeInterval(-24 * 60 * 60).timeIntervalSince1970)
            ])))
        }
    }

    /// The conversation header's People list (`PLAINPOST_UI_TEST_PEOPLE_MAIL=1`): the newest message, from a
    /// sender with a long address, to the reader and two others, a long Cc address and a Reply-To elsewhere.
    static let peopleMailSubject = "Black Friday and a fresh Three.js course"

    private static func seedPeopleMail(_ store: SQLiteMailStore, now: Date) throws {
        let to = [EmailAddress("reader@example.test"), EmailAddress("maria.chen@northwind.example"), EmailAddress("tom@okafor.example")]
        let cc = [EmailAddress("very.long.mailbox.name.for.wrapping@studio-north-wind-collective.example")]
        let body = "Hi there,\n\nBlack Friday is here: the whole Three.js Journey course is half price until Monday, and the new chapter on shaders is out.\n\nBruno"
        _ = try store.commitIncomingMessage(
            MessageSummary(
                id: MessageID("realistic-people"), threadID: nil,
                from: EmailAddress("contact@threejs-journey.com"), fromDisplayName: "Three.js Journey",
                subject: peopleMailSubject, preview: body, smartCategory: .personal,
                labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false,
                body: body, sentAt: now.addingTimeInterval(-600), rfcMessageID: "<people@fixture.example>",
                replyTo: EmailAddress("bruno.simon@threejs-journey.com"), to: to, cc: cc
            ),
            metadata: IncomingMessageSearchMetadata(to: to, cc: cc, bcc: [], attachments: [], messageIdentifiers: ["<people@fixture.example>"]),
            accountID: accountID, mailboxPath: "INBOX", uidValidity: 1,
            uid: 900, notificationEligible: false
        )
    }

    /// A Gmail account with one new Inbox message, newer than the rest: Gmail's primary removal is
    /// Done, not Trash.
    static let gmailAccountID = AccountID("realistic-fixture-gmail")

    private static func seedGmailAccount(_ store: SQLiteMailStore, now: Date) throws {
        guard !store.accounts.contains(where: { $0.id == gmailAccountID }) else { return }
        let account = Account(
            id: gmailAccountID, displayName: "Reader", email: EmailAddress("reader.fixture@gmail.com"),
            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com"
        )
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("realistic-gmail-inbox"), accountID: gmailAccountID, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: gmailAccountID, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("realistic-gmail-trash"), accountID: gmailAccountID, name: "Trash", path: "[Gmail]/Trash", specialUse: "\\Trash"),
            Mailbox(id: MailboxID("realistic-gmail-all"), accountID: gmailAccountID, name: "All Mail", path: "[Gmail]/All Mail", specialUse: "\\All"),
        ])
        _ = try store.commitIncomingMessage(
            MessageSummary(
                id: MessageID("realistic-gmail-note"), threadID: nil,
                from: EmailAddress("friend@example.test"), fromDisplayName: "Gmail Friend",
                subject: "Gmail fixture note", preview: "Sent to the Gmail account.",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false,
                body: "Sent to the Gmail account.", sentAt: now.addingTimeInterval(-600), to: [account.email]
            ),
            metadata: IncomingMessageSearchMetadata(to: [account.email], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: gmailAccountID, mailboxPath: "INBOX", uidValidity: 1,
            uid: 1, notificationEligible: false
        )
    }

    /// Read Inbox mail from ten days ago and older, each its own conversation: what Get Me To
    /// Zero clears.
    private static func seedOldMail(_ store: SQLiteMailStore, count: Int, recipient: EmailAddress, now: Date) throws {
        for index in 0..<count {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID("realistic-old-\(index)"), threadID: nil,
                    from: EmailAddress("old\(index)@example.test"), fromDisplayName: "Old Sender \(index)",
                    subject: "Old message \(index)", preview: "From a while ago.",
                    smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
                    body: "From a while ago.", sentAt: now.addingTimeInterval(-Double(10 + index) * 86_400), to: [recipient]
                ),
                metadata: IncomingMessageSearchMetadata(to: [recipient], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: accountID, mailboxPath: "INBOX", uidValidity: 1,
                uid: 20_000 + index, notificationEligible: false
            )
        }
    }

    /// Two signatures, Work the default for new mail.
    private static func seedSignatures(_ store: SQLiteMailStore, address: String, now: Date) throws {
        try store.saveMailSignature(MailSignature.validated(
            id: "fixture-work", name: "Work", bodyMarkdown: "Reader\nNorthwind Planning", updatedAt: now
        ))
        try store.saveMailSignature(MailSignature.validated(
            id: "fixture-personal", name: "Personal", bodyMarkdown: "R.", updatedAt: now
        ))
        try store.setSignatureDefaults(accountAddress: address, newMail: "fixture-work", reply: nil, now: now)
    }

    /// Maria's latest message has an Auto Draft with two replies.
    private static func seedAutoDraft(_ store: SQLiteMailStore, now: Date) throws {
        try store.saveAutoDraft(AutoDraft(
            messageID: MessageID("realistic-plan-3"), accountID: accountID, threadKey: "realistic-thread-plan",
            replies: [
                AutoDraftReply(label: "Confirm", body: "Thanks Maria, Thursday at 10:00 in the Harbour room works. See you then."),
                AutoDraftReply(label: "Can't make it", body: "Sorry, I can't make Thursday. Could we move it to Friday morning?"),
            ],
            providerID: "foundation", modelID: "", createdAt: now
        ))
    }

    /// UI acceptance: this many recent extra messages in the first account, more than a page.
    private static var busyPrimaryMessages: Int {
        ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_BUSY_PRIMARY_MESSAGES"].flatMap(Int.init) ?? 0
    }

    private static func seedBusyPrimary(_ store: SQLiteMailStore, recipient: EmailAddress, now: Date) throws {
        for index in 0..<busyPrimaryMessages {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID("realistic-busy-\(index)"), threadID: nil,
                    from: EmailAddress("busy\(index)@example.test"), fromDisplayName: "Busy \(index)",
                    subject: "Busy message \(index)", preview: "One of many.",
                    smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
                    body: "One of many.", sentAt: now.addingTimeInterval(-Double(index) * 60), to: [recipient]
                ),
                metadata: IncomingMessageSearchMetadata(to: [recipient], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: accountID, mailboxPath: "INBOX", uidValidity: 1,
                uid: 10_000 + index, notificationEligible: false
            )
        }
    }

    private static func seedSecondAccount(_ store: SQLiteMailStore, now: Date) throws {
        guard !store.accounts.contains(where: { $0.id == secondAccountID }) else { return }
        let account = Account(
            id: secondAccountID, displayName: "Work", email: EmailAddress("work@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("realistic-work-inbox"), accountID: secondAccountID,
                           name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(
                accountID: secondAccountID, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        let recipient = account.email
        try seedBusyPrimary(store, recipient: recipient, now: now)
        _ = try store.commitIncomingMessage(
            MessageSummary(
                id: MessageID("realistic-work-welcome"), threadID: nil,
                from: EmailAddress("it@work.example"), fromDisplayName: "Work IT",
                subject: "Welcome to the work account", preview: "Your work mailbox is ready.",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false,
                // With another account's mail filling the first pages, this is far older than any of it.
                body: "Your work mailbox is ready.", sentAt: now.addingTimeInterval(busyPrimaryMessages > 0 ? -7_200_000 : -3600), to: [recipient]
            ),
            metadata: IncomingMessageSearchMetadata(to: [recipient], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: secondAccountID, mailboxPath: "INBOX", uidValidity: 1,
            uid: 1, notificationEligible: false
        )
    }
}
#endif

#if DEBUG
/// Open-speed measurement: a push tap for `PLAINPOST_PERF_TAP_NODE_MESSAGE`, delivered the way
/// `userNotificationCenter(_:didReceive:)` delivers one. The fixture Node first receives its
/// held message, as new mail reaches the Node just before its push. `PLAINPOST_PERF_TAP_ON`:
/// `launch` taps as the app launches (a tap that launched it); `resume` taps when the app
/// next returns to the foreground (a tap on an alert while it was in the background).
@MainActor
enum DebugPerfNotificationTap {
    private static var observer: NSObjectProtocol?

    static func schedule() {
        let environment = ProcessInfo.processInfo.environment
        guard let messageID = environment["PLAINPOST_PERF_TAP_NODE_MESSAGE"] else { return }
        if environment["PLAINPOST_PERF_TAP_ON"] == "resume" {
            var activations = 0
            observer = NotificationCenter.default.addObserver(
                forName: UIApplication.didBecomeActiveNotification, object: nil, queue: .main
            ) { _ in
                MainActor.assumeIsolated {
                    activations += 1
                    if activations == 2 { tap(messageID) }
                }
            }
        } else {
            tap(messageID)
        }
    }

    private static func tap(_ messageID: String) {
        Task { @MainActor in
            try? await DebugNodeScheduling.nodeSender?.deliverLateMessage()
            notificationOpenLogger.error("notification_tapped state=\(UIApplication.shared.applicationState.rawValue, privacy: .public) perf=1")
            // grace's mailbox, as the push envelope names it.
            var request = MobileNotificationOpenRequest(
                token: NotificationOpaqueIdentities.messageToken(for: messageID),
                logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 2, count: 32))
            )
            request.preview = MobileNotificationPreview(
                title: "Grace Hopper", body: "Compiler review (new) — The compiler review is attached below.", date: Date()
            )
            MobileNotificationTaps.pending = request
            NotificationCenter.default.post(name: .plainpostNotificationTapped, object: request)
        }
    }
}
#endif
