@testable import Parley
import SwiftUI
import XCTest

/// Records every request URLSession.shared makes and fails it, so nothing reaches the network.
final class RecordingURLProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var recorded: [URL] = []
    static var urls: [URL] { lock.withLock { recorded } }
    static func reset() { lock.withLock { recorded = [] } }

    override class func canInit(with request: URLRequest) -> Bool {
        if let url = request.url { lock.withLock { recorded.append(url) } }
        return true
    }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() { client?.urlProtocol(self, didFailWithError: URLError(.notConnectedToInternet)) }
    override func stopLoading() {}
}

@MainActor
final class ParleyRemoteImageTests: XCTestCase {
    override func setUp() { RecordingURLProtocol.reset(); URLProtocol.registerClass(RecordingURLProtocol.self) }
    override func tearDown() { URLProtocol.unregisterClass(RecordingURLProtocol.self) }

    /// Mail text can make the model write a tracking image. The reply never fetches it.
    func testARemoteImageInAReplyIsNeverFetched() async throws {
        let view = ParleyAssistantText(text: "Here: ![Pixel](https://tracker.example.com/p.png) and ![](http://tracker.example.com/q.gif)",
                                       isStreaming: false)
            .frame(width: 360, height: 300)
        #if os(macOS)
        let host = NSHostingView(rootView: view)
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 360, height: 300), styleMask: [.borderless],
                              backing: .buffered, defer: false)
        window.contentView = host
        window.orderFrontRegardless()
        host.layoutSubtreeIfNeeded()
        defer { window.orderOut(nil) }
        #else
        let host = UIHostingController(rootView: view)
        host.view.frame = CGRect(x: 0, y: 0, width: 360, height: 300)
        host.view.layoutIfNeeded()
        #endif
        for _ in 0..<50 { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(RecordingURLProtocol.urls.filter { $0.host == "tracker.example.com" }, [])
    }

    func testABlockedImageShowsItsAltText() {
        let renderer = ImageRenderer(content: ParleyBlockedImage(alternativeText: "Pixel").frame(width: 200))
        renderer.proposedSize = ProposedViewSize(width: 200, height: nil)
        XCTAssertGreaterThan(renderer.cgImage?.height ?? 0, 0)
        XCTAssertEqual(ParleyBlockedImage(alternativeText: "Pixel").label, "Pixel")
        XCTAssertEqual(ParleyBlockedImage(alternativeText: nil).label, "Image")
        XCTAssertEqual(ParleyBlockedImage(alternativeText: "  ").label, "Image")
    }
}
