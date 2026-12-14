import Foundation
import PlainpostCore

/// The one quiet line right after the body's text: the signature that goes out and the quoted
/// message of a reply, as "Signature: Work ⌄ · Quoted text ⌄". It replaces the signature row,
/// the "Show quoted message" row and its "Include in reply" checkbox. The same on Mac and iPad;
/// the views only draw what this says.
struct ComposeMetaLine: Equatable {
    enum Signature: Equatable {
        /// A reopened draft or Send Again: its body already holds the signature; no choice.
        case inMessage
        /// The library is empty: a link to make one.
        case add
        /// None is chosen; the menu offers the library.
        case none
        /// This signature goes out.
        case chosen(name: String, bodyMarkdown: String)
    }

    struct Quote: Equatable {
        let senderName: String
        let isIncluded: Bool
    }

    /// Nil when this composer adds no signature (no library), or the host shows it elsewhere.
    let signature: Signature?
    /// Nil for anything but a reply whose quote can still be left out.
    let quote: Quote?

    init(signature: Signature?, quote: Quote?) {
        self.signature = signature
        self.quote = quote
    }

    /// - Parameters:
    ///   - library: the signatures to choose from; nil leaves the signature out of the line.
    ///   - replyContext: a reply's source. A reopened draft already holds its quote (its
    ///     `quotedBody` is empty), so it has nothing to show or leave out.
    init(
        library: [MailSignature]?,
        signatureID: String?,
        signatureIsInMessage: Bool,
        replyContext: ComposerReplyContext?,
        includesQuotedHistory: Bool
    ) {
        if let library {
            if signatureIsInMessage {
                signature = .inMessage
            } else if library.isEmpty {
                signature = .add
            } else if let chosen = library.first(where: { $0.id == signatureID }) {
                signature = .chosen(name: chosen.name, bodyMarkdown: chosen.bodyMarkdown)
            } else {
                signature = Signature.none
            }
        } else {
            signature = nil
        }
        if let replyContext, !replyContext.quotedBody.isEmpty {
            quote = Quote(senderName: replyContext.senderName, isIncluded: includesQuotedHistory)
        } else {
            quote = nil
        }
    }

    /// Nothing to show: the line takes no room.
    var isEmpty: Bool { signature == nil && quote == nil }

    /// "Signature: Work", "No signature", "Add signature…", "Signature in message".
    var signatureTitle: String? {
        switch signature {
        case .inMessage: "Signature in message"
        case .add: "Add signature…"
        case .none?: "No signature"
        case let .chosen(name, _): "Signature: \(name)"
        case nil: nil
        }
    }

    /// The signature menu opens from it; "Add signature…" and "in message" are no menus.
    var signatureIsMenu: Bool {
        switch signature {
        case .none?, .chosen: true
        case .inMessage, .add, nil: false
        }
    }

    /// The chosen signature's text, shown under the body as it will go out.
    var signaturePreview: String? {
        if case let .chosen(_, body) = signature, !body.isEmpty { return body }
        return nil
    }

    /// "Quoted text" while it goes out, "Quoted text left out" once it doesn't.
    var quoteTitle: String? {
        quote.map { $0.isIncluded ? "Quoted text" : "Quoted text left out" }
    }

    /// The disclosure's one control: leave the quote out, or put it back.
    var quoteToggleTitle: String? {
        quote.map { $0.isIncluded ? "Leave out of reply" : "Include in reply" }
    }

    /// For VoiceOver: whose message, and whether it goes out.
    var quoteAccessibilityLabel: String? {
        quote.map { "Quoted message from \($0.senderName)" }
    }

    var quoteAccessibilityValue: String? {
        quote.map { $0.isIncluded ? "Included in reply" : "Left out of reply" }
    }
}

extension ComposeMetaLine {
    /// The line for `composer`; `showsSignature` false leaves the signature out (iPad's
    /// composer has no signature control).
    @MainActor
    init(composer: ComposerViewModel, showsSignature: Bool) {
        self.init(composer: composer, library: showsSignature ? composer.signatures?.signatures : nil)
    }

    /// The line for `composer` with `library` to choose a signature from; nil leaves it out.
    @MainActor
    init(composer: ComposerViewModel, library: [MailSignature]?) {
        self.init(
            library: library,
            signatureID: composer.signatureID,
            signatureIsInMessage: composer.signatureIsInMessage,
            replyContext: composer.replyContext,
            includesQuotedHistory: composer.includesQuotedHistory
        )
    }
}

/// Whether the body's formatting row shows. Off until asked for ("Aa" in the footer), and
/// remembered across composers.
enum ComposeFormattingPreference {
    static let key = "Plainpost.compose.showsFormatting"
    static let defaultValue = false
}
