import Foundation

/// A conversation's reply controls: the iPhone Reply menu and the Mac's reply buttons. Reply,
/// Reply All and Forward are disabled for read-only mail; Draft Reply with AI, which answers the
/// newest message sent to the user, is hidden when it can't run (spec §1).
struct ReplyMenuState: Equatable {
    /// Reply, Reply All and Forward: each opens a composer that would send.
    let allowsReplies: Bool
    /// Shown while the thread loads (disabled), and once loaded only with a message to answer.
    let showsDraftReplyWithAI: Bool
    let allowsDraftReplyWithAI: Bool

    init(allowsMutations: Bool, hasThread: Bool, aiReplyAvailable: Bool, aiReplySourceMessageID: String?) {
        allowsReplies = allowsMutations
        showsDraftReplyWithAI = allowsMutations && aiReplyAvailable && (!hasThread || aiReplySourceMessageID != nil)
        allowsDraftReplyWithAI = showsDraftReplyWithAI && hasThread && aiReplySourceMessageID != nil
    }
}
