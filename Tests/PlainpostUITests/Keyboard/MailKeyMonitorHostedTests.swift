#if os(macOS)
import AppKit
@testable import PlainpostUI
import WebKit
import XCTest

/// Real key-down events sent through the installed monitor in a hosted window, one per focus context.
@MainActor
final class MailKeyMonitorHostedTests: XCTestCase {
    private var window: NSWindow!
    private var monitor: MailKeyMonitor!
    private var performed: [MailKeyCommand] = []
    private var paletteOpen = false
    private var voiceOver = false
    private var hasSelection = false
    // A headless test host can't always make the window key, so the monitor is told it is (keyWindow below).

    override func setUp() async throws {
        performed = []
        paletteOpen = false
        voiceOver = false
        hasSelection = false
        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 500, height: 300),
                          styleMask: [.titled, .closable], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = NSView(frame: window.contentLayoutRect)
        window.orderFront(nil)
        monitor = MailKeyMonitor(
            window: { [unowned self] in window }, focus: { .list },
            isSendPending: { false }, paletteOpen: { [unowned self] in paletteOpen },
            hasSelection: { [unowned self] in hasSelection },
            perform: { [unowned self] in performed.append($0) },
            voiceOverRunning: { [unowned self] in voiceOver },
            keyWindow: { [unowned self] in window })
        monitor.start()
    }

    override func tearDown() async throws {
        monitor.stop()
        window.close()
    }

    /// Sends a key-down through the application's event dispatch, so the local monitor sees it.
    private func press(_ character: String, keyCode: UInt16) throws {
        let event = try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
            windowNumber: window.windowNumber, context: nil, characters: character,
            charactersIgnoringModifiers: character, isARepeat: false, keyCode: keyCode))
        NSApp.sendEvent(event)
    }

    func testListFocusEMarksDone() throws {
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [.done])
    }

    func testSearchFieldTypingPassesThrough() throws {
        let field = NSTextField(frame: NSRect(x: 10, y: 10, width: 200, height: 24))
        window.contentView?.addSubview(field)
        XCTAssertTrue(window.makeFirstResponder(field))
        XCTAssertTrue(window.firstResponder is NSText, "the field editor is first responder")
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [])
    }

    func testReaderWebViewFocusPassesThrough() throws {
        let web = WKWebView(frame: NSRect(x: 0, y: 0, width: 300, height: 200))
        window.contentView?.addSubview(web)
        XCTAssertTrue(window.makeFirstResponder(web))
        try press("j", keyCode: 38)
        XCTAssertEqual(performed, [])
    }

    func testCommandCenterOpenPassesThrough() throws {
        paletteOpen = true
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [])
    }

    private final class FakePopoverWindow: NSWindow {}

    /// A popover over the mailbox has the key even when the first responder stays in the window: Esc
    /// closes it and doesn't also go back to the list.
    func testAnOpenPopoverPassesThrough() throws {
        let popover = FakePopoverWindow(contentRect: NSRect(x: 0, y: 0, width: 10, height: 10), styleMask: .borderless,
                                        backing: .buffered, defer: false)
        popover.isReleasedWhenClosed = false
        window.addChildWindow(popover, ordered: .above)
        popover.orderFront(nil)
        defer {
            window.removeChildWindow(popover)
            popover.close()
        }
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [])
    }

    func testSheetAttachedPassesThrough() throws {
        let sheet = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 200, height: 100),
                             styleMask: [.titled], backing: .buffered, defer: false)
        sheet.isReleasedWhenClosed = false
        window.beginSheet(sheet)
        defer { window.endSheet(sheet) }
        XCTAssertNotNil(window.attachedSheet)
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [])
    }

    /// Esc in the list clears a selection; with none it isn't swallowed, so the window's
    /// cancel action (the floating drawer's Close Folders) still gets it.
    func testEscInTheListPassesWithoutASelection() throws {
        let escape = MailKeyEvent(characters: "\u{1B}", specialKey: .escape)
        XCTAssertFalse(monitor.handle(escape))
        XCTAssertEqual(performed, [])
        hasSelection = true
        XCTAssertTrue(monitor.handle(escape))
        XCTAssertEqual(performed, [.back])
    }

    /// A Cyrillic layout's J key still moves the list.
    func testCyrillicLayoutLetterKeysAct() throws {
        try press("о", keyCode: 38)
        XCTAssertEqual(performed, [.next])
    }

    func testVoiceOverRunningPassesThrough() throws {
        voiceOver = true
        try press("e", keyCode: 14)
        XCTAssertEqual(performed, [])
    }
}
#endif
