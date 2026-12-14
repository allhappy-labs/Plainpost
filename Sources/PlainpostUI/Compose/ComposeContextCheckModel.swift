import Foundation
import Observation

/// The compose banners' state, owned by a compose host beside its `ComposerViewModel` (not
/// inside it, so typing never touches it). The host calls `evaluateRecipients` when a
/// recipient chip is committed, and asks `needsAttachmentPrompt` when Send is pressed.
@MainActor
@Observable
final class ComposeContextCheckModel {
    /// The people the several-people banner is about, or nil when it's hidden.
    private(set) var severalPeople: Set<String>?
    /// Groups the person chose to Keep. Each is matched exactly: adding or removing anyone
    /// makes a new group, which may ask again.
    private(set) var dismissedSets: Set<Set<String>> = []

    private let ownAddresses: () -> Set<String>
    private let haveCorresponded: (Set<String>) -> Bool?
    /// The To and Cc last evaluated, so `historyDidLoad` can check them again.
    private var lastRecipients: (to: String, cc: String)?

    /// `ownAddresses`: every address the user sends from, read on each check so a From change
    /// counts. `haveCorresponded`: `RecipientSuggestionProvider.haveCorresponded(together:)`,
    /// nil while the history is still loading (the banner stays hidden until it isn't).
    init(
        ownAddresses: @escaping () -> Set<String>,
        haveCorresponded: @escaping (Set<String>) -> Bool?
    ) {
        self.ownAddresses = ownAddresses
        self.haveCorresponded = haveCorresponded
    }

    /// Shows or hides the several-people banner for the composer's To and Cc.
    func evaluateRecipients(to: String, cc: String) {
        lastRecipients = (to, cc)
        var people = ComposeContextChecks.severalPeople(
            to: to, cc: cc, ownAddresses: ownAddresses(), haveCorresponded: haveCorresponded
        )
        if let flagged = people, dismissedSets.contains(flagged) { people = nil }
        if severalPeople != people { severalPeople = people }
    }

    /// The history finished loading: checks the last evaluated To and Cc again, now that
    /// `haveCorresponded` can answer.
    func historyDidLoad() {
        guard let lastRecipients else { return }
        evaluateRecipients(to: lastRecipients.to, cc: lastRecipients.cc)
    }

    /// Keep: these people stay on the message as they are, and the banner doesn't ask about
    /// this exact group again in this composer.
    func keep() {
        guard let severalPeople else { return }
        dismissedSets.insert(severalPeople)
        self.severalPeople = nil
    }

    /// Whether Send should first ask about a missing attachment: the person wrote about one
    /// and nothing is attached.
    func needsAttachmentPrompt(bodyMarkdown: String, attachmentCount: Int) -> Bool {
        attachmentCount == 0 && ComposeContextChecks.mentionsAttachment(bodyMarkdown: bodyMarkdown)
    }
}
