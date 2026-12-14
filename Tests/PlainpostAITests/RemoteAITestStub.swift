import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

/// Answers each request with the next queued reply (a JSON body, a server-sent event stream,
/// or a transport failure) and records what was sent. No request leaves the process.
final class RemoteAIStub: URLProtocol, @unchecked Sendable {
    private enum Reply {
        case body(status: Int, contentType: String, text: String)
        case failure(Error)
    }

    private static let lock = NSLock()
    nonisolated(unsafe) private static var queue: [Reply] = []
    nonisolated(unsafe) private static var recorded: [URLRequest] = []

    static var requests: [URLRequest] { lock.withLock { recorded } }

    static func reset() { lock.withLock { queue = []; recorded = [] } }

    static func enqueue(json: [String: Any], status: Int = 200) {
        let text = String(decoding: try! JSONSerialization.data(withJSONObject: json), as: UTF8.self)
        lock.withLock { queue.append(.body(status: status, contentType: "application/json", text: text)) }
    }

    /// A stream of `event:`/`data:` pairs, one per object, named by its "type".
    static func enqueue(events: [[String: Any]]) {
        let text = events.map { event -> String in
            let data = String(decoding: try! JSONSerialization.data(withJSONObject: event), as: UTF8.self)
            return "event: \(event["type"] as? String ?? "message")\ndata: \(data)\n\n"
        }.joined()
        lock.withLock { queue.append(.body(status: 200, contentType: "text/event-stream", text: text)) }
    }

    static func enqueue(failure: Error) {
        lock.withLock { queue.append(.failure(failure)) }
    }

    static func session() -> URLSession {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [RemoteAIStub.self]
        return URLSession(configuration: configuration)
    }

    static func provider(_ vendor: RemoteAIVendor, model: String = "test-model-\(UUID().uuidString)") -> RemoteAIProvider {
        RemoteAIProvider(vendor: vendor, configuration: RemoteAIConfiguration(apiKey: "sk-test", modelID: model),
                         session: session())
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        let reply = Self.lock.withLock { () -> Reply in
            Self.recorded.append(Self.materialized(request))
            return Self.queue.isEmpty ? .body(status: 500, contentType: "application/json", text: "{}") : Self.queue.removeFirst()
        }
        switch reply {
        case let .failure(error):
            client?.urlProtocol(self, didFailWithError: error)
        case let .body(status, contentType, text):
            let response = HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1",
                                           headerFields: ["Content-Type": contentType])!
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: Data(text.utf8))
            client?.urlProtocolDidFinishLoading(self)
        }
    }

    override func stopLoading() {}

    private static func materialized(_ request: URLRequest) -> URLRequest {
        guard request.httpBody == nil, let stream = request.httpBodyStream else { return request }
        stream.open(); defer { stream.close() }
        var data = Data(); var buffer = [UInt8](repeating: 0, count: 4096)
        while stream.hasBytesAvailable { let n = stream.read(&buffer, maxLength: buffer.count); if n <= 0 { break }; data.append(contentsOf: buffer.prefix(n)) }
        var copy = request; copy.httpBody = data; return copy
    }
}

extension URLRequest {
    func remoteJSONBody() throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(httpBody)) as? [String: Any])
    }
}

/// The reason a call failed with, or a test failure if it didn't fail that way.
func remoteFailure(_ work: () async throws -> Void, file: StaticString = #filePath, line: UInt = #line) async -> RemoteAIError? {
    do {
        try await work()
        XCTFail("expected a failure", file: file, line: line)
    } catch let error as RemoteAIError {
        return error
    } catch {
        XCTFail("unexpected \(error)", file: file, line: line)
    }
    return nil
}
