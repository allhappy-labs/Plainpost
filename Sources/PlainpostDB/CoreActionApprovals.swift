import Foundation
import PlainpostProtocolTypes

/// The approval queue's client (agent-actions #71; `Protocol/core-api-v1/README.md`, "The approval queue"):
/// `ActionApprovals` on a reader, `AnswerActionApproval` on the writer (the iPhone's own core; the Mac service's over
/// the core channel, which admits both from the app alone). The core holds the changes, decides an approval again and
/// runs it; this only carries the requests and answers, for both apps' approval queue.
public struct CoreActionApprovals: Sendable {
    public typealias Submit = @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    public typealias Read = @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result

    private let submitRequest: Submit
    private let readRequest: Read

    public init(submit: @escaping Submit, read: @escaping Read) {
        submitRequest = submit
        readRequest = read
    }

    /// Both halves on one core (the iPhone's writer, a test's core).
    public init(core: any CoreMailStoreReading) {
        let client = CoreReadClient(reader: core)
        self.init(submit: { try await client.submit($0) }, read: { try client.call($0) })
    }

    public enum Failure: Error, Equatable, Sendable {
        case unexpectedResult
    }

    /// The held changes, newest first, each with its state at the core's clock: `states` keeps those (nil: all).
    public func approvals(states: [CoreAPIV1.ActionApprovalState]? = nil, limit: Int? = nil) throws -> [CoreAPIV1.ActionApprovalRecord] {
        guard case .actionApprovalsResult(let result) = try readRequest(.actionApprovals(.init(states: states, limit: limit))) else {
            throw Failure.unexpectedResult
        }
        return result.approvals
    }

    /// The person's answer to `approvalID`: approve (on `selection`, a subset of the proposed targets; nil keeps all)
    /// or deny. Answers the record as it then stands: approved with the run's result, refused with why, denied, or
    /// expired.
    public func answer(
        _ approvalID: String, approve: Bool, selection: [String]? = nil,
        by surface: CoreAPIV1.ActionActorSurface = .ui
    ) async throws -> CoreAPIV1.ActionApprovalRecord {
        let request = CoreAPIV1.AnswerActionApproval(
            approvalID: approvalID, answer: approve ? .approve : .deny,
            answeredBy: .init(origin: .human, surface: surface), selection: approve ? selection : nil)
        guard case .actionApprovalAnswerResult(let result) = try await submitRequest(.answerActionApproval(request)) else {
            throw Failure.unexpectedResult
        }
        return result.approval
    }
}
