#if os(macOS)
import AppKit
#endif
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostCoreTestSupport

@MainActor
final class RemindMePickerModelTests: XCTestCase {
    private let node = AccountID("acc")
    private var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }
    private var defaults: UserDefaults!
    private var suite = ""
    private var calls: [(targets: [SnoozeTarget], date: Date, mode: ReminderMode)] = []
    private var removed: [SnoozedRow] = []

    override func setUp() async throws {
        suite = "RemindMePickerModelTests-\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suite)
        calls = []
        removed = []
    }

    override func tearDown() async throws {
        defaults.removePersistentDomain(forName: suite)
    }

    /// Wednesday 2026-10-28.
    private func wednesday(_ hour: Int = 9, _ minute: Int = 0, day: Int = 28) -> Date {
        calendar.date(from: DateComponents(year: 2026, month: 10, day: day, hour: hour, minute: minute))!
    }

    private func target(_ id: String = "m1") -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: node, subject: "Plans", sender: "Ada")
    }

    private func subject(
        targets: [SnoozeTarget]? = nil, newestIsMine: Bool = false, existing: SnoozedRow? = nil, now: Date? = nil
    ) -> RemindMePickerModel {
        let now = now ?? wednesday()
        return RemindMePickerModel(
            context: .init(targets: targets ?? [target()], newestIsMine: newestIsMine, existing: existing),
            now: { now }, calendar: calendar, locale: Locale(identifier: "en_US"), defaults: defaults,
            parser: TestCoreGrammar.reminderDateParser,
            remind: { [unowned self] targets, date, mode in
                calls.append((targets, date, mode))
                return ReminderBatchResult(accepted: targets, refused: [], wakeAt: date)
            },
            remove: { [unowned self] in removed.append($0) }
        )
    }

    /// Foundation puts a narrow no-break space before AM and PM.
    private func plainSpaces(_ text: String) -> String { text.replacingOccurrences(of: "\u{202F}", with: " ") }

    private func presetIDs(_ model: RemindMePickerModel) -> [String] { model.rows.map(\.id) }

    func testRowsAtNineAMOnAWednesday() {
        let model = subject()
        XCTAssertEqual(presetIDs(model), [
            "preset.laterToday", "preset.tomorrow", "preset.inTwoDays", "preset.nextWeek", "preset.inTwoWeeks", "pickDateAndTime",
        ])
        XCTAssertEqual(model.rows.map(model.title(for:)), ["Later today", "Tomorrow", "In 2 days", "Next week", "In 2 weeks", "Pick date & time…"])
        XCTAssertEqual(model.trailing(for: model.rows[1]).map(plainSpaces), "Thu 8:00 AM")
        XCTAssertEqual(model.highlightedRow?.id, "preset.laterToday", "the first row has ↩")
    }

    func testTypingShowsParsedRowFirst() {
        let model = subject()
        model.text = "fri 3pm"
        guard case let .parsed(date) = model.rows.first else { return XCTFail("\(model.rows)") }
        XCTAssertEqual(date, wednesday(15, 0, day: 30))
        XCTAssertEqual(plainSpaces(model.title(for: model.rows[0])), "Fri, Oct 30 · 3:00 PM")
        XCTAssertEqual(model.highlightedRow, model.rows.first, "↩ picks it")
    }

    func testUnparseableShowsPickADate() async {
        let model = subject()
        model.text = "fri blah"
        XCTAssertEqual(model.rows.first, .pickADate)
        XCTAssertEqual(model.title(for: .pickADate), "Pick a date")
        let result = await model.pick(.pickADate)
        XCTAssertNil(result)
        XCTAssertTrue(model.isPickingDate)
        XCTAssertEqual(model.customDate, wednesday(8, 0, day: 29), "prefilled with tomorrow 08:00")
        XCTAssertTrue(calls.isEmpty, "nothing is guessed")
    }

    func testLastUsedShownOnlyInFutureAndNotDuplicatingPreset() {
        defaults.set(wednesday(10), forKey: RemindMePickerModel.lastUsedKey)
        let rows = subject().rows
        XCTAssertEqual(rows.dropLast().last, .lastUsed(wednesday(10)), "after the presets, its ⌘6 last in the order")
        XCTAssertEqual(rows.last, .pickDateAndTime)
        XCTAssertEqual(subject().title(for: .lastUsed(wednesday(10))), "Last used")

        defaults.set(wednesday(8), forKey: RemindMePickerModel.lastUsedKey)
        XCTAssertFalse(presetIDs(subject()).contains("lastUsed"), "in the past")

        defaults.set(wednesday(8, 0, day: 29), forKey: RemindMePickerModel.lastUsedKey)
        XCTAssertFalse(presetIDs(subject()).contains("lastUsed"), "the same instant as Tomorrow")
    }

    func testPresetPickDoesNotWriteLastUsed() async {
        let model = subject()
        await model.pick(model.rows[1])
        XCTAssertEqual(calls.map(\.date), [wednesday(8, 0, day: 29)])
        XCTAssertNil(defaults.object(forKey: RemindMePickerModel.lastUsedKey))
    }

    func testTypingAndPickingACustomDateWriteLastUsed() async {
        let model = subject()
        model.text = "fri 3pm"
        await model.pick(model.rows[0])
        XCTAssertEqual(defaults.object(forKey: RemindMePickerModel.lastUsedKey) as? Date, wednesday(15, 0, day: 30))
        let custom = wednesday(11, 15, day: 31)
        await model.pickCustom(custom)
        XCTAssertEqual(defaults.object(forKey: RemindMePickerModel.lastUsedKey) as? Date, custom)
        XCTAssertEqual(calls.last?.date, custom)
    }

    func testAPastCustomDateIsRefusedAndStaysOpen() async {
        let model = subject()
        let result = await model.pickCustom(wednesday(8))
        XCTAssertNil(result)
        XCTAssertEqual(model.errorMessage, "That time has passed. Pick another.")
        XCTAssertTrue(calls.isEmpty)
    }

    func testModeGroupOnlyWhenNewestIsMineAndSingle() async {
        XCTAssertTrue(subject(newestIsMine: true).showsModeGroup)
        XCTAssertFalse(subject(newestIsMine: false).showsModeGroup)
        let several = subject(targets: [target("a"), target("b")], newestIsMine: true)
        XCTAssertFalse(several.showsModeGroup)
        XCTAssertEqual(several.mode, .standard)
        await several.pick(several.rows[0])
        XCTAssertEqual(calls.last?.mode, .standard)
        XCTAssertNil(defaults.string(forKey: RemindMePickerModel.lastModeKey), "written only while the group shows")
    }

    func testModeDefaultsToIfNoReplyThenRemembersLast() async {
        let first = subject(newestIsMine: true)
        XCTAssertEqual(first.mode, .ifNoReply)
        first.toggleMode()
        XCTAssertEqual(first.mode, .regardless)
        await first.pick(first.rows[0])
        XCTAssertEqual(calls.last?.mode, .regardless)
        XCTAssertEqual(subject(newestIsMine: true).mode, .regardless, "the last choice, per device")
    }

    func testExistingReminderShowsHeaderAndRemove() async {
        let row = SnoozedRow(jobID: "j", accountID: node, messageID: MessageID("m1"), subject: "Plans", sender: "Ada",
                             wakeAt: wednesday(15, 0, day: 30), mode: .regardless)
        let model = subject(existing: row)
        XCTAssertEqual(model.header.map(plainSpaces), "Comes back Fri 3:00 PM")
        XCTAssertEqual(model.rows.last, .removeReminder)
        XCTAssertEqual(model.title(for: .removeReminder), "Remove Reminder")
        await model.pick(.removeReminder)
        XCTAssertEqual(removed, [row])
        XCTAssertTrue(calls.isEmpty)

        await model.pick(model.rows[0])
        XCTAssertEqual(calls.last?.mode, .regardless, "a pick is Change Time, and keeps the reminder's mode")
        XCTAssertNil(subject().header)
    }

    func testAnnouncesTheParsedRowOrTheRefusalAndTheHighlight() {
        let model = subject()
        XCTAssertEqual(model.announcement.replacingOccurrences(of: "\u{202F}", with: " "), "Later today, Wed 6:00 PM")
        model.moveHighlight(by: 1)
        XCTAssertEqual(model.announcement.replacingOccurrences(of: "\u{202F}", with: " "), "Tomorrow, Thu 8:00 AM")
        model.text = "fri 3pm"
        XCTAssertEqual(model.announcement.replacingOccurrences(of: "\u{202F}", with: " "), "Fri, Oct 30 · 3:00 PM")
        model.text = "fri blah"
        XCTAssertEqual(model.announcement, "That time wasn't understood. Pick a date.")
    }

    /// The popover can open under a resting pointer: ↩ still means the first row.
    func testAPointerThatHasNotMovedDoesNotTakeTheHighlight() {
        let model = subject()
        model.hover(over: model.rows[4], pointerMoved: false)
        XCTAssertEqual(model.highlightedRow?.id, "preset.laterToday")
        model.hover(over: model.rows[4], pointerMoved: true)
        XCTAssertEqual(model.highlightedRow?.id, "preset.inTwoWeeks")
    }

    func testMoveHighlightWrapsAndTypingResetsIt() {
        let model = subject()
        model.moveHighlight(by: 1)
        XCTAssertEqual(model.highlightedRow?.id, "preset.tomorrow")
        model.moveHighlight(by: -2)
        XCTAssertEqual(model.highlightedRow?.id, "pickDateAndTime")
        model.text = "x"
        XCTAssertEqual(model.highlightedRow, .pickADate)
    }

    func testShortcutsStayOnTheirPresetsInEveryState() {
        let evening = subject(now: wednesday(20))
        XCTAssertNil(evening.row(forShortcut: 1), "Later today is hidden from 19:00")
        XCTAssertEqual(evening.row(forShortcut: 2)?.id, "preset.tomorrow")
        defaults.set(wednesday(21), forKey: RemindMePickerModel.lastUsedKey)
        let withLastUsed = subject(now: wednesday(20))
        XCTAssertEqual(withLastUsed.rows.first?.id, "preset.tomorrow", "the numbers read ⌘2 … ⌘6, top to bottom")
        XCTAssertEqual(withLastUsed.rows.compactMap(withLastUsed.shortcut(for:)), [2, 3, 4, 5, 6])
        XCTAssertEqual(withLastUsed.row(forShortcut: 2)?.id, "preset.tomorrow")
        XCTAssertEqual(withLastUsed.row(forShortcut: 6)?.id, "lastUsed")
        XCTAssertEqual(withLastUsed.shortcut(for: .lastUsed(wednesday(21))), 6)
    }

    func testMultiSelectionMakesOneJobPerConversation() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let (model, picker) = realModel(scheduling, targets: [target("a"), target("b"), target("c")])
        await picker.pick(picker.rows[1])
        let stored = await scheduling.stored
        XCTAssertEqual(stored.count, 3)
        XCTAssertEqual(Set(stored.values.map(\.job.dueAt)), [wednesday(8, 0, day: 29)])
        XCTAssertEqual(model.notice?.title, "3 reminders set")
        XCTAssertTrue(model.requestedTargets.isEmpty)
    }

    /// Review Focus 6, through the toast.
    func testBatchUndoCancelsOnlyAcceptedJobs() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.refuseScheduling(ofJobs: ["sjob-2"])
        let (model, picker) = realModel(scheduling, targets: [target("a"), target("b"), target("c")])
        await picker.pick(picker.rows[1])
        let toast = try XCTUnwrap(model.notice)
        XCTAssertTrue(toast.title.hasPrefix("2 reminders set."), toast.title)
        XCTAssertTrue(toast.title.contains("Plans"), "the toast names what was refused: \(toast.title)")
        await model.undo(toast)
        let stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1", "sjob-3"])
        XCTAssertEqual(Set(stored.values.map(\.job.dueAt)), [wednesday()], "only the accepted come back")
    }

    func testTheModelBuildsItsPickerFromTheConversation() async {
        let scheduling = FakeNodeSchedulingClient()
        let (model, picker) = realModel(scheduling, targets: [target("a")], newestIsMine: { $0.messageID.rawValue == "a" })
        XCTAssertTrue(picker.showsModeGroup)
        await picker.pick(picker.rows[0])
        XCTAssertEqual(model.rows.first?.mode, .ifNoReply)
    }

    private func realModel(
        _ scheduling: FakeNodeSchedulingClient, targets: [SnoozeTarget], newestIsMine: @escaping (SnoozeTarget) -> Bool = { _ in false }
    ) -> (SnoozedMailModel, RemindMePickerModel) {
        var next = 0
        let now = wednesday()
        let model = SnoozedMailModel(
            scheduling: scheduling, gate: PerAccountFeatureGate { _, _ in .available }, accounts: { [node] in [node] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") },
            now: { now }, makeID: { next += 1; return "sjob-\(next)" }, calendar: calendar, locale: Locale(identifier: "en_US"),
            newestIsMine: newestIsMine, pickerDefaults: defaults
        )
        model.requestedTargets = targets
        model.reminderDateParser = TestCoreGrammar.reminderDateParser
        return (model, model.makePicker(for: targets))
    }

    /// Saturday: In 2 days and Next week are both Monday 08:00. The nearer name stays.
    func testRowsAtTheSameInstantShowOnce() {
        let model = subject(now: wednesday(9, day: 31))
        let ids = presetIDs(model)
        XCTAssertTrue(ids.contains("preset.inTwoDays"), "\(ids)")
        XCTAssertFalse(ids.contains("preset.nextWeek"), "\(ids)")
        XCTAssertEqual(ids.filter { $0 == "preset.tomorrow" }.count, 1)
    }

    /// Every preset's trailing time reads "Mon 8:00 AM", today's and two weeks' too.
    func testPresetRowsShareOneTimeFormat() {
        let model = subject(now: wednesday())
        for row in model.rows {
            guard case .preset = row else { continue }
            let text = plainSpaces(model.trailing(for: row) ?? "")
            XCTAssertNotNil(text.range(of: #"^[A-Z][a-z]{2} \d{1,2}:\d{2}"#, options: .regularExpression), text)
        }
    }

    /// Compose's follow-up is this picker too: a pick sets the composer's time.
    func testComposePickerSetsTheFollowUp() async {
        var picked: Date?
        let model = RemindMePickerModel.forCompose(setFollowUp: { picked = $0 }, parser: TestCoreGrammar.reminderDateParser, now: { self.wednesday() }, calendar: calendar, locale: Locale(identifier: "en_US"), defaults: defaults)
        XCTAssertFalse(model.showsModeGroup)
        let row = model.rows.first { $0.id == "preset.tomorrow" }!
        _ = await model.pick(row)
        XCTAssertEqual(picked, wednesday(8, day: 29))
    }

    #if os(macOS)
    /// In a system popover its parent stays the key window: the keys are still the popover's.
    func testThePopoverTakesKeysWhileItsParentIsKey() {
        let parent = NSWindow(contentRect: .zero, styleMask: [], backing: .buffered, defer: true)
        let child = NSWindow(contentRect: .zero, styleMask: [], backing: .buffered, defer: true)
        let other = NSWindow(contentRect: .zero, styleMask: [], backing: .buffered, defer: true)
        parent.addChildWindow(child, ordered: .above)
        defer { parent.removeChildWindow(child) }
        XCTAssertTrue(RemindMeKeyWindow.takesKeys(child, keyWindow: parent))
        XCTAssertTrue(RemindMeKeyWindow.takesKeys(child, keyWindow: child))
        XCTAssertFalse(RemindMeKeyWindow.takesKeys(child, keyWindow: other))
        XCTAssertFalse(RemindMeKeyWindow.takesKeys(child, keyWindow: nil))
    }
    #endif
}
