import PlainpostCore

/// The drawer's Drafts and Not Sent counts for an account scope, on both apps: the drafts saved
/// in this app's composer, and those of them whose Send didn't go out.
struct SavedDraftCounts: Equatable {
    var saved: Int
    var notSent: Int

    init(saved: Int = 0, notSent: Int = 0) {
        self.saved = saved
        self.notSent = notSent
    }

    init(_ drafts: [(draft: Draft, problem: DraftSendProblem?)], scope: MailAccountScope) {
        let inScope = SavedDraftCounts.inScope(drafts, scope: scope)
        saved = inScope.count
        notSent = inScope.filter { $0.problem != nil }.count
    }

    /// The saved drafts the scope covers: every account's, or one account's.
    static func inScope(
        _ drafts: [(draft: Draft, problem: DraftSendProblem?)], scope: MailAccountScope
    ) -> [(draft: Draft, problem: DraftSendProblem?)] {
        guard let id = scope.accountID else { return drafts }
        return drafts.filter { $0.draft.accountID == id }
    }
}

/// Whether the Drafts list shows only Not Sent. Set by the drawer's Not Sent row; any other way
/// to a list (another row, ⌘K Go to Drafts, a destination change) shows every draft again.
struct SavedDraftsFilter: Equatable {
    private(set) var notSentOnly = false

    /// A drawer row (or a command naming one) was chosen.
    mutating func select(_ item: MailDrawerItem) {
        notSentOnly = item == .notSent
    }

    /// The list now shows `destination`: anywhere but Drafts ends Not Sent.
    mutating func destinationChanged(to destination: PlainpostDestination) {
        if destination != .drafts { notSentOnly = false }
    }
}

extension MailSession {
    /// `savedDrafts()` for an account scope.
    func savedDrafts(in scope: MailAccountScope) -> [(draft: Draft, problem: DraftSendProblem?)] {
        SavedDraftCounts.inScope(savedDrafts(), scope: scope)
    }

    func savedDraftCounts(in scope: MailAccountScope) -> SavedDraftCounts {
        SavedDraftCounts(savedDrafts(), scope: scope)
    }
}
