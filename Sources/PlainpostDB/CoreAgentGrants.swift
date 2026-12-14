import Foundation
import PlainpostProtocolTypes

/// The local agent grants' client (agent-actions slice 7; design section 8; `Protocol/core-api-v1/README.md`, "Agent
/// grants"): `AgentGrants` on a reader, `IssueAgentGrant` and `RevokeAgentGrant` on the writer (the Mac service's,
/// over the core channel, which admits them from the app alone). The core keeps the grants and decides their states;
/// this only carries the requests and answers, for Settings.
public struct CoreAgentGrants: Sendable {
    public typealias Submit = @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    public typealias Read = @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result

    private let submitRequest: Submit
    private let readRequest: Read

    public init(submit: @escaping Submit, read: @escaping Read) {
        submitRequest = submit
        readRequest = read
    }

    public enum Failure: Error, Equatable, Sendable {
        case unexpectedResult
    }

    /// Every grant the core keeps, newest first, with its state at the core's clock and when it was last used.
    public func grants() throws -> [CoreAPIV1.AgentGrant] {
        guard case .agentGrantsResult(let result) = try readRequest(.agentGrants(.init())) else {
            throw Failure.unexpectedResult
        }
        return result.grants
    }

    /// Issues `request`; a retry with the same idempotency key answers the stored grant.
    public func issue(_ request: CoreAPIV1.IssueAgentGrant) async throws -> CoreAPIV1.AgentGrant {
        guard case .agentGrantResult(let result) = try await submitRequest(.issueAgentGrant(request)) else {
            throw Failure.unexpectedResult
        }
        return result.grant
    }

    /// Ends `grantID` now, revoked by the person in the app.
    public func revoke(_ grantID: String) async throws -> CoreAPIV1.AgentGrant {
        let revoke = CoreAPIV1.RevokeAgentGrant(grantID: grantID, revokedBy: .init(origin: .human, surface: .ui))
        guard case .agentGrantResult(let result) = try await submitRequest(.revokeAgentGrant(revoke)) else {
            throw Failure.unexpectedResult
        }
        return result.grant
    }
}
