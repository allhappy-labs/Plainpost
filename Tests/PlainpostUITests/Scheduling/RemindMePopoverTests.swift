#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostCoreTestSupport

/// Real key-down events through the popover's installed key handling, in a hosted window.
@MainActor
final class RemindMePopoverTests: XCTestCase {
    private var window: NSWindow!
    private var calls: [(date: Date, mode: ReminderMode)] = []
    private var closed = 0
    private var suite = ""
    private var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }

    private func date(_ day: Int, _ hour: Int) -> Date {
        calendar.date(from: DateComponents(year: 2026, month: 10, day: day, hour: hour))!
    }

    private func host(newestIsMine: Bool = false) throws -> RemindMePickerModel {
        calls = []
        closed = 0
        suite = "RemindMePopoverTests-\(UUID().uuidString)"
        let now = date(28, 9)
        let model = RemindMePickerModel(
            context: .init(targets: [SnoozeTarget(messageID: MessageID("m"), accountID: AccountID("a"), subject: "S", sender: "A")],
                           newestIsMine: newestIsMine, existing: nil),
            now: { now }, calendar: calendar, locale: Locale(identifier: "en_US"), defaults: try XCTUnwrap(UserDefaults(suiteName: suite)),
            parser: TestCoreGrammar.reminderDateParser,
            remind: { [unowned self] targets, date, mode in
                calls.append((date, mode))
                return ReminderBatchResult(accepted: targets, refused: [], wakeAt: date)
            },
            remove: { _ in }
        )
        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 500, height: 600), styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = NSHostingView(rootView: RemindMePopover(
            model: model, close: { [unowned self] in closed += 1 }, keyWindow: { [unowned self] in window }
        ))
        window.orderFront(nil)
        window.contentView?.layoutSubtreeIfNeeded()
        // The key handling installs when the view reaches the window.
        RunLoop.main.run(until: Date().addingTimeInterval(0.2))
        return model
    }

    override func tearDown() async throws {
        window?.close()
        UserDefaults.standard.removePersistentDomain(forName: suite)
    }

    private func press(_ character: String, keyCode: UInt16, flags: NSEvent.ModifierFlags = []) throws {
        let event = try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: flags, timestamp: ProcessInfo.processInfo.systemUptime,
            windowNumber: window.windowNumber, context: nil, characters: character,
            charactersIgnoringModifiers: character, isARepeat: false, keyCode: keyCode))
        NSApp.sendEvent(event)
        RunLoop.main.run(until: Date().addingTimeInterval(0.05))
    }

    /// Return, Esc, Tab and ⌘2: a synthetic one doesn't reliably reach a local monitor through
    /// `sendEvent`, so these go from a real `NSEvent` to the popover's key handling.
    private func special(_ model: RemindMePickerModel, _ character: String, keyCode: UInt16, flags: NSEvent.ModifierFlags = []) throws {
        let event = try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: flags, timestamp: 0, windowNumber: window.windowNumber, context: nil,
            characters: character, charactersIgnoringModifiers: character, isARepeat: false, keyCode: keyCode))
        XCTAssertTrue(RemindMePopoverKeys(model: model, close: { [unowned self] in closed += 1 }).handle(MailKeyMonitor.keyEvent(from: event)))
    }

    private func key(_ characters: String, _ modifiers: Set<MailKeyModifier>) -> MailKeyEvent {
        MailKeyEvent(characters: characters, modifiers: modifiers)
    }

    /// Menu shortcuts never reach what's under the popover, whichever state it is in.
    func testCommandAndControlKeysStopAtThePopoverExceptTextEditing() async throws {
        let model = try host()
        let keys = RemindMePopoverKeys(model: model, close: {})
        for state in [false, true] {
            model.isPickingDate = state
            for (characters, modifiers) in [("k", [.command]), ("f", [.command]), ("n", [.command]), ("9", [.command]), ("s", [.command, .option]),
                                            ("1", [.control]), ("0", [.control]), ("a", [.control])] as [(String, Set<MailKeyModifier>)] {
                XCTAssertTrue(keys.handle(key(characters, modifiers)), "\(modifiers) \(characters), picking: \(state)")
            }
            for characters in ["a", "c", "v", "x", "z"] {
                XCTAssertFalse(keys.handle(key(characters, [.command])), "⌘\(characters) edits the text, picking: \(state)")
            }
            XCTAssertFalse(keys.handle(key("z", [.command, .shift])), "redo")
            XCTAssertFalse(keys.handle(key("h", [])), "plain keys are the field's")
        }
        XCTAssertTrue(keys.handle(key("1", [.command])))
        try await settle()
        XCTAssertTrue(calls.isEmpty, "⌘1 picks nothing behind the date picker")
    }

    // MARK: Anchoring

    private let popoverSize = CGSize(width: 340, height: 300)
    private let window1200 = CGSize(width: 1200, height: 750)

    func testOpensBelowItsControlWithTrailingEdgesAligned() {
        let clock = CGRect(x: 1000, y: 100, width: 26, height: 26)
        XCTAssertEqual(RemindMePopoverPlacement.origin(anchor: clock, popover: popoverSize, container: window1200),
                       CGPoint(x: 1026 - 340, y: 130))
    }

    func testOpensAboveARowNearTheBottom() {
        let clock = CGRect(x: 1000, y: 650, width: 26, height: 26)
        XCTAssertEqual(RemindMePopoverPlacement.origin(anchor: clock, popover: popoverSize, container: window1200).y, 650 - 4 - 300)
    }

    func testStaysInsideTheWindow() {
        let leading = CGRect(x: 10, y: 100, width: 26, height: 26)
        XCTAssertEqual(RemindMePopoverPlacement.origin(anchor: leading, popover: popoverSize, container: window1200).x, 8)
        let tall = CGSize(width: 340, height: 700)
        XCTAssertEqual(RemindMePopoverPlacement.origin(anchor: leading, popover: tall, container: window1200).y, 42, "too tall for either side")
    }

    func testWithoutAControlItOpensAtTheTopCentre() {
        XCTAssertEqual(RemindMePopoverPlacement.origin(anchor: nil, popover: popoverSize, container: window1200), CGPoint(x: 430, y: 96))
    }

    /// The first anchor that's on screen, in the reader's coordinates; a removed one is forgotten.
    /// The list under it can take the keyboard back just after H (seen on the seeded app): typing
    /// must still reach the field.
    func testTheFieldTakesTheKeyboardBackFromTheList() async throws {
        _ = try host()
        window.makeKeyAndOrderFront(nil)
        try await Task.sleep(for: .milliseconds(400))
        final class Taker: NSView { override var acceptsFirstResponder: Bool { true } }
        let taker = Taker()
        window.contentView?.addSubview(taker)
        window.makeFirstResponder(taker)
        XCTAssertTrue(window.firstResponder === taker)
        let end = Date().addingTimeInterval(2)
        while !(window.firstResponder is NSText), Date() < end { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertTrue(window.firstResponder is NSText, "the field: \(String(describing: window.firstResponder))")
    }

    func testComingBackFromTheDatePickerTheFieldHasTheKeyboard() async throws {
        let model = try host()
        window.makeKeyAndOrderFront(nil)
        try await Task.sleep(for: .milliseconds(300))
        model.isPickingDate = true
        try await Task.sleep(for: .milliseconds(300))
        model.isPickingDate = false
        let end = Date().addingTimeInterval(2)
        while !(window.firstResponder is NSText), Date() < end { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertTrue(window.firstResponder is NSText, "the field: \(String(describing: window.firstResponder))")
    }

    /// The hover clock leaves with the pointer: the popover stays where it opened.
    func testThePopoverKeepsTheFirstFrameItReads() throws {
        let window = NSWindow(contentRect: CGRect(x: 0, y: 0, width: 600, height: 400), styleMask: [.titled], backing: .buffered, defer: false)
        let root = try XCTUnwrap(window.contentView)
        let clock = NSView(frame: CGRect(x: 100, y: 100, width: 20, height: 20))
        root.addSubview(clock)
        let anchors = RemindMeAnchors()
        anchors.register(clock, as: .row("r1"))
        let reader = RemindMeAnchorReader.ReaderView(frame: root.bounds)
        reader.registry = anchors
        reader.anchors = [.row("r1")]
        var frames: [CGRect?] = []
        reader.onChange = { frames.append($0) }
        root.addSubview(reader)
        reader.read()
        XCTAssertNotNil(reader.latched)
        let first = reader.latched
        anchors.unregister(clock, from: .row("r1"))
        reader.read()
        XCTAssertEqual(reader.latched, first, "the marker went; the popover stays")
    }

    /// The row's "…" menu and H, with no hover bar: the row itself anchors.
    func testAMailRowWithoutItsClockAnchorsToTheRow() throws {
        let window = NSWindow(contentRect: CGRect(x: 0, y: 0, width: 600, height: 400), styleMask: [.titled], backing: .buffered, defer: false)
        let root = try XCTUnwrap(window.contentView)
        let row = NSView(frame: CGRect(x: 0, y: 200, width: 500, height: 40))
        let clock = NSView(frame: CGRect(x: 470, y: 210, width: 20, height: 20))
        root.addSubview(row)
        root.addSubview(clock)
        let anchors = RemindMeAnchors()
        anchors.register(row, as: .rowFrame("r1"))
        XCTAssertEqual(anchors.frame(of: [.row("r1")], in: root), row.frame, "the bar is gone")
        anchors.register(clock, as: .row("r1"))
        XCTAssertEqual(anchors.frame(of: [.row("r1")], in: root), clock.frame, "the clock when it shows")
    }

    func testAnchorsResolveToTheFirstOneOnScreen() throws {
        let anchors = RemindMeAnchors()
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 400, height: 400), styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        defer { window.close() }
        let root = RemindMeAnchorReader.ReaderView(frame: NSRect(x: 0, y: 0, width: 400, height: 400))
        window.contentView = root
        let clock = NSView(frame: NSRect(x: 100, y: 300, width: 20, height: 20))
        root.addSubview(clock)
        anchors.register(clock, as: .row("r1"))

        XCTAssertNil(anchors.frame(of: [.conversationHeader], in: root))
        XCTAssertEqual(anchors.frame(of: [.conversationHeader, .row("r1")], in: root), CGRect(x: 100, y: 300, width: 20, height: 20))
        let elsewhere = NSView(frame: .zero)
        XCTAssertNil(anchors.frame(of: [.row("r1")], in: elsewhere), "another window's view isn't an anchor")

        anchors.unregister(clock, from: .row("r1"))
        XCTAssertNil(anchors.frame(of: [.row("r1")], in: root))
    }

    /// Quitting always works, and ⌘W closes what's on top: the popover, never the window under it.
    func testCommandQPassesThroughAndCommandWClosesThePopover() throws {
        let model = try host()
        var closes = 0
        let keys = RemindMePopoverKeys(model: model, close: { closes += 1 })
        for picking in [false, true] {
            model.isPickingDate = picking
            closes = 0
            XCTAssertFalse(keys.handle(key("q", [.command])), "⌘Q is the app's, picking: \(picking)")
            XCTAssertFalse(keys.handle(key("h", [.command])), "⌘H is the system's, picking: \(picking)")
            XCTAssertFalse(keys.handle(key("m", [.command])), "⌘M is the system's, picking: \(picking)")
            XCTAssertTrue(keys.handle(key("h", [.command, .shift])), "only ⌘H itself")
            XCTAssertEqual(closes, 0)
            XCTAssertTrue(keys.handle(key("w", [.command])), "⌘W stops here, picking: \(picking)")
            XCTAssertEqual(closes, 1)
            XCTAssertTrue(keys.handle(key("q", [.command, .shift])), "only ⌘Q itself")
            XCTAssertTrue(keys.handle(key("w", [.command, .shift])), "⇧⌘W closes nothing")
            XCTAssertEqual(closes, 1)
        }
    }

    func testTypingThenReturnSchedulesTheParsedTime() async throws {
        let model = try host()
        // The field's own typing is AppKit's; what it writes is the binding.
        model.text = "fri 3pm"
        try special(model, "\r", keyCode: 36)
        try await settle()
        XCTAssertEqual(calls.map(\.date), [date(30, 15)])
        XCTAssertEqual(closed, 1)
    }

    func testEscClosesWithoutScheduling() throws {
        let model = try host()
        try special(model, "\u{1b}", keyCode: 53)
        XCTAssertEqual(closed, 1)
        XCTAssertTrue(calls.isEmpty)
    }

    func testCommandTwoPicksTomorrow() async throws {
        let model = try host()
        try special(model, "2", keyCode: 19, flags: .command)
        try await settle()
        XCTAssertEqual(calls.map(\.date), [date(29, 8)])
        XCTAssertEqual(closed, 1)
    }

    func testTabTogglesTheMode() async throws {
        let model = try host(newestIsMine: true)
        XCTAssertEqual(model.mode, .ifNoReply)
        try special(model, "\t", keyCode: 48)
        XCTAssertEqual(model.mode, .regardless)
        XCTAssertTrue(calls.isEmpty)
    }

    func testArrowsMoveTheHighlight() throws {
        let model = try host()
        try press("\u{F701}", keyCode: 125)
        XCTAssertEqual(model.highlightedRow?.id, "preset.tomorrow")
        try press("\u{F700}", keyCode: 126)
        XCTAssertEqual(model.highlightedRow?.id, "preset.laterToday")
    }

    func testPlainKeysAreLeftForTheField() throws {
        _ = try host()
        try press("h", keyCode: 4)
        try press("2", keyCode: 19)
        XCTAssertTrue(calls.isEmpty)
        XCTAssertEqual(closed, 0)
    }

    func testPickDateAndTimeOpensTheInlinePickerAndEscGoesBack() async throws {
        let model = try host()
        await model.pick(.pickDateAndTime)
        XCTAssertTrue(model.isPickingDate)
        try special(model, "\u{1b}", keyCode: 53)
        XCTAssertFalse(model.isPickingDate)
        XCTAssertEqual(closed, 0, "Esc steps back first")
    }

    private func settle() async throws {
        try await Task.sleep(for: .milliseconds(50))
    }
}
#endif
