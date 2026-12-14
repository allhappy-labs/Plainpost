import Foundation

enum UnsubscribeOutcome: Equatable {
    case unsubscribed, failed
}

protocol UnsubscribeHTTPClient: Sendable {
    func postOneClick(_ url: URL) async -> UnsubscribeOutcome
}

/// Sends one request and returns the response's status code, without following redirects.
protocol UnsubscribeTransport: Sendable {
    func statusCode(for request: URLRequest) async throws -> Int
}

/// The RFC 8058 one-click unsubscribe: a POST of `List-Unsubscribe=One-Click` to the
/// message's https link. Only https is ever posted to, a redirect is never followed, and any
/// 2xx answer counts as unsubscribed; anything else, including a timeout, is a failure.
struct UnsubscribeClient: UnsubscribeHTTPClient {
    static let timeout: TimeInterval = 15

    private let transport: any UnsubscribeTransport

    init(transport: any UnsubscribeTransport = URLSessionUnsubscribeTransport()) {
        self.transport = transport
    }

    func postOneClick(_ url: URL) async -> UnsubscribeOutcome {
        guard url.scheme?.lowercased() == "https", url.host?.isEmpty == false else { return .failed }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: Self.timeout)
        request.httpMethod = "POST"
        request.httpShouldHandleCookies = false
        request.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        request.httpBody = Data("List-Unsubscribe=One-Click".utf8)
        guard let status = try? await transport.statusCode(for: request) else { return .failed }
        return (200..<300).contains(status) ? .unsubscribed : .failed
    }
}

/// An ephemeral session that keeps no cookies or cache and hands a redirect back as the
/// response (its 3xx status) instead of following it.
final class URLSessionUnsubscribeTransport: NSObject, UnsubscribeTransport, @unchecked Sendable {
    private let session: URLSession

    /// `configuration` is `configuration()` in the app; tests add a stub protocol to it.
    init(configuration: URLSessionConfiguration = URLSessionUnsubscribeTransport.configuration()) {
        session = URLSession(configuration: configuration, delegate: RedirectBlockingDelegate(), delegateQueue: nil)
        super.init()
    }

    static func configuration() -> URLSessionConfiguration {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.httpCookieAcceptPolicy = .never
        configuration.urlCache = nil
        configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
        configuration.timeoutIntervalForRequest = UnsubscribeClient.timeout
        configuration.timeoutIntervalForResource = UnsubscribeClient.timeout
        return configuration
    }

    func statusCode(for request: URLRequest) async throws -> Int {
        let (_, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        return http.statusCode
    }
}
