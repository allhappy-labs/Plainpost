import CoreGraphics

/// One thing in the composer's footer.
enum ComposeFooterItem: String, Equatable {
    case send, sendLater, remindMe, more, formatting, ai, snippets, attach, voice, discard

    var identifier: String {
        switch self {
        case .send: "compose.send"
        case .sendLater: "compose.sendLater"
        case .remindMe: "compose.remindMe"
        case .more: "compose.more"
        case .formatting: "compose.formatting.toggle"
        case .ai: "compose.ai-bar.open"
        case .snippets: "compose.snippets"
        case .attach: "compose.attach"
        case .voice: "compose.voice"
        case .discard: "compose.discard"
        }
    }

    var title: String {
        switch self {
        case .send: "Send"
        case .sendLater: "Send later"
        case .remindMe: "Remind me"
        case .more: "More options"
        case .formatting: "Formatting"
        case .ai: "AI"
        case .snippets: "Snippets"
        case .attach: "Attach"
        case .voice: "Dictate"
        case .discard: "Discard"
        }
    }

    /// The tooltip: its title and key.
    var help: String {
        let key: String? = switch self {
        case .send: "⌘↩"
        case .sendLater: ComposeCommand.sendLater.shortcut?.label
        case .remindMe: ComposeCommand.remindMe.shortcut?.label
        case .more, .voice, .formatting: nil
        case .ai: ComposeCommand.ai.shortcut?.label
        case .snippets: ComposeCommand.insertSnippet.shortcut?.label
        case .attach: ComposeCommand.attach.shortcut?.label
        case .discard: ComposeCommand.discard.shortcut?.label
        }
        switch self {
        case .formatting: return "Formatting (Markdown: ⌘B, ⌘I)"
        case .more: return "Formatting, snippets, signature and quoted text"
        default: return key.map { "\(title) (\($0))" } ?? title
        }
    }

    /// The footer's line icons, one family at one size and weight.
    var symbol: String? {
        switch self {
        case .formatting: "textformat"
        // AI's one way in: its menu holds the app's AI and Apple's Writing Tools.
        case .ai: "sparkles"
        case .snippets: "text.insert"
        case .attach: "paperclip"
        case .voice: "mic"
        case .discard: "trash"
        case .more: "ellipsis"
        case .send, .sendLater, .remindMe: nil
        }
    }
}

/// What the footer shows and in what order; the view draws these lists. One control language:
/// on the left the filled Send, then Send later and Remind me as quiet text buttons; on the right
/// at most four icons, ✦ AI, Attach, Dictate and Discard (set apart), then ⋯ last (everything
/// else: formatting, snippets, signature, quoted text, Send Separately). Overflow goes at the end
/// (r7 panel). The reply card and the compose window draw this one row.
enum ComposeFooterLayout {
    /// Narrower than this, Send later and Remind me lose their words.
    static let minimumWidthForText: CGFloat = 520

    static func collapsesText(width: CGFloat) -> Bool { width < minimumWidthForText }

    /// One footer at one size, inline and in a window alike: Send later and Remind me in 13 pt
    /// words beside the 24 pt Send (`ComposeSendCapsule`), the icons at `iconSize`.
    static let textSize: CGFloat = 13

    /// The icons: one 15 pt regular line family, 12 pt apart (glyph to glyph), Discard a further
    /// 12 pt off the rest.
    static let iconSize: CGFloat = 15
    static let iconSpacing: CGFloat = 12
    static let destructiveGap: CGFloat = 12
    /// Each icon's hit area; the cluster's frames sit `iconFrame - iconSize` closer than the gap.
    static let iconFrame: CGFloat = 27
    static var iconFrameSpacing: CGFloat { max(0, iconSpacing - (iconFrame - iconSize)) }

    /// Send · Send later · Remind me: one gap between each word (glyph to glyph). The text
    /// buttons carry `textButtonPadding` each side for their hover target, so the stack's own
    /// spacing is what the gap leaves, and Send keeps `textButtonPadding` after it.
    static let textGap: CGFloat = 16
    static let textButtonPadding: CGFloat = 6
    static var leadingSpacing: CGFloat { textGap - 2 * textButtonPadding }

    /// The row's side padding, and its vertical padding (the window's toolbar sits under a 1 px
    /// divider with this much room above and below).
    /// 16 pt: compose's page margin (`PlainpostTokens.Metrics.pageMargin`), so Send starts on the
    /// labels' and the body's edge and the icons end on the fields' hairlines.
    static let rowPadding: CGFloat = 16
    static let verticalPadding: CGFloat = 12

    static func leading(showsSendLater: Bool, showsRemindMe: Bool) -> [ComposeFooterItem] {
        [.send] + (showsSendLater ? [.sendLater] : []) + (showsRemindMe ? [.remindMe] : [])
    }

    /// The one AI button (its menu holds the app's AI and Writing Tools) when either is there,
    /// then Attach, Dictate and Discard, and ⋯ last when its menu has something in it.
    static func trailing(showsMore: Bool, showsAI: Bool, showsWritingTools: Bool) -> [ComposeFooterItem] {
        (showsAI || showsWritingTools ? [.ai] : []) + [.attach, .voice, .discard] + (showsMore ? [.more] : [])
    }

    /// The icons the row may show besides ⋯: AI, Attach, Dictate, Discard.
    static let maximumIcons = 4
}

/// The footer's ⋯ menu: what isn't Send, scheduling, AI, Attach, Dictate or Discard. Send
/// Separately, the formatting row, Snippets, the signature and the reply's quoted text.
enum ComposeOverflowEntry: Equatable, Hashable {
    case sendSeparately
    /// Shows or hides the formatting row above the body.
    case formatting(isShown: Bool)
    case snippets
    /// The library's signatures to choose from (None among them), and Edit Signatures….
    case chooseSignature
    /// The library is empty: opens Settings on Signatures.
    case addSignature
    /// A reopened draft's body already holds its signature; nothing to choose.
    case signatureInMessage
    /// Opens the quoted message, with its one control.
    case showQuote
    /// Leaves the quote out of the reply, or puts it back.
    case includeQuote(isIncluded: Bool)

    var title: String {
        switch self {
        case .sendSeparately: "Send Separately"
        case let .formatting(isShown): isShown ? "Hide Formatting" : "Show Formatting"
        case .snippets: "Insert Snippet…"
        case .chooseSignature: "Signature"
        case .addSignature: "Add Signature…"
        case .signatureInMessage: "Signature in Message"
        case .showQuote: "Show Quoted Text…"
        case let .includeQuote(isIncluded): isIncluded ? "Leave Out Quoted Text" : "Include Quoted Text"
        }
    }

    var symbol: String {
        switch self {
        case .sendSeparately: "person.2"
        case .formatting: "textformat"
        case .snippets: "text.insert"
        case .chooseSignature, .addSignature, .signatureInMessage: "signature"
        case .showQuote: "text.quote"
        case let .includeQuote(isIncluded): isIncluded ? "minus.circle" : "plus.circle"
        }
    }

    var identifier: String {
        switch self {
        case .sendSeparately: "compose.more.sendSeparately"
        case .formatting: ComposeFooterItem.formatting.identifier
        case .snippets: ComposeFooterItem.snippets.identifier
        case .chooseSignature: "compose.signature.menu"
        case .addSignature: "compose.signature.add"
        case .signatureInMessage: "compose.signature.in-message"
        case .showQuote: "compose.quote"
        case .includeQuote: "compose.quote.include"
        }
    }

    /// The menu's sections, in order; empty when there's nothing to put in it (⋯ is left out).
    static func sections(
        canSendSeparately: Bool, formattingShown: Bool?, showsSnippets: Bool, meta: ComposeMetaLine
    ) -> [[ComposeOverflowEntry]] {
        var sections: [[ComposeOverflowEntry]] = []
        if canSendSeparately { sections.append([.sendSeparately]) }
        let writing: [ComposeOverflowEntry] = (formattingShown.map { [.formatting(isShown: $0)] } ?? [])
            + (showsSnippets ? [.snippets] : [])
        if !writing.isEmpty { sections.append(writing) }
        switch meta.signature {
        case .none?, .chosen: sections.append([.chooseSignature])
        case .add: sections.append([.addSignature])
        case .inMessage: sections.append([.signatureInMessage])
        case nil: break
        }
        if let quote = meta.quote { sections.append([.showQuote, .includeQuote(isIncluded: quote.isIncluded)]) }
        return sections
    }
}

/// What the footer's one ✦ does when clicked: opens the AI bar (⌘J) straight away, whose chips
/// and More hold every rewrite and, on the Mac, Writing Tools. With AI off it opens Apple's
/// Writing Tools instead. Nil when neither is there (the button is left out).
enum ComposeAIFooterAction: Equatable {
    case openBar, writingTools

    static func resolve(showsAI: Bool, showsWritingTools: Bool) -> ComposeAIFooterAction? {
        if showsAI { return .openBar }
        return showsWritingTools ? .writingTools : nil
    }

    /// Writing Tools' entry in the bar's More, and the ✦ help when it's all there is.
    static let writingToolsTitle = "Writing Tools…"
    static let writingToolsSymbol = "wand.and.sparkles"
}
