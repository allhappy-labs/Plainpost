import XCTest
@testable import PlainpostUI

final class UnsubscribeClientTests: XCTestCase {
    private let url = URL(string: "https://lists.example.com/u?id=42")!

    func testTwoHundredIsSuccess() async {
        for status in [200, 202, 204, 299] {
            let transport = FakeUnsubscribeTransport(result: .success(status))
            let outcome = await UnsubscribeClient(transport: transport).postOneClick(url)
            XCTAssertEqual(outcome, .unsubscribed, "status \(status)")
        }
        for status in [400, 404, 500, 199] {
            let transport = FakeUnsubscribeTransport(result: .success(status))
            let outcome = await UnsubscribeClient(transport: transport).postOneClick(url)
            XCTAssertEqual(outcome, .failed, "status \(status)")
        }
    }

    func testRedirectIsAFailure() async {
        for status in [301, 302, 303, 307, 308] {
            let transport = FakeUnsubscribeTransport(result: .success(status))
            let outcome = await UnsubscribeClient(transport: transport).postOneClick(url)
            XCTAssertEqual(outcome, .failed, "status \(status)")
            XCTAssertEqual(transport.requests.count, 1, "a redirect is never followed")
        }
    }

    func testTimeoutIsAFailure() async {
        let transport = FakeUnsubscribeTransport(result: .failure(URLError(.timedOut)))
        let outcome = await UnsubscribeClient(transport: transport).postOneClick(url)

        XCTAssertEqual(outcome, .failed)
        XCTAssertEqual(transport.requests.first?.timeoutInterval, 15)
    }

    func testHTTPURLIsNeverPosted() async {
        let transport = FakeUnsubscribeTransport(result: .success(200))
        for value in ["http://lists.example.com/u", "mailto:leave@lists.example.com", "ftp://lists.example.com/u"] {
            let outcome = await UnsubscribeClient(transport: transport).postOneClick(URL(string: value)!)
            XCTAssertEqual(outcome, .failed, value)
        }
        XCTAssertTrue(transport.requests.isEmpty)
    }

    func testBodyAndContentType() async throws {
        let transport = FakeUnsubscribeTransport(result: .success(200))
        _ = await UnsubscribeClient(transport: transport).postOneClick(url)

        let request = try XCTUnwrap(transport.requests.first)
        XCTAssertEqual(request.url, url)
        XCTAssertEqual(request.httpMethod, "POST")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Content-Type"), "application/x-www-form-urlencoded")
        XCTAssertEqual(request.httpBody, Data("List-Unsubscribe=One-Click".utf8))
        XCTAssertFalse(request.httpShouldHandleCookies)
    }

    /// The real session and its redirect-blocking delegate: a 302 completes the task with the
    /// 302, the Location is never requested, and the outcome is a failure.
    func testRealSessionNeverFollowsARedirect() async {
        RedirectingURLProtocol.reset()
        let configuration = URLSessionUnsubscribeTransport.configuration()
        configuration.protocolClasses = [RedirectingURLProtocol.self]
        let client = UnsubscribeClient(transport: URLSessionUnsubscribeTransport(configuration: configuration))

        let outcome = await client.postOneClick(url)

        XCTAssertEqual(outcome, .failed)
        XCTAssertEqual(RedirectingURLProtocol.requestedURLs, [url], "exactly one request; the redirect is not followed")
    }

    func testSessionIsEphemeralWithoutCookies() {
        let configuration = URLSessionUnsubscribeTransport.configuration()

        XCTAssertNil(configuration.httpCookieStorage)
        XCTAssertFalse(configuration.httpShouldSetCookies)
        XCTAssertEqual(configuration.httpCookieAcceptPolicy, .never)
        XCTAssertNil(configuration.urlCache)
        XCTAssertEqual(configuration.timeoutIntervalForRequest, 15)
    }
}

private final class FakeUnsubscribeTransport: UnsubscribeTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [URLRequest] = []
    private let result: Result<Int, Error>

    init(result: Result<Int, Error>) {
        self.result = result
    }

    var requests: [URLRequest] {
        lock.withLock { recorded }
    }

    func statusCode(for request: URLRequest) async throws -> Int {
        lock.withLock { recorded.append(request) }
        return try result.get()
    }
}

/// Answers every request with a 302 to another https URL, through the protocol client's
/// redirect path so the session's delegate decides whether to follow it.
private final class RedirectingURLProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var recorded: [URL] = []

    static var requestedURLs: [URL] { lock.withLock { recorded } }
    static func reset() { lock.withLock { recorded = [] } }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        guard let url = request.url else { return }
        Self.lock.withLock { Self.recorded.append(url) }
        let target = URL(string: "https://elsewhere.example.com/followed")!
        let response = HTTPURLResponse(url: url, statusCode: 302, httpVersion: "HTTP/1.1", headerFields: ["Location": target.absoluteString])!
        client?.urlProtocol(self, wasRedirectedTo: URLRequest(url: target), redirectResponse: response)
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocolDidFinishLoading(self)
    }

    override func stopLoading() {}
}
