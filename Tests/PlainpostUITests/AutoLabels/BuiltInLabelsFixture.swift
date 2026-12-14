import GRDB
import PlainpostDB

extension SQLiteMailStore {
    /// For tests about other labels: a store without the four built-ins v102 seeds.
    func removeBuiltInLabels() throws {
        try databasePool.write { try $0.execute(sql: "DELETE FROM mail_labels WHERE id LIKE 'builtin.%'") }
    }
}
