import Foundation
import PlainpostCore

/// What a drawer row opens.
enum MobileDrawerTarget: Hashable, Sendable {
    /// A list, which becomes the root of the Mail stack.
    case mailbox(MobileMailbox)
    /// A screen over the list.
    case route(MobileRoute)
}

struct MobileDrawerRow: Identifiable, Equatable, Sendable {
    let id: String
    let title: String
    let systemImage: String
    /// Nil for none: a zero never shows.
    let count: Int?
    let target: MobileDrawerTarget
    var isAlert = false
    let accessibilityIdentifier: String
}

/// One account's folders. With several accounts it's titled by the account and collapses.
struct MobileDrawerFolders: Identifiable, Equatable, Sendable {
    let id: AccountID
    let title: String?
    let rows: [MobileDrawerRow]
}

/// The iPhone drawer: the shared `MailDrawerModel` (`.drawer` shell) with each row's item
/// mapped to what it opens here — a list becomes the root, a screen goes over it.
struct MobileDrawerModel: Equatable, Sendable {
    struct Inputs: Equatable, Sendable {
        var scope: MailAccountScope = .all
        var accounts: [MailboxAccountSection] = []
        var showsSmartInbox = true
        var inboxUnread = 0
        var starredCount = 0
        var savedDraftCount = 0
        var notSentCount = 0
        var reminderCount = 0
        var showsScheduled = false
        var scheduledCount = 0
        var approvalCount = 0
        var labels: [MailLabelDefinition] = []
    }

    let mailboxes: [MobileDrawerRow]
    let autoLabels: [MobileDrawerRow]
    let folders: [MobileDrawerFolders]
    let footer: [MobileDrawerRow]

    init(_ inputs: Inputs) {
        let sections = MailDrawerModel.sections(
            scope: inputs.scope,
            accounts: inputs.accounts,
            unreadCounts: SidebarUnreadCounts(total: inputs.inboxUnread),
            showsSmartInbox: inputs.showsSmartInbox,
            showsNodeMailboxes: inputs.showsScheduled,
            counts: [.reminders: inputs.reminderCount, .scheduled: inputs.scheduledCount, .approvalQueue: inputs.approvalCount],
            starredCount: inputs.starredCount,
            notSentCount: inputs.notSentCount,
            savedDraftCount: inputs.savedDraftCount,
            labels: inputs.labels,
            shell: .drawer
        )
        func rows(_ section: MailDrawerSection?) -> [MobileDrawerRow] {
            (section?.rows ?? []).compactMap { row in
                Self.target(row).map {
                    MobileDrawerRow(id: row.id, title: row.title, systemImage: row.systemImage, count: row.count,
                                    target: $0, isAlert: row.isAlert, accessibilityIdentifier: row.accessibilityIdentifier)
                }
            }
        }
        mailboxes = rows(sections.first { $0.id == MailDrawerModel.mailboxesSectionID })
        autoLabels = rows(sections.first { $0.id == MailDrawerModel.autoLabelsSectionID })
        folders = sections.compactMap { section in
            guard let accountID = section.accountID else { return nil }
            return MobileDrawerFolders(id: accountID, title: section.title, rows: rows(section))
        }
        footer = rows(sections.first { $0.id == MailDrawerModel.footerSectionID })
    }

    /// What a shared drawer row opens on the iPhone. Lists follow the account scope, so the
    /// account a Mac row names doesn't matter here.
    static func target(_ row: MailDrawerRow) -> MobileDrawerTarget? {
        switch row.item {
        case .destination(.smartInbox): .mailbox(.smartInbox)
        case .destination(.allInboxes): .mailbox(.allInboxes)
        case .destination(.drafts): .route(.savedDrafts(notSentOnly: false))
        case .destination(.reminders): .route(.reminders)
        case .destination(.scheduled): .route(.scheduled)
        case .destination(.approvalQueue): .route(.approvals)
        case .destination(.settings): .route(.settings)
        case .destination: nil
        case .notSent: .route(.savedDrafts(notSentOnly: true))
        case .folder(let folder): .mailbox(.folder(folder))
        case .starred: .mailbox(.starred)
        case .done: .mailbox(.done)
        case .muted: .mailbox(.muted)
        case .label(let id): .mailbox(.label(id: id, title: row.title))
        case .unavailable: nil
        }
    }
}
