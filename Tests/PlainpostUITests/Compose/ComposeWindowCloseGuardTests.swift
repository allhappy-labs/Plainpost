#if os(macOS)
import AppKit
import XCTest
import PlainpostCore
@testable import PlainpostUI

/// A compose window's close button never loses text: it closes when nothing is unsaved,
/// saves first when it can, and asks when the draft can't be saved (or the save fails).
@MainActor
final class ComposeWindowCloseGuardTests: XCTestCase {
    func testTheDecision() {
        XCTAssertEqual(ComposeWindowCloseDecision.decide(hasEditsToSave: false, canSave: false), .close)
        XCTAssertEqual(ComposeWindowCloseDecision.decide(hasEditsToSave: false, canSave: true), .close)
        XCTAssertEqual(ComposeWindowCloseDecision.decide(hasEditsToSave: true, canSave: true), .saveFirst)
        XCTAssertEqual(ComposeWindowCloseDecision.decide(hasEditsToSave: true, canSave: false), .ask)
    }

    private final class RecordingDelegate: NSObject, NSWindowDelegate {
        var resized = 0
        var asked = 0
        func windowDidResize(_ notification: Notification) { resized += 1 }
        func windowShouldClose(_ sender: NSWindow) -> Bool {
            asked += 1
            return true
        }
    }

    private func window(with delegate: NSWindowDelegate) -> NSWindow {
        let window = NSWindow(contentRect: NSRect(x: -30_000, y: -30_000, width: 200, height: 200),
                              styleMask: [.titled, .closable], backing: .buffered, defer: true)
        window.isReleasedWhenClosed = false
        window.delegate = delegate
        return window
    }

    func testAnUnsavableDraftAsksAndEverythingElseReachesSwiftUIsDelegate() throws {
        let original = RecordingDelegate()
        let window = window(with: original)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.enableAutosave()
        composer.prepareNewMessage()
        composer.markOpened()
        composer.bodyMarkdown = "Words nobody can save"
        let guardian = ComposeWindowCloseGuard()
        guardian.install(on: window, composer: composer)
        let proxy = try XCTUnwrap(window.delegate as? ComposeWindowDelegateProxy)

        XCTAssertFalse(proxy.windowShouldClose(window), "asks instead of closing")
        XCTAssertEqual(guardian.askRequests, 1)
        XCTAssertEqual(original.asked, 0)

        XCTAssertTrue(proxy.responds(to: #selector(NSWindowDelegate.windowDidResize(_:))))
        NotificationCenter.default.post(name: NSWindow.didResizeNotification, object: window)
        (proxy as NSWindowDelegate).windowDidResize?(Notification(name: NSWindow.didResizeNotification, object: window))
        XCTAssertGreaterThanOrEqual(original.resized, 1, "forwarded to SwiftUI's delegate")

        guardian.allowsClose = true
        XCTAssertTrue(proxy.windowShouldClose(window), "Discard (or a finished save) closes")
        XCTAssertEqual(original.asked, 1)
    }

    func testANothingUnsavedDraftJustCloses() throws {
        let window = window(with: RecordingDelegate())
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.enableAutosave()
        composer.prepareNewMessage()
        composer.markOpened()
        let guardian = ComposeWindowCloseGuard()
        guardian.install(on: window, composer: composer)
        let proxy = try XCTUnwrap(window.delegate as? ComposeWindowDelegateProxy)
        XCTAssertTrue(proxy.windowShouldClose(window))
        XCTAssertEqual(guardian.askRequests, 0)
    }

    func testASaveableDraftSavesFirstThenCloses() async throws {
        let window = window(with: RecordingDelegate())
        let session = FanOutDraftSession()
        let composer = ComposerViewModel(composer: session)
        composer.enableAutosave(delay: .seconds(60))
        composer.prepareNewMessage()
        composer.markOpened()
        composer.bodyMarkdown = "Saved on close"
        let guardian = ComposeWindowCloseGuard()
        guardian.install(on: window, composer: composer)
        let proxy = try XCTUnwrap(window.delegate as? ComposeWindowDelegateProxy)
        XCTAssertFalse(proxy.windowShouldClose(window), "waits for the save")
        for _ in 0..<100 where !guardian.allowsClose { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertTrue(guardian.allowsClose)
        XCTAssertEqual(session.storedIDs.count, 1)
        XCTAssertEqual(guardian.askRequests, 0)
    }

    /// The proxy holds SwiftUI's delegate weakly, and still answers once it's gone.
    func testTheProxyDoesntKeepTheOriginalDelegateAlive() {
        var original: RecordingDelegate? = RecordingDelegate()
        weak var weakOriginal = original
        let proxy = ComposeWindowDelegateProxy(original: original)
        XCTAssertTrue(proxy.responds(to: #selector(NSWindowDelegate.windowDidResize(_:))))
        original = nil
        XCTAssertNil(weakOriginal)
        XCTAssertNil(proxy.original)
        XCTAssertFalse(proxy.responds(to: #selector(NSWindowDelegate.windowDidResize(_:))))
        XCTAssertNil(proxy.forwardingTarget(for: #selector(NSWindowDelegate.windowDidResize(_:))))
        let window = NSWindow(contentRect: .zero, styleMask: [.titled], backing: .buffered, defer: true)
        window.isReleasedWhenClosed = false
        proxy.shouldClose = { _ in false }
        XCTAssertFalse(proxy.windowShouldClose(window))
        proxy.shouldClose = { _ in true }
        XCTAssertTrue(proxy.windowShouldClose(window))
    }
}
#endif
