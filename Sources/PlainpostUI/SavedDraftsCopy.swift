import PlainpostCore

/// The saved drafts list's words and ids, once for both apps.
enum SavedDraftsCopy {
    static let notSentEmptyTitle = "Nothing Waiting"
    static let notSentEmptyMessage = "Messages that couldn't be sent appear here."
    static let emptyIdentifier = "savedDrafts.empty"
    /// Under Drafts: the list holds what was written here.
    static let otherAppsNote = "Drafts written in other mail apps are in each account's Drafts folder."
    static func rowIdentifier(_ id: DraftID) -> String { "savedDrafts.draft.\(id.rawValue)" }
}
