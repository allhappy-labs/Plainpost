import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB

/// A source row as an unsplit store (`coreStore: .none`) holds it in its own `account_mail_sources`. The store's
/// source reads ask its core (P5-r5), and such a store has none, so the migration tests that keep one read the row.
struct UnsplitSourceRow: Equatable {
    var kind: String
    var mode: String?
    var generation: Int64
}

extension SQLiteMailStore {
    func unsplitSourceRow(accountID: AccountID) throws -> UnsplitSourceRow? {
        try databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: "SELECT kind, mode, generation FROM account_mail_sources WHERE account_id = ?",
                arguments: [accountID.rawValue]
            ).map { UnsplitSourceRow(kind: $0["kind"], mode: $0["mode"], generation: $0["generation"]) }
        }
    }
}
