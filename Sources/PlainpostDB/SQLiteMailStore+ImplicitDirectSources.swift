import Foundation
import GRDB
import os
import PlainpostCore
import PlainpostProtocolTypes

/// Accounts added before `account_mail_sources` existed have no source row: the Node-mode migration created the table
/// without one for them, and the store split carried that into the core's file. The core reads such an account as
/// implicit Direct, but `requireDirectMailSource`/`requireDirectSyncSource` (every Direct mail action, send and
/// deletion), `DeviceMailScope` and the core's pinned-generation fence need the row, so every action on the account was
/// refused ("could not mark this message as read"). The writer hosts store the row once their writer core runs, before
/// mail actions do: the Mac service once its engine installed the writer, the iPhone after its storage update, and
/// `migrate()`'s post-split hook on a store whose writer is already installed.
extension SQLiteMailStore {
    static let implicitSourcesLogger = Logger(subsystem: "com.plainpost.store", category: "mail-sources")

    /// `AdoptImplicitDirectSources` for every registry account without a stored source (an account being deleted is
    /// left alone: the registry leaves it out, and its deletion's purge may already have taken its source). Through
    /// `transport` when given (the iPhone's writer core before its engine installs the writer), else this store's core
    /// writer. Answers the accounts that
    /// got a source; with none missing it only reads. A store without the Node-mode schema has nothing to adopt.
    @discardableResult
    public func adoptImplicitDirectSources(
        transport: (@Sendable (Data) throws -> Data)? = nil, function: String = #function
    ) throws -> [AccountID] {
        guard try nodeModeSchemaStatus() == .available else { return [] }
        let stored = Set(try coreReads().mailSourceRows().map(\.accountID))
        var seen: Set<String> = []
        // The registry leaves out an account whose deletion is under way.
        let missing = try readAccounts().map(\.id.rawValue).filter {
            !stored.contains($0) && seen.insert($0).inserted
        }
        guard !missing.isEmpty else { return [] }
        var adopted: [AccountID] = []
        let size = CoreAPIV1.adoptImplicitDirectSourcesAccountIDsMaxItems
        let write = { (client: CoreReadClient) in
            for start in stride(from: 0, to: missing.count, by: size) {
                let chunk = Array(missing[start..<min(start + size, missing.count)])
                guard case .journalIntentResult(let batch) = try client.call(.accountStoreWrite(.init(ops: [
                    .adoptImplicitDirectSources(.init(accountIDs: chunk)),
                ]))), batch.results.count == 1,
                    case .adoptImplicitDirectSourcesResult(let result) = batch.results[0]
                else { throw CoreReadClient.ReadError.unexpectedResult }
                adopted += result.adoptedAccountIDs.map { AccountID($0) }
            }
        }
        if let transport {
            try write(CoreReadClient(reader: CoreCallReader(transport)))
        } else {
            try withDefinitionsWriter(function, write)
        }
        // Counts only: account IDs carry addresses.
        Self.implicitSourcesLogger.notice(
            "Stored a Direct source for \(adopted.count, privacy: .public) of \(missing.count, privacy: .public) accounts that had none"
        )
        if !adopted.isEmpty { MailStoreChangeSignal.post(scope: .accounts) }
        return adopted
    }

    /// `adoptImplicitDirectSources`, a failure logged (by type, never a message: it may name an account) and left for
    /// the host's next start.
    public func adoptImplicitDirectSourcesLoggingFailure(transport: (@Sendable (Data) throws -> Data)? = nil) {
        do {
            try adoptImplicitDirectSources(transport: transport)
        } catch {
            Self.implicitSourcesLogger.error(
                "Storing the Direct source of accounts without one failed: \(String(describing: type(of: error)), privacy: .public)"
            )
        }
    }
}
