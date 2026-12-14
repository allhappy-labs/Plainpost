#if os(macOS)
import AppKit
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import SwiftUI
import XCTest
@testable import PlainpostUI

@MainActor
final class CalendarEventFormTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let meet = NodeCalendarCollection(id: "meet", name: "Work", color: "", timezone: "UTC", writable: true, scheduling: true, meet: true)
    private let plain = NodeCalendarCollection(id: "plain", name: "Home", color: "", timezone: "UTC", writable: true, scheduling: false)

    private func model(records: TransientCalendarRecords = TransientCalendarRecords()) async -> CalendarEventCreateModel {
        let model = CalendarEventCreateModel(
            draft: CalendarEventDraft(start: now, end: now.addingTimeInterval(1800), timezoneID: "Europe/Zurich"),
            service: CreateModelService(), preferences: records, links: records, clock: { [now] in now },
            sleep: { _ in try await Task.sleep(for: .seconds(60)) }
        )
        await model.load()
        return model
    }
    private func key(_ code: UInt16, _ characters: String, _ flags: NSEvent.ModifierFlags) throws -> NSEvent {
        try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: flags, timestamp: 0, windowNumber: 0, context: nil,
            characters: characters, charactersIgnoringModifiers: characters, isARepeat: false, keyCode: code
        ))
    }

    func testSaveDisabledUntilTitle() async {
        let model = await model()
        XCTAssertFalse(model.canSave)
        XCTAssertNil(model.message, "the disabled Save says it")
        model.draft.title = "   "
        XCTAssertFalse(model.canSave)
        model.draft.title = "Lunch"
        XCTAssertTrue(model.canSave)
    }

    func testCommandReturnSaves() throws {
        XCTAssertEqual(CalendarFormKeyCommand.resolve(try key(36, "\r", [.command])), .save)
        XCTAssertEqual(CalendarFormKeyCommand.resolve(try key(76, "\r", [.command])), .save)
        XCTAssertNil(CalendarFormKeyCommand.resolve(try key(36, "\r", [])), "↩ alone is the fields' own")
    }

    func testCommandShiftCommaCancels() throws {
        XCTAssertEqual(CalendarFormKeyCommand.resolve(try key(43, "<", [.command, .shift])), .cancel)
        XCTAssertEqual(CalendarFormKeyCommand.resolve(try key(53, "\u{1B}", [])), .escape)
        XCTAssertNil(CalendarFormKeyCommand.resolve(try key(43, ",", [.command])), "⌘, is Settings")
    }

    func testGuestFieldCommitsOnReturnAndCommaAndRemovesOnBackspace() {
        var entry = CalendarGuestEntry(guests: [])
        entry.type("a")
        entry.type("an")
        XCTAssertEqual(entry.chips, [], "still typing")
        XCTAssertEqual(entry.addresses, [], "only chips are guests: nothing typed is judged")
        entry.fragment = "anna@x.com"
        entry.type("anna@x.com,")
        XCTAssertEqual(entry.chips, ["anna@x.com"], "a comma commits")
        XCTAssertEqual(entry.fragment, "")
        entry.fragment = "bob@x.com"
        entry.submit()
        XCTAssertEqual(entry.chips, ["anna@x.com", "bob@x.com"], "↩ commits")
        entry.fragment = ""
        entry.deleteBackward()
        XCTAssertEqual(entry.chips, ["anna@x.com"], "⌫ on empty takes the last chip")
        entry.fragment = "mar"
        entry.submit(top: { _ in "maria@x.com" })
        XCTAssertTrue(entry.chips.contains("maria@x.com"), "↩ on a name takes the top suggestion")
        entry.fragment = "ANNA@x.com"
        entry.type("ANNA@x.com,")
        XCTAssertEqual(entry.chips.filter { $0.lowercased() == "anna@x.com" }.count, 1, "once")
    }

    func testPastedListsAreParsedWholeAndNeverGuessed() {
        var entry = CalendarGuestEntry(guests: [])
        entry.type(#""Doe, Jane" <jane@x.com>"#, top: { _ in "wrong@x.com" })
        XCTAssertEqual(entry.chips, ["jane@x.com"], "the comma is the name's")
        XCTAssertEqual(entry.fragment, "")

        entry = CalendarGuestEntry(guests: [])
        entry.type("a@x.com\r\nb@x.com\r\nMaria\r\nc@x.com", top: { _ in "wrong@x.com" })
        XCTAssertEqual(entry.chips, ["a@x.com", "b@x.com", "Maria", "c@x.com"], "a pasted name stays itself, to show red")

        entry = CalendarGuestEntry(guests: [])
        entry.type("a@x.com; Lee <lee@x.com>, mar")
        XCTAssertEqual(entry.chips, ["a@x.com", "lee@x.com"])
        XCTAssertEqual(entry.fragment.trimmingCharacters(in: .whitespaces), "mar", "unfinished stays typed")
    }

    func testAChipCanBeEditedAndTheListWalked() {
        var entry = CalendarGuestEntry(guests: ["a@x", "b@x.com"])
        entry.edit("a@x")
        XCTAssertEqual(entry.chips, ["b@x.com"])
        XCTAssertEqual(entry.fragment, "a@x")
        var cursor = CalendarGuestSuggestionCursor()
        cursor.move(by: 1, count: 2)
        cursor.move(by: 1, count: 2)
        XCTAssertEqual(cursor.index, 1)
        cursor.move(by: -5, count: 2)
        XCTAssertEqual(cursor.index, 0)
    }

    func testSaveCommitsWhatIsTypedFirst() async {
        let model = await model()
        model.draft.title = "Lunch"
        var committed = false
        model.commitTypedGuests = { committed = true; model.draft.guests = ["not-an-address"] }
        model.commitAndSave()
        XCTAssertTrue(committed)
        XCTAssertEqual(model.problem, .invalidGuest("not-an-address"), "committed, then judged")
        XCTAssertEqual(model.phase, .editing)
    }

    func testTheCommaKeyCancelsByItsCode() throws {
        XCTAssertEqual(CalendarFormKeyCommand.resolve(try key(43, "в", [.command, .shift])), .cancel)
    }

    func testAClickClosingAnEventPopoverDoesNotCreate() {
        let now = Date(timeIntervalSince1970: 1000)
        XCTAssertTrue(CalendarSlotGestureRules.startsCreate(popoverClosedAt: nil, now: now))
        XCTAssertFalse(CalendarSlotGestureRules.startsCreate(popoverClosedAt: now.addingTimeInterval(-0.1), now: now))
        XCTAssertTrue(CalendarSlotGestureRules.startsCreate(popoverClosedAt: now.addingTimeInterval(-2), now: now))
    }

    func testSuggestionsExcludeChosenGuests() {
        XCTAssertEqual(CalendarGuestEntry(guests: ["Anna@x.com", "bob@x.com"]).excluded, ["anna@x.com", "bob@x.com"])
    }

    func testMeetingMenuItemsFollowCalendar() {
        XCTAssertEqual(
            CalendarMeetingMenuItem.items(choices: CalendarEventDraft.meetingChoices(for: meet), hasZoomLink: true).map(\.title),
            ["No meeting link", "Google Meet", "My meeting link"]
        )
        XCTAssertEqual(
            CalendarMeetingMenuItem.items(choices: CalendarEventDraft.meetingChoices(for: plain), hasZoomLink: true).map(\.title),
            ["No meeting link", "My meeting link"]
        )
    }

    func testAddZoomLinkIsOfferedWithoutALink() {
        XCTAssertEqual(
            CalendarMeetingMenuItem.items(choices: CalendarEventDraft.meetingChoices(for: plain), hasZoomLink: false),
            [.choice(.none), .addZoomLink]
        )
        XCTAssertEqual(CalendarMeetingMenuItem.addZoomLink.title, "Add meeting link…")
    }

    func testAccessibilityIdentifiers() async throws {
        let model = await model()
        model.draft.sourceEmail = CalendarEventSourceEmail(messageID: "<m>", accountID: "a", subject: "Budget")
        let view = CalendarEventForm(model: model, suggestions: RecipientSuggestionProvider(contacts: .unavailable(), correspondents: { [] }))
        let hosting = NSHostingView(rootView: view.frame(width: 360, height: 600))
        hosting.frame = NSRect(x: 0, y: 0, width: 360, height: 600)
        let window = NSWindow(contentRect: hosting.frame, styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = hosting
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        _ = NSApplication.shared.perform(NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface")
        try await Task.sleep(for: .milliseconds(300))
        let found = Set(HostedAX.elements(window).compactMap(HostedAX.identifier))
        for id in ["title", "guests", "start", "end", "allDay", "repeat", "meeting", "location", "notes", "calendar", "save", "cancel", "emailChip"] {
            XCTAssertTrue(found.contains("calendar.create." + id), id + " in " + found.sorted().joined(separator: ","))
        }
    }
}
#endif
