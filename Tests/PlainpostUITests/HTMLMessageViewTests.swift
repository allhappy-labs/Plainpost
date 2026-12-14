import SwiftUI
import WebKit
import Network
import PlainpostCore
import XCTest
#if os(macOS)
import AppKit

private final class TrackingScrollView: NSScrollView {
    private(set) var receivedWheelEvent = false

    override func scrollWheel(with event: NSEvent) {
        receivedWheelEvent = true
    }
}
#endif
@testable import PlainpostUI

final class HTMLMessageViewTests: XCTestCase {
    /// An HTML email reads at the Mac reader's one body size, the plain-text body's 15/1.5.
    func testMacHTMLBodyUsesTheReaderBodyTypeScale() {
        let document = HTMLMessageDocument.document(html: "<p>Hello</p>", allowsRemoteContent: false)
        #if os(macOS)
        XCTAssertTrue(document.contains("font-size: 15px;"))
        XCTAssertTrue(document.contains("line-height: 1.5;"))
        #else
        XCTAssertTrue(document.contains("font-size: 16px;"))
        XCTAssertTrue(document.contains("line-height: 1.62;"))
        #endif
    }

    @MainActor
    func testCoordinatorCoalescesTwentyChangesToOneActiveAndLatestPending() async throws {
        let preparation = GatedHTMLPreparation()
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: .constant(180), prepareDocument: preparation.start
        )
        let webView = RecordingHTMLWebView()
        coordinator.load(html: "<p>Initial</p>", allowsRemoteContent: true, in: webView)
        let firstOwner = try XCTUnwrap(coordinator.preparationTask)
        for index in 1...20 {
            coordinator.load(
                html: "<p>Selection \(index)</p><img src=\"https://example.com/image.png\">",
                allowsRemoteContent: index.isMultiple(of: 3),
                colorScheme: index.isMultiple(of: 2) ? .dark : .light,
                in: webView
            )
        }
        XCTAssertEqual(preparation.inputs.count, 1, "Pending selections must not start parses")
        XCTAssertEqual(preparation.maximumActive, 1)
        preparation.releaseFirst()
        await firstOwner.value
        await coordinator.preparationTask?.value

        XCTAssertEqual(preparation.inputs.count, 2, "Only first and latest input may be prepared")
        XCTAssertEqual(preparation.maximumActive, 1)
        XCTAssertEqual(preparation.inputs.last?.html, "<p>Selection 20</p><img src=\"https://example.com/image.png\">")
        XCTAssertEqual(webView.documents.count, 1)
        let document = try XCTUnwrap(webView.documents.last)
        XCTAssertTrue(document.contains("Selection 20"))
        XCTAssertTrue(document.contains("<meta name=\"plainpost-appearance\" content=\"dark\">"))
        XCTAssertTrue(document.contains("data-mail-remote-src=\"https://example.com/image.png\""))
        XCTAssertFalse(document.contains("<img src=\"https://example.com/image.png\""))
        XCTAssertTrue(document.contains("script-src 'none'"))

        // Same HTML with an explicit load-once policy change must prepare again.
        coordinator.load(html: preparation.inputs.last!.html, allowsRemoteContent: true, colorScheme: .dark, in: webView)
        await coordinator.preparationTask?.value
        XCTAssertEqual(preparation.inputs.count, 3)
        XCTAssertTrue(webView.documents.last!.contains("<img src=\"plainpost-image:https://example.com/image.png\""))
        Self.dismantle(webView, coordinator: coordinator)
    }

    @MainActor
    func testDismantleDropsPendingClosesAdmissionAndPreventsLatePublication() async throws {
        let preparation = GatedHTMLPreparation()
        let coordinator = HTMLMessageView.Coordinator(contentHeight: .constant(180), prepareDocument: preparation.start)
        let webView = RecordingHTMLWebView()
        coordinator.load(html: "<p>Active</p>", allowsRemoteContent: false, in: webView)
        let owner = try XCTUnwrap(coordinator.preparationTask)
        coordinator.load(html: "<p>Pending</p>", allowsRemoteContent: false, in: webView)
        Self.dismantle(webView, coordinator: coordinator)
        coordinator.load(html: "<p>After teardown</p>", allowsRemoteContent: true, in: webView)
        XCTAssertEqual(preparation.inputs.map(\.html), ["<p>Active</p>"])
        preparation.releaseFirst()
        await owner.value
        await coordinator.preparationTask?.value
        XCTAssertTrue(webView.documents.isEmpty)
        XCTAssertEqual(preparation.inputs.map(\.html), ["<p>Active</p>"])
    }

    @MainActor
    func testDismantleReleasesCoordinatorAndWebViewWhilePreparationIsHeld() async throws {
        let preparation = GatedHTMLPreparation()
        let references = HTMLLifetimeReferences()
        let owner = try autoreleasepool {
            var coordinator: HTMLMessageView.Coordinator? = HTMLMessageView.Coordinator(
                contentHeight: .constant(180), prepareDocument: preparation.start
            )
            references.coordinator = coordinator
            let webView = HTMLMessageView.makeWebView(coordinator: coordinator!)
            references.webView = webView
            coordinator!.load(html: "<p>Held</p>", allowsRemoteContent: false, in: webView)
            let owner = try XCTUnwrap(coordinator!.preparationTask)
            coordinator!.load(html: "<p>Pending</p>", allowsRemoteContent: false, in: webView)
            Self.dismantle(webView, coordinator: coordinator!)
            coordinator = nil
            // The still-live WebKit content controller must no longer own the coordinator.
            XCTAssertNil(references.coordinator)
            return owner
        }
        #if os(iOS)
        // UIKit lets the web view go on the next turn of the run loop.
        for _ in 0..<20 where references.webView != nil { try await Task.sleep(for: .milliseconds(50)) }
        #endif
        XCTAssertNil(references.webView)
        preparation.releaseFirst()
        await owner.value
        XCTAssertEqual(preparation.inputs.count, 1)
    }

    func testLargeSyntheticNewsletterPreparationProfile() {
        let html = Self.largeNewsletter
        var samples: [[String: Any]] = []
        for allowsRemoteContent in [false, true] {
            for index in 0..<5 {
                let start = ContinuousClock.now
                let document = HTMLMessageDocument.document(
                    html: html, allowsRemoteContent: allowsRemoteContent,
                    colorScheme: index.isMultiple(of: 2) ? .light : .dark
                )
                let elapsed = start.duration(to: .now)
                XCTAssertTrue(document.contains("Newsletter finish"))
                XCTAssertTrue(document.contains("script-src 'none'"))
                XCTAssertEqual(document.contains("data-mail-remote-src="), !allowsRemoteContent)
                samples.append([
                    "remote_content": allowsRemoteContent, "input_bytes": html.utf8.count,
                    "output_bytes": document.utf8.count,
                    "seconds": Double(elapsed.components.seconds) + Double(elapsed.components.attoseconds) / 1e18
                ])
            }
        }
        let data = try! JSONSerialization.data(withJSONObject: samples, options: [.sortedKeys])
        print("TASK10_NEWSLETTER_PREPARATION " + String(decoding: data, as: UTF8.self))
    }

    /// Waits on the coordinator's own load signal, not a wall-clock budget (#94): the page's height observer runs
    /// at document end, so the coordinator's first height report says the document is parsed and rendered, however
    /// long a loaded machine (a suspended web content process) takes to get there. A budget failed this test in
    /// whole shared runs and passed alone in about 15 s.
    @MainActor
    func testLargeSyntheticNewsletterLoadsThroughCoordinatorInWebKit() async throws {
        let measured = FirstHeightReport()
        let coordinator = HTMLMessageView.Coordinator(contentHeight: measured.binding)
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        defer { Self.dismantle(webView, coordinator: coordinator) }
        let html = Self.largeNewsletter
        let start = ContinuousClock.now
        coordinator.load(html: html, allowsRemoteContent: false, colorScheme: .dark, in: webView)
        await measured.firstReport()
        let text = try await webView.evaluate("document.body.lastElementChild?.textContent || ''") as? String
        XCTAssertEqual(text, "Newsletter finish")
        let remoteSource = try await webView.evaluate("document.querySelector('img').getAttribute('src')")
        XCTAssertTrue(remoteSource is NSNull)
        let elapsed = start.duration(to: .now)
#if os(macOS)
        let platform = "macOS-WebKit"
#else
        let platform = "iOS-WebKit"
#endif
        print("TASK10_NEWSLETTER_WEBKIT platform=\(platform) input_bytes=\(html.utf8.count) seconds=\(Double(elapsed.components.seconds) + Double(elapsed.components.attoseconds) / 1e18)")
    }

    private static var largeNewsletter: String {
        "<html><head><style>.row { background-image: url(https://example.com/background.jpg); }</style></head><body>"
        + String(repeating: "<section class=\"row\"><h2>Newsletter article</h2><p>Public synthetic newsletter content for preparation profiling.</p><img src=\"https://example.com/image.png\" srcset=\"https://example.com/image2.png 2x\"></section>", count: 6_000)
        + "<p>Newsletter finish</p></body></html>"
    }

    @MainActor
    private static func dismantle(_ webView: WKWebView, coordinator: HTMLMessageView.Coordinator) {
#if os(macOS)
        HTMLMessageView.dismantleNSView(webView, coordinator: coordinator)
#else
        HTMLMessageView.dismantleUIView(webView, coordinator: coordinator)
#endif
    }

    @MainActor
    func testActivatedExternalLinkCallsCallbackAndCancelsNavigation() {
        var contentHeight: CGFloat = 180
        var openedURLs: [URL] = []
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 }),
            onExternalURL: { openedURLs.append($0) }
        )
        let url = URL(string: "https://example.com/receipt")!

        let policy = coordinator.externalLinkPolicy(for: url)

        XCTAssertEqual(policy, .cancel)
        XCTAssertEqual(openedURLs, [url])
    }

    func testBlockedPolicyGovernsFragmentsAndLeadingDocumentTags() throws {
        // These inputs remain accepted Core HTML, including real tag attributes
        // containing tag-looking text. The generated policy must precede content.
        let inputs = [
            "<header>Letter</header><img src=http://127.0.0.1:1/pixel>",
            "<html-prefix>Letter</html-prefix><img src=http://127.0.0.1:1/pixel>",
            "<head-prefix>Letter</head-prefix><img src=http://127.0.0.1:1/pixel>",
            "<!doctype html><HTML lang='en' title='> <head>'><HEAD title=\"> <html>\"></HEAD><body><img src=http://127.0.0.1:1/pixel></body></HTML>",
            "<html title=\"> <head>\"><body><img src=http://127.0.0.1:1/pixel></body></html>",
            "<body><img src=http://127.0.0.1:1/pixel><head></head></body>"
        ]
        for input in inputs {
            let safeHTML = try XCTUnwrap(EmailBodyRenderer.render(.html(input)).safeHTML)
            let document = HTMLMessageDocument.document(html: safeHTML, allowsRemoteContent: false)
            let policy = try XCTUnwrap(document.range(of: "img-src data: cid:"), input)
            let image = try XCTUnwrap(document.range(of: "<img"), input)
            XCTAssertLessThan(policy.lowerBound, image.lowerBound, input)
            XCTAssertFalse(document.contains("img-src http: https:"), input)
            XCTAssertTrue(document.contains("script-src 'none'"), input)
        }
    }

    @MainActor
    func testBlockedUnquotedAndHeaderImagesNeverReachOwnedLoopback() async throws {
        let receiver = try HTMLLoopbackReceiver()
        defer { receiver.stop() }
        await fulfillment(of: [receiver.ready], timeout: 5)
        let port = try XCTUnwrap(receiver.port, receiver.failureDescription)
        // A decoded image and a recorded GET acknowledge that this exact private
        // WebKit path can reach the owned receiver before any negative assertion.
        let allowed = "http://127.0.0.1:\(port)/allowed"
        let positive = try await completedPage(html: "<img src=\(allowed)>", allowsRemoteContent: true)
        XCTAssertEqual(positive.loadedImages, 1)
        XCTAssertEqual(receiver.requests(for: "/allowed"), 1)

        let forms: [(String, (String) -> String)] = [
            ("fragment", { "<img src=\($0)>" }),
            ("header", { "<header>Letter</header><img src=\($0)>" }),
            ("full", { "<!doctype html><html><head></head><body><img src=\($0)></body></html>" }),
            ("quoted-attributes", { "<html title='> <head>'><head title=\"> <html>\"></head><body><img src=\($0)></body></html>" })
        ]
        for (name, form) in forms {
            let path = "/blocked-\(name)"
            let page = try await completedPage(
                html: form("http://127.0.0.1:\(port)\(path)"), allowsRemoteContent: false
            )
            XCTAssertEqual(page.loadedImages, 0, name)
            XCTAssertEqual(receiver.requests(for: path), 0, name)
            print("FINAL_HTML_LOOPBACK case=\(name) page_complete=true images_complete=true requests=\(receiver.requests(for: path)) loaded_images=\(page.loadedImages)")
        }
        print("FINAL_HTML_LOOPBACK positive_control_requests=\(receiver.requests(for: "/allowed"))")
    }

    @MainActor
    func testBlockedQuotedCSSAndSrcsetKeepDataContentAndLoadOnceWorks() async throws {
        let receiver = try HTMLLoopbackReceiver()
        defer { receiver.stop() }
        await fulfillment(of: [receiver.ready], timeout: 5)
        let port = try XCTUnwrap(receiver.port, receiver.failureDescription)
        let remote = "http://127.0.0.1:\(port)/blocked-variants"
        let dataImage = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
        let html = """
        <header>Letter</header>
        <img src="\(remote)">
        <img srcset="\(remote) 1x">
        <div style="background-image: url(\(remote))">Background</div>
        <img src="\(dataImage)">
        """
        let blocked = try await completedPage(html: html, allowsRemoteContent: false)
        XCTAssertEqual(blocked.loadedImages, 1, "The explicitly permitted data image still renders")
        XCTAssertEqual(receiver.requests(for: "/blocked-variants"), 0)
        let safeHTML = try XCTUnwrap(EmailBodyRenderer.render(.html(html)).safeHTML)
        let loadOnce = HTMLMessageDocument.loadOnceDocument(html: safeHTML)
        XCTAssertTrue(loadOnce.contains("img-src http: https: data: cid:"))
        XCTAssertTrue(HTMLMessageDocument.document(html: "<img src=cid:part>", allowsRemoteContent: false).contains("img-src data: cid:"))
        let allowed = try await completedPage(html: "<img src=\(remote)>", allowsRemoteContent: true)
        XCTAssertEqual(allowed.loadedImages, 1)
        XCTAssertEqual(receiver.requests(for: "/blocked-variants"), 1)
        print("FINAL_HTML_LOOPBACK quoted_css_srcset_blocked=true data_image_loaded=true load_once_requests=1")
    }

    @MainActor
    func testShownRemoteImageLoadsWhenItsSiteKeepsItToItsOwnPages() async throws {
        let receiver = try HTMLLoopbackReceiver()
        defer { receiver.stop() }
        await fulfillment(of: [receiver.ready], timeout: 5)
        let port = try XCTUnwrap(receiver.port, receiver.failureDescription)
        // Shown https images are routed this way; the loopback receiver speaks only http.
        let html = """
        <img src="plainpost-image:http://127.0.0.1:\(port)/same-origin-quoted" width="20" height="20">
        <img src=plainpost-image:http://127.0.0.1:\(port)/same-origin-unquoted width="20" height="20">
        """

        let page = try await completedPage(document: HTMLMessageDocument.document(html: html, allowsRemoteContent: true))

        XCTAssertEqual(page.loadedImages, 2, "WebKit drew its broken-image glyph in place of the images")
        XCTAssertEqual(receiver.requests(for: "/same-origin-quoted"), 1)
        XCTAssertEqual(receiver.requests(for: "/same-origin-unquoted"), 1)
    }

    /// App Transport Security keeps the app's own requests off cleartext http, so the handler
    /// could never fetch an http image; WebKit loads those, as its web content may.
    func testShownHTTPImageStaysWithWebKit() {
        let document = HTMLMessageDocument.document(
            html: "<img src=\"http://example.com/banner.png\"><img src=https://example.com/icon.png>",
            allowsRemoteContent: true
        )

        XCTAssertTrue(document.contains("<img src=\"http://example.com/banner.png\""))
        XCTAssertTrue(document.contains("<img src=plainpost-image:https://example.com/icon.png"))
    }

    @MainActor
    func testAnImageThatFailsToLoadIsHiddenRatherThanDrawnBroken() async throws {
        let receiver = try HTMLLoopbackReceiver()
        defer { receiver.stop() }
        await fulfillment(of: [receiver.ready], timeout: 5)
        let port = try XCTUnwrap(receiver.port, receiver.failureDescription)
        // Kaffeemacher's review request names its home page as its logo.
        let html = """
        <img src="http://127.0.0.1:\(port)/web-page" width="160">
        <img src="http://127.0.0.1:\(port)/image.gif" width="20" height="20">
        """

        let page = try await completedPage(html: html, allowsRemoteContent: true)

        XCTAssertEqual(page.loadedImages, 1)
        XCTAssertEqual(page.shownImages, 1, "WebKit drew its broken-image glyph for the web page")
    }

    private struct CompletedHTMLPage {
        let loadedImages: Int
        let shownImages: Int
    }

    @MainActor
    private func completedPage(html: String, allowsRemoteContent: Bool) async throws -> CompletedHTMLPage {
        let safeHTML = try XCTUnwrap(EmailBodyRenderer.render(.html(html)).safeHTML)
        return try await completedPage { coordinator, webView in
            coordinator.load(html: safeHTML, allowsRemoteContent: allowsRemoteContent, in: webView)
        }
    }

    @MainActor
    private func completedPage(document: String) async throws -> CompletedHTMLPage {
        try await completedPage { _, webView in webView.loadHTMLString(document, baseURL: nil) }
    }

    @MainActor
    private func completedPage(
        loading load: (HTMLMessageView.Coordinator, WKWebView) -> Void
    ) async throws -> CompletedHTMLPage {
        let coordinator = HTMLMessageView.Coordinator(contentHeight: .constant(180))
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        let completion = HTMLPageCompletion()
        webView.navigationDelegate = completion
        defer { Self.dismantle(webView, coordinator: coordinator) }
        load(coordinator, webView)
        await fulfillment(of: [completion.finished], timeout: 15)
        if let error = completion.error { throw error }
        let ready = try await webView.evaluate("document.readyState") as? String
        let allImagesComplete = try await webView.evaluate("Array.from(document.images).every(image => image.complete)") as? Bool
        XCTAssertEqual(ready, "complete", "Navigation must acknowledge finished page loading")
        XCTAssertEqual(allImagesComplete, true, "Every image must acknowledge load or error before checking requests")
        let count = try await webView.evaluate("Array.from(document.images).filter(image => image.naturalWidth > 0).length") as? Int
        let shown = try await webView.evaluate("Array.from(document.images).filter(image => getComputedStyle(image).display !== 'none').length") as? Int
        return CompletedHTMLPage(loadedImages: try XCTUnwrap(count), shownImages: try XCTUnwrap(shown))
    }

    func testDefaultBlockedDocumentKeepsRemoteImageSourceInert() {
        let document = HTMLMessageDocument.document(
            html: "<img src=\"https://example.com/tracker.png\">",
            allowsRemoteContent: false
        )

        XCTAssertTrue(document.contains("data-mail-remote-src=\"https://example.com/tracker.png\""))
        XCTAssertFalse(document.contains("<img src=\"https://example.com/tracker.png\""))
    }

    func testLoadOnceDocumentRetainsCSPAndScriptsDisabled() {
        let document = HTMLMessageDocument.loadOnceDocument(
            html: "<p>Receipt</p><img src=\"https://example.com/receipt.png\">"
        )

        XCTAssertTrue(document.contains("img-src http: https: data: cid:"))
        XCTAssertTrue(document.contains("script-src 'none'"))
        XCTAssertTrue(document.contains("<img src=\"plainpost-image:https://example.com/receipt.png\""))
    }

    func testBlockedDocumentMakesRemoteResourcesInertUntilRequested() {
        let document = HTMLMessageDocument.document(
            html: "<html><head><style>p { background-image: url(https://example.com/background.jpg); }</style></head><body><img src=\"https://example.com/image.jpg\"></body></html>",
            allowsRemoteContent: false
        )

        XCTAssertTrue(document.contains("style-src 'unsafe-inline'"))
        XCTAssertTrue(document.contains("img-src data: cid:"))
        XCTAssertTrue(document.contains("data-mail-remote-src=\"https://example.com/image.jpg\""))
        XCTAssertFalse(document.contains("<img src=\"https://example.com/image.jpg\""))
        XCTAssertFalse(document.contains("url(https://example.com/background.jpg)"))
    }

    func testEnabledDocumentAllowsRemoteImagesAndKeepsScriptsDisabled() {
        let document = HTMLMessageDocument.document(
            html: "<p>Listing</p><img src=\"https://example.com/image.jpg\">",
            allowsRemoteContent: true
        )

        XCTAssertTrue(document.contains("img-src http: https: data: cid:"))
        XCTAssertTrue(document.contains("script-src 'none'"))
        XCTAssertTrue(document.contains("<body><p>Listing</p>"))
    }

    func testDocumentProvidesReadableLightAndDarkThemeDefaults() {
        let light = HTMLMessageDocument.document(
            html: "<h1>Letter</h1><p>Hello</p>",
            allowsRemoteContent: false,
            colorScheme: .light
        )
        let dark = HTMLMessageDocument.document(
            html: "<h1>Letter</h1><p>Hello</p>",
            allowsRemoteContent: false,
            colorScheme: .dark
        )

        // Both lay the email out in light colours; dark mode recolours it once loaded.
        for document in [light, dark] {
            XCTAssertTrue(document.contains("color-scheme: light"))
            XCTAssertTrue(document.contains("--plainpost-surface: #FFFFFF"))
        }
        XCTAssertTrue(light.contains("<meta name=\"plainpost-appearance\" content=\"light\">"))
        XCTAssertTrue(dark.contains("<meta name=\"plainpost-appearance\" content=\"dark\">"))
        XCTAssertTrue(dark.contains("Atkinson Hyperlegible"))
        XCTAssertTrue(dark.contains("font-family: Charter"))
    }

    @MainActor
    func testCoordinatorKeepsMessageContentWhenRemoteImagesAreEnabled() async throws {
        let receiver = try HTMLLoopbackReceiver()
        defer { receiver.stop() }
        await fulfillment(of: [receiver.ready], timeout: 5)
        let port = try XCTUnwrap(receiver.port, receiver.failureDescription)
        let imageURL = "http://127.0.0.1:\(port)/coordinator-policy-change"
        var contentHeight: CGFloat = 180
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(
                get: { contentHeight },
                set: { contentHeight = $0 }
            )
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        defer { Self.dismantle(webView, coordinator: coordinator) }
        let html = "<main><h1>Property alert</h1><img src=\"\(imageURL)\"></main>"

        coordinator.load(html: html, allowsRemoteContent: false, in: webView)
        try await waitForText("Property alert", in: webView)
        try await waitForAttribute(
            "data-mail-remote-src",
            containing: imageURL,
            in: webView
        )

        let completion = HTMLPageCompletion()
        webView.navigationDelegate = completion
        coordinator.load(html: html, allowsRemoteContent: true, in: webView)
        await fulfillment(of: [completion.finished], timeout: 15)
        if let error = completion.error { throw error }
        try await waitForAttribute(
            "src",
            containing: imageURL,
            in: webView
        )
        try await waitForText("Property alert", in: webView)
        let imageComplete = try await webView.evaluate("document.querySelector('img').complete && document.querySelector('img').naturalWidth > 0") as? Bool
        XCTAssertEqual(imageComplete, true)
        XCTAssertEqual(receiver.requests(for: "/coordinator-policy-change"), 1)
    }

    @MainActor
    func testCoordinatorAppliesDarkReaderDefaultsInWebKit() async throws {
        var contentHeight: CGFloat = 180
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(
                get: { contentHeight },
                set: { contentHeight = $0 }
            )
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)

        coordinator.load(
            html: "<h1>Reader heading</h1><p>Reader body</p>",
            allowsRemoteContent: false,
            colorScheme: .dark,
            in: webView
        )
        try await waitForText("Reader body", in: webView)

        let background = try await webView.evaluate(
            "getComputedStyle(document.body).backgroundColor"
        ) as? String
        let foreground = try await webView.evaluate(
            "getComputedStyle(document.body).color"
        ) as? String
        let headingFont = try await webView.evaluate(
            "getComputedStyle(document.querySelector('h1')).fontFamily"
        ) as? String

        XCTAssertLessThan(try Self.brightness(XCTUnwrap(background)), 60, "dark mode darkens the reader's white page")
        XCTAssertGreaterThan(try Self.brightness(XCTUnwrap(foreground)), 150, "and lightens its text")
        XCTAssertTrue(headingFont?.contains("Charter") == true)
    }

    /// An email that colours itself through a stylesheet (a white box, grey text) is
    /// recoloured as a whole: the box goes dark and its text stays readable on it.
    @MainActor
    func testDarkModeRecoloursAStylesheetStyledEmailReadably() async throws {
        var contentHeight: CGFloat = 180
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 })
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        webView.frame = CGRect(x: 0, y: 0, width: 390, height: 200)
        coordinator.load(
            html: """
            <html><head><style>.box{background:#ffffff}.greeting{color:#666666}</style></head>
            <body><table class="box"><tr><td><p class="greeting">Hello Oleh</p></td></tr></table></body></html>
            """,
            allowsRemoteContent: false,
            colorScheme: .dark,
            in: webView
        )
        try await waitForText("Hello Oleh", in: webView)
        try await Task.sleep(for: .milliseconds(200))
        let box = try await webView.evaluate("getComputedStyle(document.querySelector('.box')).backgroundColor") as? String
        let text = try await webView.evaluate("getComputedStyle(document.querySelector('.greeting')).color") as? String
        let boxBrightness = try Self.brightness(XCTUnwrap(box))
        XCTAssertLessThan(boxBrightness, 60, "the white box goes dark")
        XCTAssertGreaterThan(try Self.brightness(XCTUnwrap(text)) - boxBrightness, 65, "its text stays readable on it")
        Self.dismantle(webView, coordinator: coordinator)
    }

    /// A fixed-width email wider than the reader is scaled down to fit it, nothing cut off,
    /// and its reported height is the scaled one.
    @MainActor
    func testAWideEmailIsScaledToFitTheReader() async throws {
        var contentHeight: CGFloat = 120
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 })
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        webView.frame = CGRect(x: 0, y: 0, width: 390, height: 120)
        coordinator.load(
            html: "<table width=\"600\"><tr><td style=\"height:600px\">Wide newsletter</td></tr></table>",
            allowsRemoteContent: false,
            colorScheme: .light,
            in: webView
        )
        try await waitForText("Wide newsletter", in: webView)
        try await Task.sleep(for: .milliseconds(300))
        // Drawn at a fraction of the width it is laid out at.
        let scale = try await webView.evaluate(
            "document.querySelector('table').getBoundingClientRect().width / document.querySelector('table').offsetWidth"
        ) as? Double
        let fitted = try await webView.evaluate(
            "document.querySelector('table').getBoundingClientRect().right <= window.innerWidth + 1"
        ) as? Bool
        XCTAssertLessThan(try XCTUnwrap(scale), 1)
        XCTAssertEqual(fitted, true)
        XCTAssertLessThan(contentHeight, 600, "the reported height is the scaled email's")
        Self.dismantle(webView, coordinator: coordinator)
    }

    /// WebKit can lay a page out at a passing width (980 px before the view has its size, or a
    /// moment's zoom) and be back at the reader's width without a resize event. A fit taken
    /// then (as an image loads) took the scaling off, and the email stayed cut off on the right
    /// until it was opened again. Here the page reads 980 px wide for the length of one fit.
    @MainActor
    func testAFitTakenAtAPassingWidthIsFittedAgainToTheReader() async throws {
        var contentHeight: CGFloat = 120
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 })
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        webView.frame = CGRect(x: 0, y: 0, width: 390, height: 120)
        coordinator.load(
            html: "<table style=\"min-width:760px\"><tr><td style=\"height:600px\">Your consignment has arrived</td></tr></table>",
            allowsRemoteContent: false,
            colorScheme: .light,
            in: webView
        )
        try await waitForText("Your consignment has arrived", in: webView)
        try await Task.sleep(for: .milliseconds(300))
        _ = try await webView.evaluate(Self.fitAtAPassingWidth)
        try await Task.sleep(for: .milliseconds(500))
        let detail = try await webView.evaluate(
            "JSON.stringify({width: document.documentElement.clientWidth, fit: document.body.style.transform, right: document.querySelector('table').getBoundingClientRect().right})"
        ) as? String
        let fitted = try await webView.evaluate(
            "document.querySelector('table').getBoundingClientRect().right <= document.documentElement.clientWidth + 1"
        ) as? Bool
        XCTAssertEqual(fitted, true, detail ?? "")
        XCTAssertLessThan(contentHeight, 600, "the reported height is the fitted email's")
        Self.dismantle(webView, coordinator: coordinator)
    }

    /// The page reads 980 px wide while an image's load fits it, then its own width again,
    /// with no resize event in between.
    static let fitAtAPassingWidth = """
        (() => {
          const root = document.documentElement;
          for (const [target, name] of [[window, 'innerWidth'], [root, 'clientWidth']]) {
            Object.defineProperty(target, name, { get: () => 980, configurable: true });
          }
          window.dispatchEvent(new Event('load'));
          delete window.innerWidth;
          delete root.clientWidth;
          return document.body.style.transform === '';
        })()
        """

    /// A sender's own viewport (ABOUT YOU's `width=750`) doesn't replace the reader's: iOS laid
    /// the email out 750 px wide and zoomed it to the phone's width, while the reader took the
    /// unzoomed height, leaving the bottom half of the message blank.
    @MainActor
    func testASendersViewportDoesNotReplaceTheReaders() async throws {
        let html = """
        <!-- Preheader Start -->
        <!DOCTYPE html><html><head><meta name="viewport" content="width=750" /><META content='width=750' NAME=Viewport><meta name="format-detection" content="name=viewport"></head>
        <body><table width="600"><tr><td style="height:600px">Fixed-width newsletter</td></tr></table></body></html>
        """
        let document = HTMLMessageDocument.document(html: html, allowsRemoteContent: false)
        XCTAssertFalse(document.contains("width=750"), "the sender's viewport is dropped")
        XCTAssertTrue(document.contains(#"<meta name="viewport" content="width=device-width, initial-scale=1.0">"#))
        XCTAssertTrue(document.contains(#"<meta name="format-detection" content="name=viewport">"#), "other tags stay")

        var contentHeight: CGFloat = 120
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 })
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        webView.frame = CGRect(x: 0, y: 0, width: 390, height: 120)
        coordinator.load(html: html, allowsRemoteContent: false, colorScheme: .light, in: webView)
        try await waitForText("Fixed-width newsletter", in: webView)
        try await Task.sleep(for: .milliseconds(300))
        let layoutWidth = try await webView.evaluate("window.innerWidth") as? Double
        XCTAssertEqual(layoutWidth, 390, "laid out at the reader's width")
        XCTAssertLessThan(contentHeight, 600, "the reported height is the fitted email's")
        Self.dismantle(webView, coordinator: coordinator)
    }

    /// A page that renders nothing reports height 0, so the reader says "This message has no
    /// text." instead of drawing an empty card: Superhuman's reminder mail, whose only content is
    /// a button its own stylesheet hides under 480 px, and a hidden preheader with a tracking
    /// pixel. The same reminder in a wider reader, text, and a blocked remote image keep the card.
    @MainActor
    func testAPageThatRendersNothingReportsHeightZero() async throws {
        let reminder = """
        <head><style media="only screen and (max-width: 480px)" type="text/css">
        @media only screen and (max-width: 480px) { .mobile-invisible { display: none; } }
        </style></head>
        <body><div style="padding:1em 0;"><a class="btn mobile-invisible" href="https://example.com/go">Go to Superhuman ↗</a></div>
        <img src="https://example.com/open" alt="" width="1" height="1" border="0" style="height:1px !important;width:1px !important;"/></body>
        """
        let cases: [(name: String, html: String, width: CGFloat, blank: Bool)] = [
            ("the reminder on an iPhone", reminder, 390, true),
            ("the reminder in a wide reader", reminder, 800, false),
            ("a hidden preheader and a pixel", #"<div style="display:none">Preheader</div><img src="https://example.com/o.gif" width="1" height="1">"#, 390, true),
            ("text", "<p>Hello</p>", 390, false),
            ("a blocked remote image", #"<img src="https://example.com/banner.png">"#, 390, false),
        ]
        for testCase in cases {
            var contentHeight: CGFloat = 120
            let coordinator = HTMLMessageView.Coordinator(
                contentHeight: Binding(get: { contentHeight }, set: { contentHeight = $0 })
            )
            let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
            webView.frame = CGRect(x: 0, y: 0, width: testCase.width, height: 120)
            coordinator.load(html: testCase.html, allowsRemoteContent: false, colorScheme: .light, in: webView)
            for _ in 0..<150 where contentHeight == 120 {
                try await Task.sleep(for: .milliseconds(20))
            }
            try await Task.sleep(for: .milliseconds(300))
            if testCase.blank {
                XCTAssertEqual(contentHeight, 0, testCase.name)
            } else {
                XCTAssertGreaterThan(contentHeight, 0, testCase.name)
            }
            Self.dismantle(webView, coordinator: coordinator)
        }
    }

    /// Blank lines an email opens or closes with are hidden, so a short message fills its card:
    /// Roborock's verification code, `<br>`s inside a wrapper, and `&nbsp;` paragraphs. Blank
    /// lines between paragraphs stay, and so does space the sender laid out: a spacer with its
    /// own height and a padded band.
    @MainActor
    func testBlankLinesAtTheEmailsEdgesAreHidden() async throws {
        let cases: [(name: String, html: String, top: ClosedRange<Double>, bottom: ClosedRange<Double>)] = [
            (
                "br lines in a wrapper",
                #"<div style="font-size:14px"><br><br><br><span id="first">Dear user,</span><br><br><br><span id="middle">Your code is 910957.</span><br><br><br><span id="last">Roborock.</span><br><br><br><br></div>"#,
                0...5, 0...5
            ),
            (
                "nbsp paragraphs",
                #"<p>&nbsp;</p><p><br></p><p id="first">Hello</p><p id="last">Bye</p><p>&nbsp;</p><div>&nbsp;<br></div>"#,
                0...5, 0...5
            ),
            (
                "a spacer with its own height",
                #"<div style="height:80px"></div><p id="first">Hello</p><p id="last">Bye</p><table><tr><td height="60">&nbsp;</td></tr></table><br>"#,
                79...82, 75...90
            ),
            (
                "a padded band",
                #"<div style="padding:40px 0;background:#eee"><br><p id="first">Hello</p><p id="last">Bye</p><br></div>"#,
                39...42, 39...42
            ),
        ]
        for testCase in cases {
            let coordinator = HTMLMessageView.Coordinator(contentHeight: .constant(120))
            let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
            webView.frame = CGRect(x: 0, y: 0, width: 390, height: 120)
            coordinator.load(html: testCase.html, allowsRemoteContent: false, colorScheme: .light, in: webView)
            try await waitForText(testCase.html.contains("Hello") ? "Hello" : "Dear user", in: webView)
            let gapsAnswer = try await webView.evaluate("""
                (() => {
                  const body = document.body.getBoundingClientRect();
                  const style = getComputedStyle(document.body);
                  const first = document.getElementById('first').getBoundingClientRect();
                  const last = document.getElementById('last').getBoundingClientRect();
                  return [first.top - body.top - parseFloat(style.paddingTop),
                    body.bottom - last.bottom - parseFloat(style.paddingBottom)];
                })()
                """)
            let gaps = try XCTUnwrap(gapsAnswer as? [Double], testCase.name)
            XCTAssertTrue(testCase.top.contains(gaps[0]), "\(testCase.name): top gap \(gaps[0])")
            XCTAssertTrue(testCase.bottom.contains(gaps[1]), "\(testCase.name): bottom gap \(gaps[1])")
            if testCase.name == "br lines in a wrapper" {
                let middleAnswer = try await webView.evaluate("""
                    document.getElementById('middle').getBoundingClientRect().top
                      - document.getElementById('first').getBoundingClientRect().bottom
                    """)
                let middleGap = try XCTUnwrap(middleAnswer as? Double)
                XCTAssertGreaterThan(middleGap, 30, "blank lines between paragraphs stay")
            }
            Self.dismantle(webView, coordinator: coordinator)
        }
    }

    /// Perceived brightness (0–255) of a computed `rgb(...)`/`rgba(...)` colour.
    private static func brightness(_ color: String) throws -> Double {
        let numbers = color.split(whereSeparator: { !"0123456789.".contains($0) }).compactMap { Double($0) }
        guard numbers.count >= 3 else { throw NSError(domain: "color", code: 0) }
        return (numbers[0] * 299 + numbers[1] * 587 + numbers[2] * 114) / 1000
    }

    @MainActor
    func testCoordinatorDiscardsPreparedDocumentAfterSelectionChanges() async throws {
        var contentHeight: CGFloat = 180
        let coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(
                get: { contentHeight },
                set: { contentHeight = $0 }
            )
        )
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        let largeFirstMessage = String(repeating: "<p>Old selection</p>", count: 20_000)

        coordinator.load(html: largeFirstMessage, allowsRemoteContent: false, in: webView)
        coordinator.load(html: "<p>Newest selection</p>", allowsRemoteContent: false, in: webView)

        try await waitForText("Newest selection", in: webView)
        let bodyText = try await webView.evaluate("document.body.innerText") as? String
        XCTAssertEqual(bodyText?.trimmingCharacters(in: .whitespacesAndNewlines), "Newest selection")
    }

    /// iOS ends a suspended app's web content process; back in the app, the open message
    /// must load again rather than leave an empty reader.
    @MainActor
    func testMessageReloadsAfterItsWebContentProcessEnds() async throws {
        let coordinator = HTMLMessageView.Coordinator(contentHeight: .constant(180))
        let webView = HTMLMessageView.makeWebView(coordinator: coordinator)
        defer { Self.dismantle(webView, coordinator: coordinator) }
        coordinator.load(html: "<p>Still here</p>", allowsRemoteContent: false, in: webView)
        try await waitForText("Still here", in: webView)
        let pid = try XCTUnwrap(webView.value(forKey: "_webProcessIdentifier") as? pid_t)
        XCTAssertGreaterThan(pid, 0)
        kill(pid, SIGKILL)
        // A script sent before WebKit reports the ended process never answers.
        try await Task.sleep(for: .milliseconds(500))
        try await waitForText("Still here", in: webView)
    }

    @MainActor
    func testHTMLReadersShareAPrivateWebKitSessionAcrossSelections() {
        var firstHeight: CGFloat = 180
        var secondHeight: CGFloat = 180
        let firstCoordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { firstHeight }, set: { firstHeight = $0 })
        )
        let secondCoordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { secondHeight }, set: { secondHeight = $0 })
        )

        let firstWebView = HTMLMessageView.makeWebView(coordinator: firstCoordinator)
        let secondWebView = HTMLMessageView.makeWebView(coordinator: secondCoordinator)

        XCTAssertTrue(firstWebView.configuration.websiteDataStore === secondWebView.configuration.websiteDataStore)
        XCTAssertTrue(firstWebView.configuration.websiteDataStore === HTMLMessageView.sharedWebsiteDataStore)
    }

#if os(macOS)
    @MainActor
    func testMacHTMLViewRoutesWheelEventsToTheReaderScrollView() throws {
        let readerScrollView = TrackingScrollView()
        let container = NSView(frame: .zero)
        readerScrollView.documentView = container

        let webView = ReaderHTMLWebView(frame: .zero, configuration: WKWebViewConfiguration())
        container.addSubview(webView)

        XCTAssertTrue(ReaderHTMLWebView.readerScrollView(containing: webView) === readerScrollView)

        let cgEvent = try XCTUnwrap(CGEvent(
            scrollWheelEvent2Source: nil,
            units: .pixel,
            wheelCount: 1,
            wheel1: -30,
            wheel2: 0,
            wheel3: 0
        ))
        let event = try XCTUnwrap(NSEvent(cgEvent: cgEvent))
        webView.scrollWheel(with: event)

        XCTAssertTrue(readerScrollView.receivedWheelEvent)
    }
#endif

    @MainActor
    private func waitForText(_ expected: String, in webView: WKWebView) async throws {
        for _ in 0..<100 {
            let bodyText = try await Self.polled(webView, "document.body?.innerText || ''") as? String
            if bodyText?.contains(expected) == true {
                return
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTFail("Timed out waiting for rendered HTML text: \(expected)")
    }

    @MainActor
    private func waitForAttribute(
        _ attribute: String,
        containing expected: String,
        in webView: WKWebView
    ) async throws {
        for _ in 0..<100 {
            let value = try await Self.polled(
                webView, "document.querySelector('img')?.getAttribute('\(attribute)') || ''"
            ) as? String
            if value?.contains(expected) == true {
                return
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTFail("Timed out waiting for \(attribute) containing: \(expected)")
    }

    /// One poll's answer: nil when the script failed (the page isn't there yet), thrown when the web view stopped
    /// answering, so a dead web content process fails the poll at once instead of costing each try its limit.
    @MainActor
    private static func polled(_ webView: WKWebView, _ script: String) async throws -> Any? {
        do {
            return try await webView.evaluate(script)
        } catch let timedOut as JavaScriptTimedOut {
            throw timedOut
        } catch {
            return nil
        }
    }
}

/// The coordinator's content-height binding, as a signal: the first height the page reports resumes `firstReport()`.
private final class FirstHeightReport: @unchecked Sendable {
    private let stream = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
    private let lock = NSLock()
    private var height: CGFloat = 0

    var binding: Binding<CGFloat> {
        Binding(
            get: { self.lock.withLock { self.height } },
            set: { newValue in
                self.lock.withLock { self.height = newValue }
                self.stream.continuation.yield()
            }
        )
    }

    func firstReport() async {
        for await _ in stream.stream { return }
    }
}

@MainActor
private final class RecordingHTMLWebView: WKWebView {
    var documents: [String] = []

    override func loadHTMLString(_ string: String, baseURL: URL?) -> WKNavigation? {
        documents.append(string)
        return nil
    }
}

@MainActor
private final class GatedHTMLPreparation {
    struct Input {
        let html: String
        let allowsRemoteContent: Bool
        let colorScheme: ColorScheme
    }
    private let gate = AsyncStream<Void>.makeStream()
    private(set) var inputs: [Input] = []
    private(set) var maximumActive = 0
    private var active = 0

    func start(html: String, allowsRemoteContent: Bool, colorScheme: ColorScheme) -> Task<String, Never> {
        inputs.append(Input(html: html, allowsRemoteContent: allowsRemoteContent, colorScheme: colorScheme))
        active += 1
        maximumActive = max(maximumActive, active)
        let first = inputs.count == 1
        let stream = gate.stream
        return Task.detached { [self] in
            if first {
                var iterator = stream.makeAsyncIterator()
                _ = await iterator.next()
            }
            let document = HTMLMessageDocument.document(
                html: html, allowsRemoteContent: allowsRemoteContent, colorScheme: colorScheme
            )
            await finished()
            return document
        }
    }

    func releaseFirst() {
        gate.continuation.yield(())
        gate.continuation.finish()
    }

    private func finished() { active -= 1 }
}

@MainActor
private final class HTMLLifetimeReferences {
    weak var coordinator: HTMLMessageView.Coordinator?
    weak var webView: WKWebView?
}


@MainActor
private final class HTMLPageCompletion: NSObject, WKNavigationDelegate {
    let finished = XCTestExpectation(description: "Owned HTML page navigation completed")
    var error: Error?

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        finished.fulfill()
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        self.error = error
        finished.fulfill()
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        self.error = error
        finished.fulfill()
    }
}

// All socket state is confined to this owned queue; observable counters are
// protected by the lock. The only bind endpoint is explicitly IPv4 loopback.
private final class HTMLLoopbackReceiver: @unchecked Sendable {
    let ready = XCTestExpectation(description: "Owned IPv4 loopback receiver ready")
    private let listener: NWListener
    private let queue = DispatchQueue(label: "PlainpostUITests.HTMLLoopbackReceiver")
    private let lock = NSLock()
    private var requestCounts: [String: Int] = [:]
    private var listenerFailure: NWError?
    private var connections: [NWConnection] = []

    init() throws {
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        listener = try NWListener(using: parameters)
        listener.stateUpdateHandler = { [weak self] state in
            guard let self else { return }
            switch state {
            case .ready: self.ready.fulfill()
            case let .failed(error):
                self.lock.lock()
                self.listenerFailure = error
                self.lock.unlock()
                self.ready.fulfill()
            default: break
            }
        }
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            self.connections.append(connection)
            let request = HTMLLoopbackRequest(connection: connection, receiver: self)
            connection.start(queue: self.queue)
            request.receive()
        }
        listener.start(queue: queue)
    }

    var port: UInt16? { listener.port?.rawValue }

    var failureDescription: String {
        lock.lock()
        defer { lock.unlock() }
        return listenerFailure.map { "Owned receiver prerequisite failure: \($0)" } ?? "Owned receiver has no ready port"
    }

    func requests(for path: String) -> Int {
        lock.lock()
        defer { lock.unlock() }
        return requestCounts[path, default: 0]
    }

    fileprivate func record(path: String) {
        lock.lock()
        requestCounts[path, default: 0] += 1
        lock.unlock()
    }

    func stop() {
        queue.sync {
            listener.newConnectionHandler = nil
            listener.cancel()
            connections.forEach { $0.cancel() }
            connections.removeAll()
        }
    }
}

private final class HTMLLoopbackRequest: @unchecked Sendable {
    private let connection: NWConnection
    private weak var receiver: HTMLLoopbackReceiver?
    private var bytes = Data()

    init(connection: NWConnection, receiver: HTMLLoopbackReceiver) {
        self.connection = connection
        self.receiver = receiver
    }

    func receive() {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 16_384) { [self] data, _, complete, error in
            if let data { bytes.append(data) }
            guard error == nil, bytes.count <= 16_384 else { connection.cancel(); return }
            guard let header = String(data: bytes, encoding: .utf8), header.contains("\r\n\r\n") else {
                if complete { connection.cancel() } else { receive() }
                return
            }
            let parts = header.split(separator: " ", maxSplits: 2)
            guard parts.count > 1, parts[0] == "GET" else { connection.cancel(); return }
            let path = String(parts[1])
            receiver?.record(path: path)
            // A `/web-page` is a page, not an image, as a sender's misnamed logo can be.
            let isWebPage = path == "/web-page"
            let image = isWebPage
                ? Data("<!doctype html><title>Shop</title>".utf8)
                : Data(base64Encoded: "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7")!
            let contentType = isWebPage ? "text/html; charset=utf-8" : "image/gif"
            // A `/same-origin` image is guarded as claude.ai guards its email images.
            let policy = path.hasPrefix("/same-origin") ? "Cross-Origin-Resource-Policy: same-origin\r\n" : ""
            var response = Data("HTTP/1.1 200 OK\r\nContent-Type: \(contentType)\r\nContent-Length: \(image.count)\r\n\(policy)Cache-Control: no-store\r\nConnection: close\r\n\r\n".utf8)
            response.append(image)
            connection.send(content: response, completion: .contentProcessed { [connection] _ in connection.cancel() })
        }
    }
}

private extension WKWebView {
    /// `evaluateJavaScript`, failing after `limit` instead of waiting on: a web content process that died or stopped
    /// answering (a busy simulator, late in a whole shared run) never answers, and a test awaiting it hung the run.
    /// The limit is generous: on a busy simulator the large newsletter's test took up to 42 s, and a 15 s one failed it.
    @MainActor
    func evaluate(_ script: String, within limit: Duration = .seconds(120)) async throws -> Any {
        let once = JavaScriptAnswerOnce()
        let answer = try await withCheckedThrowingContinuation { continuation in
            once.set(continuation)
            // The limit's task ends with the answer, so a poll's many answers leave no waiting tasks behind.
            let limitTask = Task { @MainActor in
                guard (try? await Task.sleep(for: limit)) != nil else { return }
                once.resume(.failure(JavaScriptTimedOut(script: script, limit: limit)))
            }
            evaluateJavaScript(script) { value, error in
                limitTask.cancel()
                if let error {
                    once.resume(.failure(error))
                } else {
                    once.resume(.success(JavaScriptAnswer(value: value ?? NSNull())))
                }
            }
        }
        return answer.value
    }
}

private struct JavaScriptAnswer: @unchecked Sendable {
    let value: Any
}

private struct JavaScriptTimedOut: Error, CustomStringConvertible {
    let script: String
    let limit: Duration
    var description: String { "the web view didn't answer \(script) within \(limit)" }
}

/// The first of the answer and the time limit resumes the wait; the other is dropped.
private final class JavaScriptAnswerOnce: @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<JavaScriptAnswer, any Error>?

    func set(_ continuation: CheckedContinuation<JavaScriptAnswer, any Error>) {
        lock.withLock { self.continuation = continuation }
    }

    func resume(_ result: Result<JavaScriptAnswer, any Error>) {
        let continuation = lock.withLock { () -> CheckedContinuation<JavaScriptAnswer, any Error>? in
            defer { self.continuation = nil }
            return self.continuation
        }
        continuation?.resume(with: result)
    }
}
