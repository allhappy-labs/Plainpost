import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport

/// Get Me To Zero's sweep as a `bulk_mail` job on the account's Sync Node (`NodeBulkMailCoordinator`), where the
/// backend has no store-first route. Bulk jobs aren't routed scheduling (`ScheduleMail` takes snooze, Remind Me, Send
/// Later and follow-ups, CR-7), and a selection's bulk job is the core's bulk intent since #46 (`PerformAction`), so
/// only the sweep stays a signed scheduler operation through the app's Node sender.
public protocol NodeBulkMailScheduling: Sendable {
    /// Throws `NodeSchedulingError.nodeUnreachable` when the account is in fallback or the Node didn't answer;
    /// nothing is queued.
    func scheduleBulkMail(jobID: String, dueAt: Date, payload: Data, accountID: AccountID) async throws
    func bulkMailJobs(accountID: AccountID) async throws -> [NodeScheduledJob]
}

/// `NodeBulkMailScheduling` over the service broker's app-only route (the iPhone's in-process broker, the Mac
/// service's), which signs with the device key and submits; reads use `POST /v1/scheduled-jobs/read`. A fallback
/// account is refused before anything is sent.
public final class BrokeredNodeBulkMailJobs: NodeBulkMailScheduling, @unchecked Sendable {
    private let sources: @Sendable () -> [AccountMailSource]
    private let sender: any NodeSessionRequestSending
    /// The app's sender to the Node an account's source names (#76: each membership's Node); nil, or none for that
    /// Node: `sender`.
    private let senderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)?

    public init(
        sources: @escaping @Sendable () -> [AccountMailSource], sender: any NodeSessionRequestSending,
        senderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)? = nil
    ) {
        self.sources = sources
        self.sender = sender
        self.senderForNode = senderForNode
    }

    /// The sender to the Node that serves `accountID`.
    private func sender(for accountID: AccountID) -> any NodeSessionRequestSending {
        guard let nodeID = sources().first(where: { $0.accountID == accountID })?.nodeID else { return sender }
        return senderForNode?(nodeID) ?? sender
    }

    public func scheduleBulkMail(jobID: String, dueAt: Date, payload: Data, accountID: AccountID) async throws {
        let logical = try target(accountID)
        let variant = NodeSyncOperationVariant.scheduleJob(
            jobID: jobID, jobKind: NodeScheduledJobKind.bulkMail.rawValue, dueAt: Self.timestamp(dueAt), payload: payload)
        // A bulk job ID is minted once and kept with the job on the device, so the key follows the job alone: a retry
        // after a relaunch is the same request, and the Node replays it instead of refusing it.
        let key = Self.digest([accountID.rawValue, "schedule_job", jobID, NodeScheduledJobKind.bulkMail.rawValue,
                               Self.timestamp(dueAt), Self.digest(payload)].joined(separator: "|") + "|0")
        let body: Data
        do {
            body = try NodeSyncPlatformCodec.encodeAppScheduledJobOperation(try NodeAppScheduledJobOperationRequest(
                idempotencyKey: "sj-" + key, logicalMailboxID: logical, variant: variant))
        } catch { throw NodeSchedulingError.invalid }
        let response: NodeHTTPResponse
        do {
            response = try await sender(for: accountID).send(method: "POST", path: NodeSyncPlatformCodec.appScheduledJobOperationPath, body: body,
                                             maximumResponseBytes: 64 << 10)
        } catch is CancellationError {
            throw CancellationError()
        } catch { throw NodeSchedulingError.nodeUnreachable }
        if response.statusCode == 409 { throw NodeSchedulingError.rejected }
        if response.statusCode == 503, let reason = (try? NodeSyncCodec.decodeProblem(response.body))?.reason,
           reason == .hostedPaused || reason == .hostedSuspended {
            throw reason == .hostedPaused ? NodeSchedulingError.hostedPaused : NodeSchedulingError.hostedSuspended
        }
        guard (200...299).contains(response.statusCode), let result = try? NodeSyncCodec.decodeMutationResult(response.body) else {
            throw NodeSchedulingError.nodeUnreachable
        }
        switch result.state {
        case "applied": return
        case "rejected", "conflicted": throw NodeSchedulingError.rejected
        default: throw NodeSchedulingError.nodeUnreachable
        }
    }

    public func bulkMailJobs(accountID: AccountID) async throws -> [NodeScheduledJob] {
        let logical = try target(accountID)
        let listed: [NodeSyncScheduledJob]
        do {
            listed = try await NodeSyncClient(sender: sender(for: accountID)).scheduledJobs(jobKind: NodeScheduledJobKind.bulkMail.rawValue, logicalMailboxID: logical)
        } catch is CancellationError { throw CancellationError() } catch { throw NodeSchedulingError.nodeUnreachable }
        return listed.compactMap { job in
            guard job.jobKind == NodeScheduledJobKind.bulkMail.rawValue, let due = Self.date(job.dueAt) else { return nil }
            // A Node answering bulk_mail_listing_summary.v1 lists a job's size and digest, not its payload (#46); the
            // coordinator reads only the listed IDs and states, so a summary's job carries no payload bytes.
            return NodeScheduledJob(jobID: job.jobID, kind: .bulkMail, dueAt: due, payload: job.payload ?? Data(), state: job.state,
                                    lateBySeconds: job.lateBySeconds.map { Int(clamping: $0) }, lastError: job.lastError)
        }
    }

    /// The account's logical mailbox on its Node. The coordinator only asks for its Node accounts; a fallback one
    /// is refused before anything is sent.
    private func target(_ accountID: AccountID) throws -> LogicalMailboxID {
        guard let source = sources().first(where: { $0.accountID == accountID }), let logical = source.logicalMailboxID else {
            throw NodeSchedulingError.notNodeBacked
        }
        guard source.mode == .node else { throw NodeSchedulingError.nodeUnreachable }
        do { return try NodeSyncCodec.decodeLogicalMailboxID(logical) } catch { throw NodeSchedulingError.invalid }
    }

    private static func digest(_ value: String) -> String { digest(Data(value.utf8)) }
    private static func digest(_ value: Data) -> String {
        SHA256.hash(data: value).map { String(format: "%02x", $0) }.joined()
    }

    private static func timestamp(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(identifier: "UTC")
        return formatter.string(from: Date(timeIntervalSince1970: date.timeIntervalSince1970.rounded(.down)))
    }

    private static func date(_ value: String) -> Date? {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.date(from: value)
    }
}
