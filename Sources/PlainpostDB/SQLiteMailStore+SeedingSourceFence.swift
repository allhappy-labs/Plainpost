#if DEBUG
import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

// The source fence of the DEBUG seeding writers (phase 6 plan, decision 7; P6-e): a store with no core writer
// writes the moved tables itself, over the seeding attach (or in its own `main`, a test's unsplit store), and
// checks the account's source on the same connection inside its transaction, as the attach fences did. Release
// code fences through `CoreSourceFence` (the core's `MailSources`); no release path reaches this.

extension SQLiteMailStore {
    /// `CoreSourceFence.require` on this transaction's connection: throws `generationConflict` unless the account's
    /// source row meets `requirement` at `generation`.
    static func requireSeedingSource(
        _ requirement: CoreSourceFence.Requirement,
        accountID: AccountID,
        generation: Int64,
        database: Database
    ) throws {
        let row = try Row.fetchOne(
            database,
            sql: "SELECT kind, mode, generation FROM account_mail_sources WHERE account_id = ?",
            arguments: [accountID.rawValue]
        )
        let source = row.map {
            CoreAPIV1.MailSourceRow(accountID: accountID.rawValue, source: $0["kind"], mode: $0["mode"], generation: $0["generation"])
        }
        guard CoreSourceFence.accepts(source, requirement: requirement, generation: generation) else {
            throw NodeMailModeStoreError.generationConflict
        }
    }
}
#endif
