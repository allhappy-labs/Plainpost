import GRDB

extension Database {
    /// `PRAGMA optimize` (with `mask`, e.g. `0x10002`) of the app DB. When the core's
    /// `core-mail.sqlite` is attached (phase 4 plan, decision 5) it is the app DB's schema alone:
    /// the attach is read-only, so an unqualified optimize fails ("attempt to write a readonly
    /// database"), and the core's file is the core's to optimize.
    package func plainpostOptimize(mask: String? = nil) throws {
        let attached = try Bool.fetchOne(
            self, sql: "SELECT EXISTS(SELECT 1 FROM pragma_database_list WHERE name = ?)",
            arguments: [SQLiteMailStore.coreSchemaName]
        ) ?? false
        let pragma = attached ? "PRAGMA main.optimize" : "PRAGMA optimize"
        try execute(sql: pragma + (mask.map { "=\($0)" } ?? ""))
    }
}
