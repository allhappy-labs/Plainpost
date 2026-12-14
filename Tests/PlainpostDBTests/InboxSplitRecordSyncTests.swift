import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
import PlainpostCoreTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes

/// Splits and sender overrides are the core's definitions (P6-u3): every save queues its record for the Sync Node in
/// the core's outbox (`DefinitionWrite`); the core's sync pulls the Node's (P6-u1, Go tests). Label definitions
/// (`mail_label.v1`) stay Swift's, through the Sync Node's user records: last write wins by arrival.
final class InboxSplitRecordSyncTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let splitKind = InboxSplitRecordV1.kind
    private let senderKind = SenderSplitRecordV1.kind
    private let labelKind = MailLabelRecordV1.kind

    // MARK: - Local changes

    func testSaveQueuesOneChangePerRecord() throws {
        let store = try makeStore()
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: splitKind).count, 0, "the imported defaults aren't edits")

        var split = try XCTUnwrap(try store.inboxSplits().first { $0.id.rawValue == "newsletters" })
        split.title = "News"
        try store.saveInboxSplit(split)
        split.title = "Reading"
        try store.saveInboxSplit(split)
        try store.moveInboxSplit(id: split.id, toIndex: 0, now: now)
        try store.deleteInboxSplit(id: InboxSplitID("updates"))
        try store.setSenderSplitOverride(address: "anna@x.com", target: .important, now: now)
        try store.setSenderSplitOverride(address: "Anna@X.com", target: .split(split.id), now: now)
        try store.saveMailLabel(try label("work", "Work"))

        let splits = try store.coreUserRecordOutbox(kind: splitKind)
        XCTAssertEqual(splits.map(\.recordID), ["newsletters", "updates"])
        let newsletters = try InboxSplitRecordV1.decode(try XCTUnwrap(splits[0].payload))
        XCTAssertEqual(newsletters.title, "Reading")
        XCTAssertLessThan(newsletters.position, 1, "moved first")
        XCTAssertNil(splits[1].payload, "a delete is a tombstone")

        let senders = try store.coreUserRecordOutbox(kind: senderKind)
        XCTAssertEqual(senders.map(\.recordID), [SenderSplitOverride.recordID(address: "anna@x.com")])
        XCTAssertEqual(try SenderSplitRecordV1.decode(try XCTUnwrap(senders[0].payload)).target, .split(split.id))

        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind).map(\.recordID), ["work"])
        XCTAssertEqual(try store.userRecordPendingChanges(kind: splitKind), [], "the app DB's outbox is the import's")
    }

    // MARK: - Labels

    func testImportedProviderLabelsNeverQueue() throws {
        let store = try makeStore()
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("m1"), threadID: nil, from: EmailAddress("x@y.org"), subject: "Hi", preview: "",
                           smartCategory: .personal, labels: ["Provider Folder"]),
            metadata: .init(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: AccountID("a"), mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil).map(\.title), ["Provider Folder"])
        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind), [])
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: labelKind), [])

        try store.saveMailLabel(try label("mine", "Mine"))
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: labelKind).map(\.recordID), ["mine"])
    }

    // A pulled label merging a same-title local one: CoreMailStoreWriterLabelTests (PlainpostCoreNodeStoreTests), through a
    // real writer core as production runs it. A seeding store's merge deletes in its own uncommitted transaction,
    // which the core's reads don't see (P5-r3).

    /// A label deleted on another device and pulled here: the rules naming it don't change here and nothing is
    /// queued (that device sends the rule's change); the label just stops applying.
    func testPulledLabelTombstoneLeavesTheRulesAlone() throws {
        let store = try makeStore()
        let work = try label("node-work", "Work")
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: labelKind, [
            UserRecordRemote(recordID: "node-work", revision: 1, payload: try MailLabelRecordV1.encode(work), deleted: false),
        ]))
        let rule = try MailRule.validated(
            id: "rule-work", name: "Label work", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .emailIs, value: "boss@x.com")], actions: [], labelIDs: ["node-work"]
        )
        try store.writeDefinitions([.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(rule)))])
        XCTAssertEqual(try store.mailRules(effectiveFor: nil).map(\.labelIDs), [["node-work"]])
        let queued = try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind)

        XCTAssertTrue(try store.applyRemoteUserRecords(kind: labelKind, [
            UserRecordRemote(recordID: "node-work", revision: 2, payload: nil, deleted: true),
        ]))

        let listed = try XCTUnwrap(try store.mailRules(effectiveFor: nil).first { $0.id == "rule-work" })
        XCTAssertEqual(listed.labelIDs, [], "the label isn't here any more")
        XCTAssertEqual(try store.unresolvedLabelIDs(ruleID: "rule-work"), ["node-work"])
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind).map(\.operationID), queued.map(\.operationID))
        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind), [])
    }

    func testLabelForMissingAccountIsParkedThenApplied() throws {
        let store = try makeStore()
        let scoped = try MailLabelDefinition.validated(
            id: "z-bills", title: "Bills", description: "Invoices", isSmartInboxEnabled: true,
            scope: .account(AccountID("z")), createdAt: now, updatedAt: now
        )
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: labelKind, [
            UserRecordRemote(recordID: "z-bills", revision: 1, payload: try MailLabelRecordV1.encode(scoped), deleted: false),
        ]))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil), [])
        XCTAssertFalse(try store.retryParkedUserRecords(kind: labelKind))

        try store.seedTestAccount("z", displayName: "Z", email: "me@z.test")
        XCTAssertTrue(try store.retryParkedUserRecords(kind: labelKind))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil).map(\.id), ["z-bills"])
        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind), [])
        XCTAssertFalse(try store.retryParkedUserRecords(kind: labelKind), "applied once")
    }

    /// O2 A (conversation-state design §5.4): the owner adds an account again after the account ID v2 release; the
    /// labels the Node still scopes to its v1 ID move to its new ID and go back up, parked before or pulled after.
    func testLabelScopedToAnAccountsV1IDMovesToItsNewIDAndGoesBackUp() throws {
        let store = try makeStore()
        let old = AccountID.stableAccountIDv1(email: "A.B@x.com")
        XCTAssertEqual(old.rawValue, "acc_a_b_x_com")
        func pulled(_ id: String, _ title: String, revision: Int64) throws -> UserRecordRemote {
            let label = try MailLabelDefinition.validated(
                id: id, title: title, description: "", isSmartInboxEnabled: false,
                scope: .account(old), createdAt: now, updatedAt: now
            )
            return UserRecordRemote(recordID: id, revision: revision, payload: try MailLabelRecordV1.encode(label), deleted: false)
        }
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: labelKind, [try pulled("bills", "Bills", revision: 1)]))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil), [], "parked: no account has its ID or that address")

        let added = AccountID.stableAccountID(email: EmailAddress("A.B@x.com"), scope: .personal)
        try store.seedTestAccount(added.rawValue, displayName: "A", email: "A.B@x.com")
        XCTAssertTrue(try store.retryParkedUserRecords(kind: labelKind))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil).map(\.scope), [.account(added)])
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: labelKind, [try pulled("trips", "Trips", revision: 2)]))

        let queued = try store.userRecordPendingChanges(kind: labelKind)
        XCTAssertEqual(queued.map(\.recordID), ["bills", "trips"])
        for change in queued {
            XCTAssertEqual(try MailLabelRecordV1.decode(try XCTUnwrap(change.payload)).scope, .account(added), change.recordID)
        }
        XCTAssertFalse(try store.retryParkedUserRecords(kind: labelKind), "nothing parked is left")
    }

    /// a.b@ and a_b@ had one v1 ID: a label scoped to it can't tell which account it meant, and stays parked.
    func testLabelScopedToASharedV1IDStaysParked() throws {
        let store = try makeStore()
        let label = try MailLabelDefinition.validated(
            id: "bills", title: "Bills", description: "", isSmartInboxEnabled: false,
            scope: .account(AccountID("acc_a_b_x_com")), createdAt: now, updatedAt: now
        )
        try store.seedTestAccounts(["a.b@x.com", "a_b@x.com"].map { email in
            (AccountID.stableAccountID(email: EmailAddress(email), scope: .personal).rawValue, "A", email)
        })
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: labelKind, [
            UserRecordRemote(recordID: "bills", revision: 1, payload: try MailLabelRecordV1.encode(label), deleted: false),
        ]))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil), [])
        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind), [])
    }

    func testDeletingLabelRemovesItsSplit() throws {
        let store = try makeStore()
        try store.saveMailLabel(try label("trips", "Trips", smartInbox: true))
        try store.applyInboxSplitChoices(InboxSplitCatalog.defaultChoices.union([InboxSplitID("label.trips")]), now: now)

        try store.deleteMailLabel(id: "trips")

        XCTAssertFalse(try store.inboxSplits().contains { $0.id.rawValue == "label.trips" })
        let splitChanges = try store.coreUserRecordOutbox(kind: splitKind).filter { $0.recordID == "label.trips" }
        XCTAssertEqual(splitChanges.count, 1)
        XCTAssertNil(splitChanges[0].payload, "the split's tombstone, in the core's outbox")
        let labelChanges = try store.userRecordPendingChanges(kind: labelKind)
        XCTAssertEqual(labelChanges.map(\.recordID), ["trips"])
        XCTAssertNil(labelChanges[0].payload)
    }

    // MARK: - Review fixes

    /// Acknowledging says nothing about what the Node holds (a refused change is acknowledged
    /// too): the pull after the push records that.
    func testAcknowledgeDoesNotRecordNodeState() throws {
        let store = try makeStore()
        try store.saveMailLabel(try label("mine", "Mine"))
        try clearPending(store)
        let rows = try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM user_record_remote") }
        XCTAssertEqual(rows, 0)
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: labelKind).map(\.recordID).contains("mine"), true)
    }

    func testSmartInboxToggleMarksLabelSynced() throws {
        let store = try makeStore()
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mail_labels(id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at, synced)
                VALUES ('p', 'Provider', 'provider', 'Mail from the provider folder', 0, 0, 0, 0)
                """)
        }
        try store.setMailLabelSmartInboxEnabled(id: "p", isEnabled: true)
        let synced = try store.databasePool.read { try Bool.fetchOne($0, sql: "SELECT synced FROM mail_labels WHERE id = 'p'") }
        XCTAssertEqual(synced, true)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: labelKind).map(\.recordID), ["p"])
    }

    /// Deleting an account forgets its labels here (nothing of it is kept); adding an account
    /// again pulls them from the Node once more (their splits are the core's, P6-u3).
    func testAccountDeleteThenReAddRestoresLabels() throws {
        let node = MemoryNode()
        let other = try makeStore()
        let scoped = try MailLabelDefinition.validated(
            id: "a-bills", title: "Bills", description: "Invoices", isSmartInboxEnabled: true,
            scope: .account(AccountID("a")), createdAt: now, updatedAt: now
        )
        try other.saveMailLabel(scoped)
        let kinds = [labelKind]
        try node.sync(other, kinds: kinds)

        let store = try makeStore()
        try node.sync(store, kinds: kinds)
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil).map(\.id), ["a-bills"])

        try store.deleteAccountData(accountID: AccountID("a"))
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil), [])
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: labelKind), "no account added yet")

        try store.seedTestAccount("a", displayName: "A", email: "me@a.test")
        for kind in kinds {
            XCTAssertTrue(try store.takeUserRecordRepullIfAccountAdded(kind: kind), kind)
            XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: kind), "once")
            try store.resetUserRecordRemoteState(kind: kind)
        }
        node.rewind(store)
        try node.sync(store, kinds: kinds)
        XCTAssertEqual(try store.mailLabels(effectiveFor: nil).map(\.id), ["a-bills"])
    }

    // MARK: - Helpers

    private static let actor = Actor(
        id: "split-sync-test", kind: .user, displayName: "Test",
        permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true)
    )

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("split-sync")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.databasePool.write { try $0.execute(sql: "DELETE FROM mail_labels WHERE id LIKE 'builtin.%'") }
        try store.seedTestAccount("a", displayName: "A", email: "me@a.test")
        return store
    }

    private func label(_ id: String, _ title: String, smartInbox: Bool = false) throws -> MailLabelDefinition {
        try MailLabelDefinition.validated(
            id: id, title: title, description: smartInbox ? "About \(title)" : "", isSmartInboxEnabled: smartInbox,
            scope: .allAccounts, createdAt: now, updatedAt: now
        )
    }

    private func filterSplit(_ id: String, position: Double) -> InboxSplit {
        InboxSplit(
            id: InboxSplitID(id), title: "Anna", source: .filter([.init(field: .sender, value: "anna@x.com")]),
            position: position, alsoShowInImportant: false, updatedAt: now
        )
    }

    private func remote(splitID: String, title: String, revision: Int64) throws -> UserRecordRemote {
        var split = try XCTUnwrap(InboxSplitCatalog.defaults.first { $0.id.rawValue == splitID })
        split.title = title
        split.updatedAt = now
        return UserRecordRemote(recordID: splitID, revision: revision, payload: try InboxSplitRecordV1.encode(split), deleted: false)
    }

    private func title(of id: String, in store: SQLiteMailStore) throws -> String? {
        try store.inboxSplits().first { $0.id.rawValue == id }?.title
    }

    private func clearPending(_ store: SQLiteMailStore) throws {
        for kind in [splitKind, senderKind, labelKind] {
            try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: try store.userRecordPendingChanges(kind: kind).map(\.operationID))
        }
    }

    private func insertMessage(_ id: String, in store: SQLiteMailStore) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: "INSERT INTO messages(id, account_id, from_email, subject, preview, smart_category) VALUES (?, 'a', 'boss@x.com', 'Hi', '', 'personal')",
                arguments: [id]
            )
        }
    }
}

/// A Sync Node in memory: one revision counter, last write wins by arrival.
private final class MemoryNode {
    private var records: [String: (kind: String, recordID: String, revision: Int64, payload: Data?)] = [:]
    private var head: Int64 = 0
    private var cursors: [ObjectIdentifier: Int64] = [:]
    private var uploaded: Set<String> = []

    /// The sync starting this store over: its cursor back to 0, its first upload run again.
    func rewind(_ store: SQLiteMailStore) {
        cursors[ObjectIdentifier(store)] = 0
        uploaded = uploaded.filter { !$0.hasPrefix("\(ObjectIdentifier(store))/") }
    }

    func liveIDs(kind: String) -> Set<String> {
        Set(records.values.filter { $0.kind == kind && $0.payload != nil }.map(\.recordID))
    }

    /// A pass as the core's engine makes it (Swift's `NodeUserRecordSync` before P6-u4): pull, the first upload once, push, pull.
    func sync(_ store: SQLiteMailStore, kinds: [String]) throws {
        try pull(store, kinds: kinds)
        let key = "\(ObjectIdentifier(store))"
        for kind in kinds where !uploaded.contains("\(key)/\(kind)") {
            uploaded.insert("\(key)/\(kind)")
            for entry in try store.prepareUserRecordInitialUpload(kind: kind) {
                write(kind: kind, recordID: entry.recordID, payload: entry.payload)
                try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: [entry.operationID])
            }
        }
        for kind in kinds {
            for entry in try store.userRecordPendingChanges(kind: kind) {
                write(kind: kind, recordID: entry.recordID, payload: entry.payload)
                try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: [entry.operationID])
            }
        }
        try pull(store, kinds: kinds)
    }

    private func pull(_ store: SQLiteMailStore, kinds: [String]) throws {
        let cursor = cursors[ObjectIdentifier(store)] ?? 0
        for kind in kinds {
            let page = records.values.filter { $0.kind == kind && $0.revision > cursor }.sorted { $0.revision < $1.revision }
            _ = try store.applyRemoteUserRecords(kind: kind, page.map {
                UserRecordRemote(recordID: $0.recordID, revision: $0.revision, payload: $0.payload, deleted: $0.payload == nil)
            })
        }
        cursors[ObjectIdentifier(store)] = head
    }

    private func write(kind: String, recordID: String, payload: Data?) {
        head += 1
        records["\(kind)/\(recordID)"] = (kind, recordID, head, payload)
    }
}
