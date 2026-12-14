import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
import SQLite3

/// The outbox and ownership reads (P5-r4, core-api-v1 `Drafts`, `ReplyDraftThreads`, `SendRequests`,
/// `DirectSendIntents`, `MessageOwners`, `AccountDeletionFacts`): the stored drafts, send requests and Direct send
/// intents, and the message, thread, label and conversation facts that audit, operation and artifact ownership, account
/// deletion's plan and the change log's follow-ups decide by. The Swift logic composes them; joins with app-DB tables
/// happen in Swift (decision 6).
extension CoreReadClient {
    public func drafts(_ request: CoreAPIV1.Drafts) throws -> [CoreAPIV1.DraftRow] {
        guard case .draftsResult(let result) = try call(.drafts(request)) else { throw ReadError.unexpectedResult }
        return result.drafts
    }

    public func replyDraftThreads(idPrefix: String, createdBy: String) throws -> [CoreAPIV1.ReplyDraftThread] {
        guard case .replyDraftThreadsResult(let result) = try call(.replyDraftThreads(.init(idPrefix: idPrefix, createdBy: createdBy)))
        else { throw ReadError.unexpectedResult }
        return result.threads
    }

    public func sendRequests(_ request: CoreAPIV1.SendRequests) throws -> [CoreAPIV1.DraftRow] {
        guard case .sendRequestsResult(let result) = try call(.sendRequests(request)) else { throw ReadError.unexpectedResult }
        return result.sendRequests
    }

    public func directSendIntents(_ request: CoreAPIV1.DirectSendIntents) throws -> [CoreAPIV1.DirectSendIntentRow] {
        guard case .directSendIntentsResult(let result) = try call(.directSendIntents(request)) else { throw ReadError.unexpectedResult }
        return result.intents
    }

    /// The core's local jobs (`Jobs`, P6-j): by due time, then ID.
    public func jobs(_ request: CoreAPIV1.Jobs) throws -> [CoreAPIV1.CoreJob] {
        guard case .jobsResult(let result) = try call(.jobs(request)) else { throw ReadError.unexpectedResult }
        return result.jobs
    }

    /// A Send & Done the core holds (`SendAndDoneStatus`): armed while its send waits, else how it ended (kept ten
    /// minutes after). Nil when the core doesn't hold it.
    public func sendAndDoneStatus(id: String) throws -> CoreAPIV1.SendAndDoneStatusResult? {
        let result: CoreAPIV1.Result
        do {
            result = try call(.sendAndDoneStatus(.init(id: id)))
        } catch let error as ReadError {
            if case .failed(let code, _) = error, code == CoreAPIV1.CoreErrorCode.notFound.rawValue { return nil }
            throw error
        }
        guard case .sendAndDoneStatusResult(let status) = result else { throw ReadError.unexpectedResult }
        return status
    }

    public func messageOwners(_ request: CoreAPIV1.MessageOwners) throws -> CoreAPIV1.MessageOwnersResult {
        guard case .messageOwnersResult(let result) = try call(.messageOwners(request)) else { throw ReadError.unexpectedResult }
        return result
    }

    /// One stored message's facts, or nil.
    public func messageOwner(_ id: String) throws -> CoreAPIV1.MessageOwner? {
        try messageOwners(.init(messageIDs: [id])).messages.first
    }

    public func accountDeletionFacts(accountID: String) throws -> CoreAPIV1.AccountDeletionFactsResult {
        guard case .accountDeletionFactsResult(let result) = try call(.accountDeletionFacts(.init(accountID: accountID)))
        else { throw ReadError.unexpectedResult }
        return result
    }

    /// The core's `account_mail_sources` row for `accountID`, unmapped; nil without one (an implicit Direct account).
    public func mailSourceRow(accountID: AccountID) throws -> CoreAPIV1.MailSourceRow? {
        guard case .mailSourcesResult(let result) = try call(.mailSources(.init())) else { throw ReadError.unexpectedResult }
        return result.sources.first { $0.accountID == accountID.rawValue }
    }
}

extension SQLiteMailStore {
    /// The core's reads for the store `database`'s connection belongs to (decision 5): the static functions that run
    /// inside an app-DB transaction (ownership, account deletion's plan, draft reads, Direct send intents, definitions,
    /// the Mac's new-mail notifications, `CoreSourceFence`) read the core through it. The connection names its store's
    /// core file (`coreStorePath(of:)`, P6-f), so this needs no attach. They see what the core committed; only a DEBUG
    /// seeding writer's transaction that wrote the core itself reads its own owner facts on its connection
    /// (`SeedingTransactionReader`).
    static func coreReads(attachedTo database: Database, _ function: String = #function) throws -> CoreReadClient {
        var reader: (any CoreMailStoreReading)?
        if let path = coreStorePath(of: database) {
            reader = try CoreMailStoreReaders.reader(forCoreFile: path)
        }
        #if DEBUG
        var schema = coreSchemaName
        // A test's unsplit store (`coreStore: .none`, the moved tables in `main`) reads through a reader the test
        // installed for its app DB file explicitly (the Node store tests' transplant); release has no such reader.
        if reader == nil, let filename = sqlite3_db_filename(database.sqliteConnection, "main"),
           case let path = String(cString: filename), !path.isEmpty,
           let installed = CoreMailStoreReaders.installedReader(forCoreFile: path) {
            reader = installed
            schema = "main"
        }
        #endif
        guard let reader else { throw CoreReadBoundaryError.noCoreReader(function: function) }
        #if DEBUG
        // A DEBUG seeding writer that wrote the core in this transaction resolves what it wrote on its own connection.
        if SeedingTransactionReader.isWriting(database, schema: schema) {
            return CoreReadClient(reader: SeedingTransactionReader(database: database, schema: schema, core: reader))
        }
        #endif
        return CoreReadClient(reader: reader)
    }

}
