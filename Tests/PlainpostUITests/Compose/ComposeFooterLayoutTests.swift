#if os(macOS)
import AppKit
import Combine
import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

/// The footer, one control language: Send · Send later · Remind me on the left; ⋯ and at most four
/// icons on the right, each with its id and its key in the tooltip.
@MainActor
final class ComposeFooterLayoutTests: XCTestCase {
    func testFooterOrderAndIdsOnMac() {
        let leading = ComposeFooterLayout.leading(showsSendLater: true, showsRemindMe: true)
        XCTAssertEqual(leading.map(\.identifier), ["compose.send", "compose.sendLater", "compose.remindMe"])
        let trailing = ComposeFooterLayout.trailing(showsMore: true, showsAI: true, showsWritingTools: true)
        XCTAssertEqual(
            trailing.map(\.identifier),
            ["compose.ai-bar.open", "compose.attach", "compose.voice", "compose.discard", "compose.more"],
            "r7 panel: the overflow goes at the end"
        )
        XCTAssertEqual(trailing.filter { $0 != .more }.count, ComposeFooterLayout.maximumIcons,
                       "r3 review: at most four icons besides ⋯")
    }

    /// r2 review: the sparkle and the wand side by side were two ambiguous AI buttons. One ✦
    /// button opens the AI bar (its More holds Writing Tools), or Writing Tools when AI is off.
    func testOneAIButtonHoldsAIAndWritingTools() {
        XCTAssertEqual(ComposeFooterLayout.trailing(showsMore: true, showsAI: false, showsWritingTools: true),
                       [.ai, .attach, .voice, .discard, .more])
        XCTAssertEqual(ComposeFooterLayout.trailing(showsMore: true, showsAI: true, showsWritingTools: false),
                       [.ai, .attach, .voice, .discard, .more])
        // The ✦ opens the bar straight away; Writing Tools only when AI is off.
        XCTAssertEqual(ComposeAIFooterAction.resolve(showsAI: true, showsWritingTools: true), .openBar)
        XCTAssertEqual(ComposeAIFooterAction.resolve(showsAI: true, showsWritingTools: false), .openBar)
        XCTAssertEqual(ComposeAIFooterAction.resolve(showsAI: false, showsWritingTools: true), .writingTools)
        XCTAssertNil(ComposeAIFooterAction.resolve(showsAI: false, showsWritingTools: false))
        XCTAssertEqual(ComposeAIFooterAction.writingToolsTitle, "Writing Tools…")
    }

    /// r4 review: the window's footer words looked larger than the reply's. Both are one
    /// `ComposeFooterBar` at one size: 13 pt words, the 24 pt Send (r10), 15 pt icons.
    func testOneFooterAtOneSize() {
        XCTAssertEqual(ComposeFooterLayout.textSize, 13)
        // Send is the kit's small primary capsule.
        XCTAssertEqual(PlainpostButtonMetrics.height(.small), 24)
        XCTAssertEqual(ComposeFooterLayout.iconSize, 15)
    }

    /// r4 panel: in the reader's card stack the reply's text starts on the messages' text
    /// column (card padding, the 24 pt avatar and its gap), not at compose's own 16 pt margin.
    func testTheReplyInTheReaderStackStartsOnTheMessageTextColumn() {
        XCTAssertEqual(
            PlainpostTokens.Shell.readerTextLeading,
            PlainpostTokens.Shell.readerCardPadding + PlainpostTokens.Shell.readerAvatarSize
                + ConversationMessagePanel.avatarSpacing
        )
        XCTAssertGreaterThan(PlainpostTokens.Shell.readerTextLeading, PlainpostTokens.Metrics.pageMargin)
    }

    /// Send · Send later · Remind me sit one 16 pt gap apart, glyph to glyph.
    func testTheSendGroupHasOneGap() {
        XCTAssertEqual(ComposeFooterLayout.textGap, 16)
        XCTAssertEqual(ComposeFooterLayout.leadingSpacing + 2 * ComposeFooterLayout.textButtonPadding, 16,
                       "between two text buttons")
        XCTAssertEqual(ComposeFooterLayout.textButtonPadding + ComposeFooterLayout.leadingSpacing
                       + ComposeFooterLayout.textButtonPadding, 16, "Send keeps a text button's padding after it")
    }

    /// r3 review: the row mixed three control languages. Formatting, snippets, the signature,
    /// the quote and Send Separately all live in ⋯, never in the row or the body.
    func testEverythingElseLivesInTheMoreMenu() {
        let full = ComposeMetaLine(
            signature: .chosen(name: "Work", bodyMarkdown: "Sam"), quote: .init(senderName: "Priya", isIncluded: true)
        )
        XCTAssertEqual(
            ComposeOverflowEntry.sections(canSendSeparately: true, formattingShown: false, showsSnippets: true, meta: full),
            [[.sendSeparately], [.formatting(isShown: false), .snippets], [.chooseSignature],
             [.showQuote, .includeQuote(isIncluded: true)]]
        )
        let bare = ComposeMetaLine(signature: nil, quote: nil)
        XCTAssertEqual(
            ComposeOverflowEntry.sections(canSendSeparately: false, formattingShown: nil, showsSnippets: false, meta: bare), [],
            "nothing to put in it: ⋯ is left out"
        )
        let empty = ComposeMetaLine(signature: .add, quote: .init(senderName: "Priya", isIncluded: false))
        XCTAssertEqual(
            ComposeOverflowEntry.sections(canSendSeparately: false, formattingShown: true, showsSnippets: false, meta: empty),
            [[.formatting(isShown: true)], [.addSignature], [.showQuote, .includeQuote(isIncluded: false)]]
        )
        XCTAssertEqual(
            ComposeOverflowEntry.sections(
                canSendSeparately: false, formattingShown: nil, showsSnippets: false,
                meta: ComposeMetaLine(signature: .inMessage, quote: nil)
            ),
            [[.signatureInMessage]]
        )
        XCTAssertEqual(ComposeOverflowEntry.formatting(isShown: false).title, "Show Formatting")
        XCTAssertEqual(ComposeOverflowEntry.formatting(isShown: true).title, "Hide Formatting")
        XCTAssertEqual(ComposeOverflowEntry.addSignature.title, "Add Signature…")
        XCTAssertEqual(ComposeOverflowEntry.includeQuote(isIncluded: true).title, "Leave Out Quoted Text")
        XCTAssertEqual(ComposeOverflowEntry.includeQuote(isIncluded: false).title, "Include Quoted Text")
        let entries: [ComposeOverflowEntry] = [
            .sendSeparately, .formatting(isShown: true), .snippets, .chooseSignature, .addSignature,
            .signatureInMessage, .showQuote, .includeQuote(isIncluded: true), .includeQuote(isIncluded: false),
        ]
        for entry in entries {
            XCTAssertNotNil(NSImage(systemSymbolName: entry.symbol, accessibilityDescription: nil), entry.symbol)
        }
        XCTAssertEqual(ComposeFooterItem.more.symbol, "ellipsis")
    }

    func testWhatAnAccountOrStateLacksIsLeftOut() {
        XCTAssertEqual(ComposeFooterLayout.leading(showsSendLater: false, showsRemindMe: false), [.send])
        XCTAssertEqual(ComposeFooterLayout.trailing(showsMore: false, showsAI: false, showsWritingTools: false),
                       [.attach, .voice, .discard])
    }

    /// The system's floating Writing Tools button hung outside the card; compose turns it off
    /// and offers Writing Tools in the footer instead.
    func testTheEditorHasNoFloatingWritingToolsButton() {
        let textView = NSTextView(frame: .zero)
        ComposeTextView.hideWritingToolsAffordance(textView)
        if textView.responds(to: NSSelectorFromString("allowsWritingToolsAffordance")) {
            XCTAssertEqual(textView.value(forKey: "allowsWritingToolsAffordance") as? Bool, false)
        }
    }

    func testTooltipsShowTheKeys() {
        XCTAssertEqual(ComposeFooterItem.send.help, "Send (⌘↩)")
        XCTAssertEqual(ComposeFooterItem.sendLater.help, "Send later (⇧⌘L)")
        XCTAssertEqual(ComposeFooterItem.remindMe.help, "Remind me (⇧⌘H)")
        XCTAssertEqual(ComposeFooterItem.snippets.help, "Snippets (⌘;)")
        XCTAssertEqual(ComposeFooterItem.attach.help, "Attach (⇧⌘A)")
        XCTAssertEqual(ComposeFooterItem.discard.help, "Discard (⇧⌘,)")
        XCTAssertEqual(ComposeFooterItem.voice.help, "Dictate")
    }

    /// One 15 pt regular line family, 12 pt glyph to glyph, Discard 12 pt further off; Writing
    /// Tools is in the ✦ menu as a wand, not the scalloped seal that read as an unknown badge.
    func testTheIconClusterIsOneFamily() {
        XCTAssertEqual(ComposeFooterLayout.iconSize, 15)
        XCTAssertEqual(ComposeFooterLayout.iconFrameSpacing + ComposeFooterLayout.iconFrame - ComposeFooterLayout.iconSize, 12)
        XCTAssertEqual(ComposeFooterLayout.destructiveGap, 12)
        XCTAssertEqual(ComposeFooterLayout.verticalPadding, 12)
        XCTAssertEqual(ComposeFooterLayout.rowPadding, PlainpostTokens.Metrics.pageMargin, "the footer sits on the page margin")
        let icons = ComposeFooterLayout.trailing(showsMore: true, showsAI: true, showsWritingTools: true)
        XCTAssertEqual(icons.compactMap(\.symbol), ["sparkles", "paperclip", "mic", "trash", "ellipsis"])
        XCTAssertEqual(ComposeAIFooterAction.writingToolsSymbol, "wand.and.sparkles")
        for symbol in icons.compactMap(\.symbol) {
            XCTAssertNotNil(NSImage(systemSymbolName: symbol, accessibilityDescription: nil), symbol)
            XCTAssertFalse(symbol.contains(".fill"), "line icons only: \(symbol)")
        }
        XCTAssertEqual(ComposeFooterItem.formatting.help, "Formatting (Markdown: ⌘B, ⌘I)")
    }

    func testANarrowCardCollapsesTheTextButtons() {
        XCTAssertTrue(ComposeFooterLayout.collapsesText(width: 519))
        XCTAssertFalse(ComposeFooterLayout.collapsesText(width: 520))
    }

    func testPlusMenuKeepsSendSeparatelyOnly() {
        XCTAssertEqual(ComposeActionsMenu.entries, [.sendSeparately])
    }

    func testWritingToolsInAIBarMore() {
        XCTAssertEqual(
            ComposeAIBarMoreMenu.Entry.allCases.map(\.title),
            ["Draft reply", "Adjust prompt…", "Proofread", "Break into paragraphs", "Translate to", "Expand text", "Shorten text",
             "Make more friendly", "Make more neutral", "Make more formal", "Make clearer"]
        )
    }

    func testEditSignaturesAsksForOneSettingsSection() {
        let requests = SettingsSectionRequests()
        requests.request(.signatures)
        XCTAssertEqual(requests.take(), .section(.signatures))
        requests.request(destination: .account(AccountID("a")))
        XCTAssertEqual(requests.take(), .account(AccountID("a")))
        XCTAssertNil(requests.take(), "taken once, by the one Settings window")
        var changes = 0
        let watching = requests.$pending.dropFirst().sink { _ in changes += 1 }
        XCTAssertNil(requests.take())
        XCTAssertEqual(changes, 0, "taking nothing changes nothing: the window takes on every change")
        watching.cancel()
    }

    /// ⇧ on the comma key types another character on most layouts (";" on QWERTZ, "<" on US), so
    /// the key is read without its Shift.
    func testDiscardKeyIsTheCommaKeyWithShiftOnAnyLayout() {
        XCTAssertTrue(ComposeDiscardKey.matches(unshifted: ",", modifiers: [.command, .shift]))
        XCTAssertFalse(ComposeDiscardKey.matches(unshifted: ",", modifiers: [.command]))
        XCTAssertFalse(ComposeDiscardKey.matches(unshifted: ",", modifiers: [.command, .shift, .option]))
        XCTAssertFalse(ComposeDiscardKey.matches(unshifted: ".", modifiers: [.command, .shift]))
    }

    func testWhileDictatingReturnStopsEscapeCancelsAndTypingGoesNowhere() {
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 36, modifiers: []), .stop)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 76, modifiers: [.numericPad]), .stop)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 53, modifiers: []), .cancel)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 0, modifiers: []), .ignore)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 36, modifiers: [.command]), .pass, "⌘↩ isn't Stop, and Send waits")
    }

    /// Ask Mail's dictation takes only ↩ and Esc, and only while its panel has the keyboard.
    func testPanelDictationTakesOnlyReturnAndEscapeWhileFocusedThere() {
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 36, modifiers: [], swallowsTyping: false), .stop)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 53, modifiers: [], swallowsTyping: false), .cancel)
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 0, modifiers: [], swallowsTyping: false), .pass, "typing isn't dropped")
        XCTAssertEqual(ComposeVoiceKey.action(keyCode: 49, modifiers: [.shift], swallowsTyping: false), .pass)

        let panel = CGRect(x: 600, y: 0, width: 300, height: 700)
        XCTAssertTrue(PanelVoiceKeyGate.takes(panelFrame: panel, panelVisible: true, editingFrame: nil))
        XCTAssertTrue(PanelVoiceKeyGate.takes(panelFrame: panel, panelVisible: true,
                                              editingFrame: CGRect(x: 620, y: 20, width: 200, height: 30)))
        XCTAssertFalse(PanelVoiceKeyGate.takes(panelFrame: panel, panelVisible: true,
                                               editingFrame: CGRect(x: 20, y: 650, width: 300, height: 30)),
                       "↩ in search or an inline reply stays theirs")
        XCTAssertFalse(PanelVoiceKeyGate.takes(panelFrame: panel, panelVisible: false, editingFrame: nil))
        XCTAssertFalse(PanelVoiceKeyGate.takes(panelFrame: .zero, panelVisible: true, editingFrame: nil))
    }

    /// The physical comma key gives "," on this machine's layout with ⌘ applied. On Ukrainian and
    /// Russian it's the same call that gives "," where no modifiers give "б".
    func testDiscardKeyReadsTheKeyWithCommandApplied() throws {
        let event = try XCTUnwrap(NSEvent.keyEvent(
            with: .keyDown, location: .zero, modifierFlags: [.command, .shift], timestamp: 0, windowNumber: 0, context: nil,
            characters: ";", charactersIgnoringModifiers: ";", isARepeat: false, keyCode: 43
        ))
        let key = ComposeDiscardKey.unshiftedKey(of: event)
        XCTAssertEqual(key, event.characters(byApplyingModifiers: [.command]))
        XCTAssertTrue(ComposeDiscardKey.matches(unshifted: ",", modifiers: event.modifierFlags))
    }

    func testPaletteOffersDiscardWithItsShortcut() {
        XCTAssertEqual(ComposeCommand.discard.title, "Discard Draft")
        XCTAssertEqual(ComposeCommand.matching("discard", in: ComposeCommand.allCases), [.discard])
    }

    func testDiscardShortcutIsCommandShiftComma() {
        let shortcut = ComposeCommand.discard.shortcut
        XCTAssertEqual(shortcut?.label, "⇧⌘,")
        XCTAssertEqual(shortcut?.modifiers, [.command, .shift])
        XCTAssertEqual(shortcut?.keyEquivalent.character, ",")
    }
}
#endif
