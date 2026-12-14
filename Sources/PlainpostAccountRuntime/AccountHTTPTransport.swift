import Foundation
import PlainpostAccountProtocol
#if canImport(Security)
import Security
#endif

public struct AccountHTTPResponse: Sendable {
    public let statusCode: Int
    public let headers: [String: String]
    public let body: Data

    public init(statusCode: Int, headers: [String: String], body: Data) {
        self.statusCode = statusCode
        self.headers = headers
        self.body = body
    }
}

/// The HTTP transport for Plainpost's server (the Central link routes).
public protocol AccountHTTPTransport: Sendable {
    func send(_ request: URLRequest) async throws -> AccountHTTPResponse
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> AccountHTTPResponse
}

public extension AccountHTTPTransport {
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> AccountHTTPResponse {
        let response = try await send(request)
        guard response.body.count <= maximumResponseBytes else { throw AccountRuntimeError.transportFailure }
        return response
    }
}

public enum AccountRandom {
    /// Cryptographically secure random bytes.
    public static func secure(_ count: Int) throws -> Data {
        var data = Data(count: count)
        let status = data.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, count, $0.baseAddress!) }
        guard status == errSecSuccess else { throw AccountRuntimeError.cryptographicFailure }
        return data
    }
}
