#if os(macOS)
import AppKit
import WebKit
import XCTest
@testable import PlainpostUI

final class MailKeyMapTests: XCTestCase {
    private let open = MailKeyGuards(
        keyWindowIsMailWindow: true, firstResponderIsText: false, firstResponderInWebView: false,
        hasSheet: false, paletteOpen: false, voiceOverRunning: false)
    private let t0 = Date(timeIntervalSince1970: 1_000)

    private func key(_ characters: String, _ modifiers: Set<MailKeyModifier> = [], isRepeat: Bool = false,
                     special: MailSpecialKey? = nil) -> MailKeyEvent {
        MailKeyEvent(characters: characters, modifiers: modifiers, isRepeat: isRepeat, specialKey: special)
    }

    private func resolve(
        _ map: inout MailKeyMap, _ event: MailKeyEvent, focus: MailKeyFocus = .list,
        guards: MailKeyGuards? = nil, pending: Bool = false, hasSelection: Bool = false, at now: Date? = nil
    ) -> MailKeyMap.Outcome {
        map.resolve(
            event, focus: focus, guards: guards ?? open, isSendPending: pending, hasSelection: hasSelection,
            now: now ?? t0)
    }

    private func one(_ event: MailKeyEvent, focus: MailKeyFocus = .list, guards: MailKeyGuards? = nil,
                     pending: Bool = false, hasSelection: Bool = false) -> MailKeyMap.Outcome {
        var map = MailKeyMap()
        return resolve(&map, event, focus: focus, guards: guards, pending: pending, hasSelection: hasSelection)
    }

    // MARK: Reminders and Scheduled

    private func reminderKeys(_ event: MailKeyEvent, focus: MailKeyFocus, batch: Bool = false, pending: Bool = false) -> MailKeyMap.Outcome {
        var map = MailKeyMap()
        return map.resolve(event, focus: focus, guards: open, isSendPending: pending, canUndoReminder: batch, now: t0)
    }

    func testZUndoesTheNewestReminderBatchInRemindersAndScheduled() {
        for focus in [MailKeyFocus.utility, .specialList] {
            XCTAssertEqual(reminderKeys(key("z"), focus: focus, batch: true), .command(.undo), "\(focus)")
            XCTAssertEqual(reminderKeys(key("Z", [.shift]), focus: focus, batch: true), .command(.undo), "\(focus)")
            XCTAssertEqual(reminderKeys(key("z"), focus: focus), .pass, "nothing to undo, \(focus)")
            XCTAssertEqual(reminderKeys(key("z"), focus: focus, pending: true), .command(.undo), "a pending send, \(focus)")
            XCTAssertEqual(reminderKeys(key("z", [.command]), focus: focus, batch: true), .pass, "⌘Z stays Edit's, \(focus)")
        }
    }

    func testJKAndReturnWorkOnReminderRowsAndNothingElseDoes() {
        XCTAssertEqual(reminderKeys(key("j"), focus: .specialList), .command(.next))
        XCTAssertEqual(reminderKeys(key("k"), focus: .specialList), .command(.previous))
        XCTAssertEqual(reminderKeys(key("j", isRepeat: true), focus: .specialList), .command(.next), "held J keeps moving")
        XCTAssertEqual(reminderKeys(key("", special: .return), focus: .specialList), .command(.open))
        XCTAssertEqual(reminderKeys(key("", special: .downArrow), focus: .specialList), .command(.next))
        XCTAssertEqual(reminderKeys(key("", special: .upArrow), focus: .specialList), .command(.previous))
        for character in ["e", "h", "s", "u", "#", "!", "l", "v", "x", "c", "r", "f", "?", "/"] {
            XCTAssertEqual(reminderKeys(key(character), focus: .specialList), .pass, character)
        }
        XCTAssertEqual(reminderKeys(key("J", [.shift]), focus: .specialList), .pass, "no selection here")
        XCTAssertEqual(reminderKeys(key("", special: .escape), focus: .specialList), .pass)
        XCTAssertEqual(reminderKeys(key("", special: .tab), focus: .specialList), .pass)
        XCTAssertEqual(reminderKeys(key("", [.command], special: .downArrow), focus: .specialList), .pass)
        XCTAssertEqual(reminderKeys(key("j"), focus: .utility), .pass, "Scheduled has no J/K")
        var map = MailKeyMap()
        XCTAssertEqual(map.resolve(key("g"), focus: .specialList, guards: open, isSendPending: false, now: t0), .swallow)
        XCTAssertEqual(map.resolve(key("i"), focus: .specialList, guards: open, isSendPending: false, now: t0), .command(.go(.inbox)))
    }

    func testIOpensAskWithSummarize() {
        XCTAssertEqual(one(key("i"), focus: .reader), .command(.summary))
    }

    func testIIgnoredInTextFields() {
        let inText = MailKeyGuards(
            keyWindowIsMailWindow: true, firstResponderIsText: true, firstResponderInWebView: false,
            hasSheet: false, paletteOpen: false, voiceOverRunning: false)
        XCTAssertEqual(one(key("i"), focus: .reader, guards: inText), .pass)
    }

    func testEIsDoneInListAndReader() {
        XCTAssertEqual(one(key("e"), focus: .list), .command(.done))
        XCTAssertEqual(one(key("e"), focus: .reader), .command(.done))
    }

    func testShiftEIsNotDone() {
        XCTAssertEqual(one(key("E", [.shift])), .command(.notDone))
        XCTAssertEqual(one(key("S", [.shift])), .pass)
    }

    func testShiftMIsMute() {
        XCTAssertEqual(one(key("M", [.shift]), focus: .list), .command(.mute))
        XCTAssertEqual(one(key("M", [.shift]), focus: .reader), .command(.mute))
        XCTAssertEqual(one(key("m"), focus: .list), .pass, "plain M does nothing")
        XCTAssertEqual(one(key("M", [.shift]), focus: .none), .pass)
    }

    func testReturnOpensInListAndRepliesAllInReader() {
        XCTAssertEqual(one(key("\r", special: .return), focus: .list), .command(.open))
        XCTAssertEqual(one(key("\r", special: .return), focus: .reader), .command(.replyAll))
        XCTAssertEqual(one(key("\u{1B}", special: .escape), focus: .list, hasSelection: true), .command(.back))
        XCTAssertEqual(one(key("\u{1B}", special: .escape), focus: .reader), .command(.back))
    }

    /// Esc in the list with nothing selected has nothing to do, so it passes through: the
    /// floating drawer's Close Folders (`.cancelAction`) and the system get it.
    func testEscInTheListWithoutASelectionPasses() {
        XCTAssertEqual(one(key("\u{1B}", special: .escape), focus: .list), .pass)
        XCTAssertEqual(one(key("\u{1B}", special: .escape), focus: .reader, hasSelection: false), .command(.back))
    }

    /// The floating drawer counts as an open palette: J, K and E don't move or act on the
    /// list behind it.
    func testFloatingDrawerOpenPassesSingleKeys() {
        var drawer = open
        drawer.paletteOpen = MailKeyGuards.overlayOpen(
            commandCenter: false, commandSurfaces: false, movePalette: false, shortcutList: false, floatingDrawer: true)
        XCTAssertTrue(drawer.paletteOpen)
        for event in [key("j"), key("k"), key("e"), key("\u{1B}", special: .escape)] {
            XCTAssertEqual(one(event, guards: drawer, hasSelection: true), .pass, "\(event)")
        }
        XCTAssertFalse(MailKeyGuards.overlayOpen(
            commandCenter: false, commandSurfaces: false, movePalette: false, shortcutList: false, floatingDrawer: false))
    }

    /// ⌘A selects every loaded row of the list; in a text field, a web view or the reader it
    /// stays the system's Select All.
    func testCommandASelectsAllOnlyInTheList() {
        XCTAssertEqual(one(key("a", [.command]), focus: .list), .command(.selectAll))
        XCTAssertEqual(one(key("a", [.command]), focus: .reader), .pass)
        XCTAssertEqual(one(key("a", [.command]), focus: .none), .pass)
        XCTAssertEqual(one(key("a", [.command, .shift]), focus: .list), .pass)
        var text = open
        text.firstResponderIsText = true
        XCTAssertEqual(one(key("a", [.command]), guards: text), .pass)
        XCTAssertEqual(one(key("a", [.command], isRepeat: true)), .pass)
    }

    func testTextResponderBlocksSingleKeys() {
        var g = open
        g.firstResponderIsText = true
        XCTAssertEqual(one(key("e"), guards: g), .pass)
        XCTAssertEqual(one(key("z"), guards: g, pending: true), .pass)
    }

    func testWebViewFocusBlocksSingleKeys() {
        var g = open
        g.firstResponderInWebView = true
        XCTAssertEqual(one(key("j"), focus: .reader, guards: g), .pass)
    }

    @MainActor
    func testWebViewAncestorIsDetected() {
        let web = WKWebView()
        let child = NSView()
        web.addSubview(child)
        XCTAssertTrue(MailKeyMonitor.isInWebView(child))
        XCTAssertFalse(MailKeyMonitor.isInWebView(NSView()))
        XCTAssertFalse(MailKeyMonitor.isInWebView(nil))
    }

    func testSheetPaletteAndVoiceOverBlock() {
        for edit: (inout MailKeyGuards) -> Void in [
            { $0.hasSheet = true }, { $0.paletteOpen = true }, { $0.voiceOverRunning = true },
            { $0.keyWindowIsMailWindow = false },
        ] {
            var g = open
            edit(&g)
            XCTAssertEqual(one(key("e"), guards: g), .pass)
        }
    }

    func testCommandModifiedKeysPass() {
        XCTAssertEqual(one(key("e", [.command])), .pass)
        XCTAssertEqual(one(key("e", [.option])), .pass)
        XCTAssertEqual(one(key("e", [.control])), .pass)
        XCTAssertEqual(one(key("z", [.command]), pending: true), .pass, "⌘Z stays Edit's Undo")
    }

    func testCommandArrowsGoToTopAndBottom() {
        XCTAssertEqual(one(key("", [.command], special: .upArrow)), .command(.top))
        XCTAssertEqual(one(key("", [.command], special: .downArrow)), .command(.bottom))
    }

    /// ↑/↓ move the list's focused row whichever view has the keyboard (the table is rarely
    /// first responder), ⇧↑/⇧↓ extend the selection, and held arrows keep going. In the
    /// reader they scroll the message.
    func testArrowsMoveTheListAsJAndK() {
        XCTAssertEqual(one(key("", special: .downArrow)), .command(.next))
        XCTAssertEqual(one(key("", special: .upArrow)), .command(.previous))
        XCTAssertEqual(one(key("", [.shift], special: .downArrow)), .command(.extendDown))
        XCTAssertEqual(one(key("", [.shift], special: .upArrow)), .command(.extendUp))
        XCTAssertEqual(one(key("", isRepeat: true, special: .downArrow)), .command(.next), "held ↓ keeps moving")
        XCTAssertEqual(one(key("", special: .downArrow), focus: .reader), .pass)
        XCTAssertEqual(one(key("", isRepeat: true, special: .upArrow), focus: .reader), .pass)
        XCTAssertEqual(one(key("", [.option], special: .downArrow)), .pass)
        XCTAssertEqual(one(key("", special: .downArrow), focus: .utility), .pass)
        XCTAssertEqual(one(key("", special: .downArrow), focus: .none), .pass)
        let typing = MailKeyGuards(
            keyWindowIsMailWindow: true, firstResponderIsText: true, firstResponderInWebView: false,
            hasSheet: false, paletteOpen: false, voiceOverRunning: false)
        XCTAssertEqual(one(key("", special: .downArrow), guards: typing), .pass, "a text field keeps its arrows")
        let palette = MailKeyGuards(
            keyWindowIsMailWindow: true, firstResponderIsText: false, firstResponderInWebView: false,
            hasSheet: false, paletteOpen: true, voiceOverRunning: false)
        XCTAssertEqual(one(key("", special: .downArrow), guards: palette), .pass, "an open palette takes them")
    }

    func testRepeatOnlyForJK() {
        XCTAssertEqual(one(key("j", isRepeat: true)), .command(.next))
        XCTAssertEqual(one(key("k", isRepeat: true)), .command(.previous))
        XCTAssertEqual(one(key("e", isRepeat: true)), .pass)
        XCTAssertEqual(one(key("z", isRepeat: true), pending: true), .pass, "a held key undoes once")
    }

    func testGChordGoesToTarget() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g")), .swallow)
        XCTAssertEqual(resolve(&map, key("e"), at: t0.addingTimeInterval(1.4)), .command(.go(.done)))
        XCTAssertEqual(resolve(&map, key("e"), at: t0.addingTimeInterval(1.5)), .command(.done), "the chord is spent")
    }

    func testEveryGoTargetHasAKey() {
        let pairs: [(String, MailGoTarget)] = [
            ("i", .inbox), ("s", .starred), ("d", .drafts), ("t", .sent), ("e", .done),
            ("m", .muted), ("a", .allInboxes), ("l", .labelPicker), ("h", .reminders),
        ]
        XCTAssertEqual(Set(pairs.map(\.1)), Set(MailGoTarget.allCases))
        for (character, target) in pairs {
            var map = MailKeyMap()
            _ = resolve(&map, key("g"))
            XCTAssertEqual(resolve(&map, key(character)), .command(.go(target)))
        }
    }

    func testChordWithUnknownSecondKeyIsSwallowed() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g")), .swallow)
        XCTAssertEqual(resolve(&map, key("x")), .swallow)
        XCTAssertEqual(resolve(&map, key("x")), .command(.toggleSelect))
    }

    func testChordTimesOut() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g")), .swallow)
        XCTAssertEqual(resolve(&map, key("e"), at: t0.addingTimeInterval(1.6)), .command(.done))
    }

    func testFailingGuardClearsAPendingChord() {
        var map = MailKeyMap()
        _ = resolve(&map, key("g"))
        var g = open
        g.hasSheet = true
        XCTAssertEqual(resolve(&map, key("e"), guards: g), .pass)
        XCTAssertEqual(resolve(&map, key("e")), .command(.done))
    }

    func testZUndoesPendingSendFirst() {
        XCTAssertEqual(one(key("z"), focus: .none, pending: true), .command(.undo))
        XCTAssertEqual(one(key("Z", [.shift]), focus: .list, pending: true), .command(.undo), "Shift-Z too")
        XCTAssertEqual(one(key("z"), focus: .reader, pending: true), .command(.undo))
    }

    func testZWithNothingPendingUndoesTheNewestMailAction() {
        XCTAssertEqual(one(key("z"), focus: .list), .command(.undo))
        XCTAssertEqual(one(key("z"), focus: .none), .pass)
    }

    /// Agent Approvals and AI Index Status in the mail window: G I (and the other G chords)
    /// return to the mail; every other key stays theirs.
    func testUtilityPagesTakeOnlyTheGChord() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g"), focus: .utility), .swallow)
        XCTAssertEqual(resolve(&map, key("i"), focus: .utility), .command(.go(.inbox)))
        for character in ["e", "j", "s", "c", "#", "/", "?", "x"] {
            XCTAssertEqual(one(key(character), focus: .utility, hasSelection: true), .pass, character)
        }
        XCTAssertEqual(one(key("", special: .return), focus: .utility), .pass)
        XCTAssertEqual(one(key("", special: .escape), focus: .utility, hasSelection: true), .pass)
        XCTAssertEqual(one(key("z"), focus: .utility), .pass)
        XCTAssertEqual(one(key("z"), focus: .utility, pending: true), .command(.undo))
        XCTAssertEqual(one(key("", [.command], special: .downArrow), focus: .utility), .pass, "⌘↓ stays the page's")
    }

    func testNoFocusPassesActions() {
        XCTAssertEqual(one(key("e"), focus: .none), .pass)
        XCTAssertEqual(one(key("g"), focus: .none), .pass)
        XCTAssertEqual(one(key("\u{1B}", special: .escape), focus: .none), .pass)
    }

    func testTheRestOfTheKeySet() {
        let expected: [(String, Set<MailKeyModifier>, MailKeyFocus, MailKeyCommand)] = [
            ("j", [], .list, .next), ("k", [], .list, .previous), ("J", [.shift], .list, .extendDown),
            ("K", [.shift], .list, .extendUp), ("n", [], .reader, .nextMessage), ("p", [], .reader, .previousMessage),
            ("h", [], .list, .remind), ("s", [], .list, .star), ("u", [], .list, .toggleRead),
            ("#", [.shift], .list, .trash), ("!", [.shift], .list, .spam), ("l", [], .list, .label),
            ("v", [], .list, .move), ("x", [], .list, .toggleSelect), ("c", [], .list, .compose),
            ("r", [], .reader, .reply), ("f", [], .reader, .forward), ("/", [], .list, .search),
            ("?", [.shift], .list, .shortcutList),
        ]
        for (character, modifiers, focus, command) in expected {
            XCTAssertEqual(one(key(character, modifiers), focus: focus), .command(command), character)
        }
        XCTAssertEqual(one(key("n"), focus: .list), .pass, "N and P walk messages in an open conversation")
    }

    /// ⌫ and ⌦ trash the focused row or the open conversation, as # does; never in a text field,
    /// held, with ⇧, or where mail keys don't act.
    func testDeleteKeyTrashes() {
        let delete = key("\u{7F}", special: .delete)
        XCTAssertEqual(one(delete, focus: .list), .command(.trash))
        XCTAssertEqual(one(delete, focus: .reader), .command(.trash))
        XCTAssertEqual(one(key("\u{7F}", isRepeat: true, special: .delete), focus: .list), .pass, "a held ⌫ trashes once")
        XCTAssertEqual(one(key("\u{7F}", [.shift], special: .delete), focus: .list), .pass)
        XCTAssertEqual(one(delete, focus: .utility), .pass)
        var text = open
        text.firstResponderIsText = true
        XCTAssertEqual(one(delete, guards: text), .pass, "⌫ in a text field deletes text")
    }

    /// German and other layouts type "/" with Shift (⇧7): it still searches, like # ! and ?.
    func testSlashSearchesWhenTheLayoutNeedsShift() {
        XCTAssertEqual(one(key("/", [.shift]), focus: .list), .command(.search))
        XCTAssertEqual(one(key("/"), focus: .reader), .command(.search))
        XCTAssertEqual(one(key("/", [.shift]), focus: .none), .pass)
    }

    /// Holding G repeats it; the repeats are swallowed and the chord still waits for its key.
    func testGRepeatsWhileAChordIsPendingAreSwallowed() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g")), .swallow)
        XCTAssertEqual(resolve(&map, key("g", isRepeat: true), at: t0.addingTimeInterval(0.3)), .swallow)
        XCTAssertEqual(resolve(&map, key("g", isRepeat: true), at: t0.addingTimeInterval(0.4)), .swallow)
        XCTAssertEqual(resolve(&map, key("i"), at: t0.addingTimeInterval(0.5)), .command(.go(.inbox)))
        XCTAssertEqual(resolve(&map, key("g", isRepeat: true)), .pass, "with no chord pending a repeat passes")
    }

    // MARK: NSEvent mapping

    @MainActor
    private func nsKey(
        _ characters: String, keyCode: UInt16, flags: NSEvent.ModifierFlags = [], isRepeat: Bool = false
    ) throws -> MailKeyEvent {
        let event = try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: flags, timestamp: 0, windowNumber: 0,
            context: nil, characters: characters, charactersIgnoringModifiers: characters,
            isARepeat: isRepeat, keyCode: keyCode))
        return MailKeyMonitor.keyEvent(from: event)
    }

    @MainActor
    func testKeyEventMapsSpecialKeyCodes() throws {
        XCTAssertEqual(try nsKey("\r", keyCode: 36).specialKey, .return)
        XCTAssertEqual(try nsKey("\u{03}", keyCode: 76).specialKey, .return, "keypad Enter")
        XCTAssertEqual(try nsKey("\u{1B}", keyCode: 53).specialKey, .escape)
        XCTAssertEqual(try nsKey("\u{F700}", keyCode: 126).specialKey, .upArrow)
        XCTAssertEqual(try nsKey("\u{F701}", keyCode: 125).specialKey, .downArrow)
        XCTAssertNil(try nsKey("e", keyCode: 14).specialKey)
        XCTAssertEqual(try nsKey("\t", keyCode: 48).specialKey, .tab)
        XCTAssertEqual(try nsKey("\u{19}", keyCode: 48, flags: [.shift]).specialKey, .tab, "⇧Tab")
    }

    @MainActor
    func testKeyEventCarriesCharactersModifiersAndRepeat() throws {
        let shifted = try nsKey("E", keyCode: 14, flags: [.shift], isRepeat: true)
        XCTAssertEqual(shifted, MailKeyEvent(characters: "E", modifiers: [.shift], isRepeat: true, specialKey: nil))
        XCTAssertEqual(try nsKey("z", keyCode: 6, flags: [.command, .option, .control]).modifiers,
                       [.command, .option, .control])
        XCTAssertEqual(try nsKey("z", keyCode: 6, flags: [.capsLock]).modifiers, [], "Caps Lock isn't a modifier")
    }

    /// Arrow keys carry fn on their own; it's dropped so ⌘↑ reads as ⌘ alone. Other keys keep it.
    @MainActor
    func testKeyEventDropsFunctionOnlyForArrows() throws {
        XCTAssertEqual(try nsKey("\u{F700}", keyCode: 126, flags: [.function, .numericPad, .command]).modifiers, [.command])
        XCTAssertEqual(try nsKey("\u{F701}", keyCode: 125, flags: [.function]).modifiers, [])
        XCTAssertEqual(try nsKey("e", keyCode: 14, flags: [.function]).modifiers, [.function])
        var map = MailKeyMap()
        let top = try nsKey("\u{F700}", keyCode: 126, flags: [.function, .numericPad, .command])
        XCTAssertEqual(resolve(&map, top), .command(.top))
    }

    /// On a non-Latin layout (Ukrainian, Russian) the letter keys type Cyrillic; they act as the
    /// key's letter on the ASCII-capable layout, so J is still J.
    @MainActor
    func testNonLatinLayoutFallsBackToTheKeyPosition() throws {
        XCTAssertEqual(try nsKey("о", keyCode: 38).characters, "j")
        XCTAssertEqual(try nsKey("у", keyCode: 14).characters, "e")
        XCTAssertEqual(try nsKey("У", keyCode: 14, flags: [.shift]).characters, "E", "⇧E keeps its Shift")
        XCTAssertEqual(try nsKey("п", keyCode: 5).characters, "g")
        XCTAssertEqual(try nsKey("я", keyCode: 6).characters, "z")
        XCTAssertEqual(try nsKey("e", keyCode: 14).characters, "e", "a Latin layout keeps its own letter")
        XCTAssertEqual(try nsKey("ö", keyCode: 41).characters, "ö", "a non-letter key keeps its character")
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, try nsKey("о", keyCode: 38)), .command(.next))
        XCTAssertEqual(resolve(&map, try nsKey("у", keyCode: 14)), .command(.done))
    }

    // MARK: Tab / ⇧Tab

    private func tab(_ modifiers: Set<MailKeyModifier> = [], isRepeat: Bool = false) -> MailKeyEvent {
        key("\t", modifiers, isRepeat: isRepeat, special: .tab)
    }

    func testTabAndShiftTabStepThroughSplitsOnTheList() {
        var map = MailKeyMap()
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: open, isSendPending: false, showsSplitTabs: true, now: t0),
                       .command(.nextSplit))
        XCTAssertEqual(map.resolve(tab([.shift]), focus: .list, guards: open, isSendPending: false, showsSplitTabs: true, now: t0),
                       .command(.previousSplit))
        XCTAssertEqual(map.resolve(tab(isRepeat: true), focus: .list, guards: open, isSendPending: false,
                                   showsSplitTabs: true, now: t0), .command(.nextSplit), "a held Tab keeps stepping")
    }

    func testTabIgnoredOutsideInboxAndInTextFields() {
        var map = MailKeyMap()
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: open, isSendPending: false, showsSplitTabs: false, now: t0),
                       .pass, "a list without split tabs keeps Tab")
        XCTAssertEqual(map.resolve(tab(), focus: .reader, guards: open, isSendPending: false, showsSplitTabs: true, now: t0),
                       .pass, "the reader keeps Tab")
        XCTAssertEqual(map.resolve(tab(), focus: .none, guards: open, isSendPending: false, showsSplitTabs: true, now: t0), .pass)
        var text = open
        text.firstResponderIsText = true
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: text, isSendPending: false, showsSplitTabs: true, now: t0),
                       .pass, "a text field keeps Tab")
        var sheet = open
        sheet.hasSheet = true
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: sheet, isSendPending: false, showsSplitTabs: true, now: t0), .pass)
        var palette = open
        palette.paletteOpen = true
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: palette, isSendPending: false, showsSplitTabs: true, now: t0), .pass)
        var voiceOver = open
        voiceOver.voiceOverRunning = true
        XCTAssertEqual(map.resolve(tab(), focus: .list, guards: voiceOver, isSendPending: false, showsSplitTabs: true, now: t0), .pass)
        XCTAssertEqual(map.resolve(tab([.control]), focus: .list, guards: open, isSendPending: false, showsSplitTabs: true, now: t0),
                       .pass, "⌃Tab isn't ours")
    }

    func testBIsNewEventInTheMailOnly() {
        XCTAssertEqual(one(key("b"), focus: .list), .command(.newEventFromConversation))
        XCTAssertEqual(one(key("b"), focus: .reader), .command(.newEventFromConversation))
        XCTAssertEqual(one(key("b", isRepeat: true), focus: .reader), .pass)
        XCTAssertEqual(one(key("b"), focus: .calendar), .pass)
        XCTAssertEqual(one(key("b"), focus: .none), .pass)
        XCTAssertEqual(one(key("b"), focus: .utility), .pass)
    }

    func testAnOpenEventFormTakesTheMailKeysAway() {
        XCTAssertTrue(MailKeyGuards.overlayOpen(
            commandCenter: false, commandSurfaces: false, movePalette: false, shortcutList: false, floatingDrawer: false, calendarForm: true
        ))
    }

    func testCalendarFocusKeys() {
        XCTAssertEqual(one(key("c"), focus: .calendar), .command(.calendar(.newEvent)))
        XCTAssertEqual(one(key("t"), focus: .calendar), .command(.calendar(.today)))
        XCTAssertEqual(one(key("j"), focus: .calendar), .command(.calendar(.next)))
        XCTAssertEqual(one(key("k"), focus: .calendar), .command(.calendar(.previous)))
        XCTAssertEqual(one(key("\r", special: .return), focus: .calendar), .command(.calendar(.openSelected)))
        XCTAssertEqual(one(key("j", isRepeat: true), focus: .calendar), .command(.calendar(.next)), "held J keeps going")
        XCTAssertEqual(one(key("d"), focus: .calendar), .command(.calendar(.mode(.day))))
        XCTAssertEqual(one(key("w"), focus: .calendar), .command(.calendar(.mode(.week))))
        XCTAssertEqual(one(key("a"), focus: .calendar), .command(.calendar(.mode(.agenda))))
        XCTAssertEqual(one(key("3"), focus: .calendar), .command(.calendar(.mode(.threeDay))))
        XCTAssertEqual(one(key("m"), focus: .calendar), .command(.calendar(.mode(.month))))
        XCTAssertEqual(one(key("d", isRepeat: true), focus: .calendar), .pass, "a held D switches once")
        XCTAssertEqual(one(key("c", isRepeat: true), focus: .calendar), .pass)
    }

    func testCalendarKeysPassInTextFields() {
        let typing = MailKeyGuards(
            keyWindowIsMailWindow: true, firstResponderIsText: true, firstResponderInWebView: false,
            hasSheet: false, paletteOpen: false, voiceOverRunning: false)
        XCTAssertEqual(one(key("c"), focus: .calendar, guards: typing), .pass)
        XCTAssertEqual(one(key("j"), focus: .calendar, guards: typing), .pass)
    }

    func testMailKeysPassInCalendarFocus() {
        for letter in ["e", "s", "u", "r", "f", "h", "l", "v", "x", "#", "/", "?"] {
            XCTAssertEqual(one(key(letter), focus: .calendar), .pass, letter)
        }
        XCTAssertEqual(one(key("C", [.shift]), focus: .calendar), .pass)
        XCTAssertEqual(one(key("c", [.command]), focus: .calendar), .pass)
        XCTAssertEqual(one(key("", [.command], special: .downArrow), focus: .calendar), .pass)
        XCTAssertEqual(one(key("z"), focus: .calendar), .pass)
        XCTAssertEqual(one(key("z"), focus: .calendar, pending: true), .command(.undo), "a pending send still undoes")
    }

    func testGChordFromCalendarGoesBackToMail() {
        var map = MailKeyMap()
        XCTAssertEqual(resolve(&map, key("g"), focus: .calendar), .swallow)
        XCTAssertEqual(resolve(&map, key("i"), focus: .calendar, at: t0.addingTimeInterval(0.5)), .command(.go(.inbox)))
    }
}

#endif
