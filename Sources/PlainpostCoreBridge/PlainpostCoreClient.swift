import Foundation
import PlainpostProtocolTypes

/// One core client, two transports (Spec A5): the in-process core (`PlainpostCore`, the iPhone's and the Mac
/// service's writer) and, in the Mac app, the service's writer core over XPC (`CoreServiceClient`,
/// PlainpostCoreNodeStore). The typed requests (`PlainpostCore+Mail`: drafts, send requests, deny and approved
/// delivery, the AI writes, labels and rules) are written once over this protocol, so every caller speaks to
/// either transport alike.
///
/// A core refusal throws `PlainpostCore.CoreError.failed(code:message:)` on both transports; a transport failure
/// (the service unreachable, a closed core) throws that transport's own error.
public protocol PlainpostCoreClient: Sendable {
    /// A bounded `call`'s raw round trip: a core-api-v1 request envelope in, its response envelope out (a refusal
    /// is a response, not a throw). No network, answered synchronously.
    func coreCallRaw(_ envelope: Data) throws -> Data
    /// A bounded `call`, typed.
    func coreCall(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result
    /// A `submit`: answered when the core's `CallResult` arrives.
    func coreSubmit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    /// A `submit` whose provider refusal throws the core's `ProviderFailure` (kind, phase, SMTP code) rather than
    /// `CoreError.failed(.providerFailure, …)`: the registry calls' server check (`AddAccount`, `UpdateAccount`).
    func coreSubmitReportingProviderFailure(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result
}

extension PlainpostCoreClient {
    public func coreCall(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        try PlainpostCore.result(of: coreCallRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))))
    }
}

extension PlainpostCore: PlainpostCoreClient {
    public nonisolated func coreCallRaw(_ envelope: Data) throws -> Data {
        try callRaw(envelope)
    }

    public nonisolated func coreCall(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        try call(request)
    }

    public func coreSubmit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        try await submit(request)
    }

    public func coreSubmitReportingProviderFailure(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try Self.result(reportingProviderFailure: await submitRaw(envelope))
    }

    /// `result(of:)`, with a provider refusal as the core's `ProviderFailure`.
    public nonisolated static func result(reportingProviderFailure response: CoreAPIV1.ResponseEnvelope) throws -> CoreAPIV1.Result {
        if !response.ok, let failure = response.error?.providerFailure { throw providerFailure(failure) }
        return try result(of: response)
    }

    /// `result(reportingProviderFailure:)` of a raw response envelope (the XPC transport).
    public nonisolated static func result(reportingProviderFailureInResponse raw: Data) throws -> CoreAPIV1.Result {
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw CoreError.undecodable(String(describing: error))
        }
        return try result(reportingProviderFailure: response)
    }

    /// The result in a raw response envelope, or the refusal it carries as `CoreError.failed` (for transports
    /// that carry the core's bytes, such as XPC).
    public nonisolated static func result(ofResponse raw: Data) throws -> CoreAPIV1.Result {
        try result(of: raw)
    }
}
