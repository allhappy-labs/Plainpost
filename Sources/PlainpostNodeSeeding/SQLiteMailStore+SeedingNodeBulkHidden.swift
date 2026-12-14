// DEBUG test seeding (P6-f): the Swift Node-mode store writers production deleted, kept for tests that seed
// Node-backed accounts and mirrored rows. Not a twin of the core: seeding only.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB
import PlainpostCore



extension SQLiteMailStore {
    #if DEBUG
    /// Every list leaves out a message a pending Node bulk mail job hides.
    static let nodeBulkHiddenExclusion = """

        AND NOT EXISTS (SELECT 1 FROM node_bulk_hidden bh WHERE bh.message_id = m.id)
        """
    #endif


    /// Records the job and hides its rows, in one transaction, before the job is scheduled.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    public func hideForNodeBulkJob(_ job: NodeBulkHiddenJob) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        do {
            try databasePool.write { database in
                try database.execute(
                    sql: "INSERT INTO node_bulk_jobs(job_id, account_id, mailbox_path, payload, due_at, scheduled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
                    arguments: [job.jobID, job.accountID.rawValue, job.mailboxPath, job.payload, job.dueAt.timeIntervalSince1970,
                                job.scheduled, job.createdAt.timeIntervalSince1970]
                )
                for row in job.rows {
                    try database.execute(
                        sql: "INSERT OR IGNORE INTO node_bulk_hidden(job_id, message_id, conversation_key) VALUES (?, ?, ?)",
                        arguments: [job.jobID, row.messageID.rawValue, row.conversationKey]
                    )
                }
            }
        } catch {
            throw databaseError(error)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The Node answered the job's schedule.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    public func markNodeBulkJobScheduled(jobID: String) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        do {
            try databasePool.write { try $0.execute(sql: "UPDATE node_bulk_jobs SET scheduled = 1 WHERE job_id = ?", arguments: [jobID]) }
        } catch {
            throw databaseError(error)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Settles the job: its rows show again. Returns the rows still in the job's mailbox (the
    /// Node didn't move them), which the lists show from now on.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    public func releaseNodeBulkJob(jobID: String) throws -> [NodeBulkHiddenRow] {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        do {
            return try databasePool.write { database in
                let left = try Self.rowsStillInMailbox(jobID: jobID, in: database)
                try database.execute(sql: "DELETE FROM node_bulk_jobs WHERE job_id = ?", arguments: [jobID])
                return left
            }
        } catch {
            throw databaseError(error)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }
}
#endif
