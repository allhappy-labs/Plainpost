import Foundation
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// One membership's Node as the Sync Node page reads it (#76): the core's `NodeOverview` (its status, capabilities and
/// mail-account catalog on that Node's own client's lane, the same on both apps) answering the page's reads through
/// `NodeSyncClient`, so the existing decoders (`status()`, `capabilities()`, `NodeMailAccountCatalog`) read the chosen
/// membership's Node rather than the active one's. Only those three GETs are answered; anything else, a part the
/// core couldn't read and an overview that failed throw, so a read fails (and the page keeps what it had) rather than
/// showing another Node's answer.
public struct NodeOverviewSender: NodeSessionRequestSending {
    /// Stands in for the Node URL, which stays inside the core.
    static let responseURL = URL(string: "plainpost-core-lane:/")!

    private let parts: [String: Result<NodeHTTPResponse, NodeSessionError>]

    init(parts: [String: Result<NodeHTTPResponse, NodeSessionError>]) {
        self.parts = parts
    }

    /// One `NodeOverview` of `nodeID` through `overview` (`NodeClientHandle.nodeOverview`).
    public static func load(
        nodeID: String, overview: @Sendable (_ nodeID: String) async throws -> CoreAPIV1.NodeOverviewResult
    ) async -> NodeOverviewSender {
        guard let result = try? await overview(nodeID) else {
            return NodeOverviewSender(parts: [:])
        }
        return NodeOverviewSender(result)
    }

    init(_ result: CoreAPIV1.NodeOverviewResult) {
        var parts: [String: Result<NodeHTTPResponse, NodeSessionError>] = [:]
        for (path, read) in [("/v1/status", result.status), ("/v1/capabilities", result.capabilities), ("/v1/mail/accounts", result.mailAccounts)] {
            parts[path] = Self.part(read)
        }
        self.init(parts: parts)
    }

    private static func part(_ read: CoreAPIV1.NodeOverviewRead) -> Result<NodeHTTPResponse, NodeSessionError> {
        if let failure = read.failure { return .failure(sessionError(failure)) }
        guard let status = read.status, let encoded = read.body, let body = Data(base64Encoded: encoded) else {
            return .failure(.invalidValue)
        }
        return .success(NodeHTTPResponse(statusCode: Int(status), url: responseURL,
                                         headers: ["content-type": "application/json"], body: body))
    }

    /// The lane's failure as the session error `NodeSyncClient`'s callers read.
    static func sessionError(_ failure: CoreAPIV1.NodeFailure) -> NodeSessionError {
        switch failure {
        case .nodeUnreachable: .nodeUnreachable
        case .transportFailureAfterDispatch: .transportFailureAfterDispatch
        case .applicationResultUncertain: .applicationResultUncertain
        case .authenticationRejected: .authenticationRejected
        case .invalidValue, .untrustedResponse: .invalidValue
        default: .transportFailure
        }
    }

    public func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        guard method == "GET", let part = parts[path] else { throw NodeSessionError.transportFailure }
        let response = try part.get()
        guard response.body.count <= maximumResponseBytes else { throw NodeSessionError.invalidValue }
        return response
    }
}
