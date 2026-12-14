#if canImport(UIKit)
import UIKit
#endif
import Foundation
import PlainpostCore

public enum PlainpostWorkAreaKind: Equatable, Sendable {
    case mailbox
    case calendar
    case settings
    case approvalQueue
    case aiIndexStatus
    case scheduledMail
}

public enum PlainpostDestination: String, CaseIterable, Identifiable, Sendable {
    #if os(macOS)
    case calendar
    #endif
    case smartInbox
    case allInboxes
    case drafts
    case scheduled
    case reminders
    case sent
    case archive
    case trash
    case approvalQueue
    case aiIndexStatus
    case settings

    public var id: String { rawValue }

    public static let mailboxDestinations: [PlainpostDestination] = [
        .smartInbox,
        .allInboxes,
        .drafts,
        .sent,
        .archive,
        .trash
    ]

    public static let utilityDestinations: [PlainpostDestination] = [
        .approvalQueue,
        .aiIndexStatus,
        .settings
    ]

    public static let iOSPrimaryDestinations = mailboxDestinations + utilityDestinations
    #if os(macOS)
    public static let primaryDestinations = mailboxDestinations + [.calendar] + utilityDestinations
    #else
    public static let primaryDestinations = iOSPrimaryDestinations
    #endif

    public var title: String {
        switch self {
        #if os(macOS)
        case .calendar: "Calendar"
        #endif
        case .smartInbox:
            "Smart Inbox"
        case .allInboxes:
            "All Inboxes"
        case .drafts:
            "Drafts"
        case .scheduled:
            "Scheduled"
        case .reminders:
            "Reminders"
        case .sent:
            "Sent"
        case .archive:
            "Done"
        case .trash:
            "Trash"
        case .approvalQueue:
            ApprovalsCopy.title
        case .aiIndexStatus:
            "AI Index Status"
        case .settings:
            "Settings"
        }
    }

    public var systemImage: String {
        switch self {
        #if os(macOS)
        case .calendar: "calendar"
        #endif
        case .smartInbox:
            "tray.full"
        case .allInboxes:
            "mail.stack"
        case .drafts:
            // A document, as an account's Drafts folder and the iPhone show it.
            "doc"
        case .scheduled:
            "clock.arrow.circlepath"
        case .reminders:
            "clock"
        case .sent:
            "paperplane"
        case .archive:
            "checkmark.circle"
        case .trash:
            "trash"
        case .approvalQueue:
            ApprovalsCopy.systemImage
        case .aiIndexStatus:
            "chart.bar"
        case .settings:
            "gearshape"
        }
    }

    public var usesMailboxList: Bool {
        switch self {
        #if os(macOS)
        case .calendar: false
        #endif
        case .smartInbox, .allInboxes, .drafts, .sent, .archive, .trash:
            true
        case .settings, .aiIndexStatus, .approvalQueue, .scheduled, .reminders:
            false
        }
    }

    public var showsThreadReader: Bool {
        switch self {
        #if os(macOS)
        case .calendar: false
        #endif
        case .smartInbox, .allInboxes, .sent, .archive:
            true
        case .drafts, .trash:
            false
        case .approvalQueue, .aiIndexStatus, .settings, .scheduled, .reminders:
            false
        }
    }

    /// The folder whose sync setting this mailbox follows: Sent, or the account's archive,
    /// `archivePath` (`ArchiveMailbox`'s: `\\Archive`, or Gmail's All Mail), nil until known.
    public func syncMailboxPath(archivePath: String? = nil) -> String? {
        switch self {
        case .sent:
            "Sent"
        case .archive:
            archivePath
        default:
            nil
        }
    }

    public var workAreaKind: PlainpostWorkAreaKind {
        switch self {
        #if os(macOS)
        case .calendar: .calendar
        #endif
        case .settings:
            .settings
        case .approvalQueue:
            .approvalQueue
        case .aiIndexStatus:
            .aiIndexStatus
        case .scheduled, .reminders:
            .scheduledMail
        default:
            .mailbox
        }
    }

}

public enum PlainpostSettingsSection: String, CaseIterable, Identifiable, Sendable {
    case accounts
    /// Appearance, shortcut hints, what follows Done, Open at Login, the default mail app and
    /// Replay the tour.
    case general
    /// The Inbox's splits, its new-mail notifications and alerts.
    case inbox
    case ai
    case rulesLabels
    case signatures
    case snippets
    case privacy
    case syncNode
    case calendars
    case advanced

    public var id: String { rawValue }

    public var title: String {
        switch self {
        case .accounts:
            "Add Account"
        case .general:
            "General"
        case .inbox:
            "Inbox"
        case .ai:
            "AI"
        case .rulesLabels:
            "Rules & Labels"
        case .signatures:
            "Signatures"
        case .snippets:
            "Snippets"
        case .privacy:
            "Privacy"
        case .syncNode:
            NodeWording.current.productName
        case .calendars:
            "Calendars"
        case .advanced:
            "Advanced"
        }
    }

    /// One family of plain outline SF Symbols, one metaphor each (r6: a scribble, a server
    /// rack, crossed tools and a hand read as four different icon sets).
    public var systemImage: String {
        switch self {
        case .accounts:
            "plus.circle"
        case .general:
            "gearshape"
        case .inbox:
            "tray"
        case .ai:
            "sparkles"
        case .rulesLabels:
            "tag"
        case .signatures:
            "pencil.line"
        case .snippets:
            // The compose menu's snippet glyph (r10: the quote mark read as a list).
            "doc.text"
        case .privacy:
            "lock"
        case .syncNode:
            "arrow.triangle.2.circlepath"
        case .calendars:
            "calendar"
        case .advanced:
            "slider.horizontal.3"
        }
    }
}

extension PlainpostSettingsSection {
    static var deviceHasCalendar: Bool {
        #if canImport(UIKit)
        MainActor.assumeIsolated { UIDevice.current.userInterfaceIdiom == .phone }
        #else
        true
        #endif
    }
}

public enum PlainpostSettingsGroup: String, CaseIterable, Identifiable, Sendable {
    case accounts
    case mail
    case plainpost
    case advanced

    public var id: String { rawValue }

    public var title: String? {
        switch self {
        case .accounts: "Accounts"
        case .mail: "Mail"
        case .plainpost: "Plainpost"
        case .advanced: nil
        }
    }

    public var sections: [PlainpostSettingsSection] {
        switch self {
        case .accounts:
            []
        case .mail:
            #if os(macOS)
            Self.mailSections(isPhone: true)
            #else
            // Settings is built on the main actor.
            Self.mailSections(isPhone: MainActor.assumeIsolated { UIDevice.current.userInterfaceIdiom == .phone })
            #endif
        case .plainpost:
            // The iPad has no calendar to set up: it stays on its current root.
            PlainpostSettingsSection.deviceHasCalendar ? [.syncNode, .calendars] : [.syncNode]
        case .advanced:
            [.advanced]
        }
    }

    /// The Mail group, in one order on the Mac and the iPhone. The iPad's compose has no
    /// signature row, so it has no Signatures.
    static func mailSections(isPhone: Bool) -> [PlainpostSettingsSection] {
        [.general, .inbox, .ai] + (isPhone ? [.signatures] : []) + [.snippets, .rulesLabels, .privacy]
    }
}

public enum ApprovalQueueFilter: String, CaseIterable, Identifiable, Sendable {
    case all
    case pending
    case highRisk
    case failed
    case sent
    case requiresAuth
    case attachments
    case externalRecipients

    public var id: String { rawValue }

    public static let defaultFilters: [ApprovalQueueFilter] = [
        .pending,
        .failed,
        .all
    ]

    public var title: String {
        switch self {
        case .all:
            "All activity"
        case .pending:
            "Pending"
        case .highRisk:
            "High risk"
        case .failed:
            "Failed"
        case .sent:
            "Sent"
        case .requiresAuth:
            "Requires auth"
        case .attachments:
            "Attachments"
        case .externalRecipients:
            "External recipients"
        }
    }

    public var systemImage: String {
        switch self {
        case .all:
            "tray.full"
        case .pending:
            "clock"
        case .highRisk:
            "exclamationmark.triangle"
        case .failed:
            "xmark.circle"
        case .sent:
            "checkmark.circle"
        case .requiresAuth:
            "lock"
        case .attachments:
            "paperclip"
        case .externalRecipients:
            "person.crop.circle.badge.exclamationmark"
        }
    }

    public func matches(_ item: ApprovalQueueItemModel) -> Bool {
        switch self {
        case .all:
            true
        case .pending:
            item.awaitsReview()
        case .highRisk:
            item.requiresAuthentication || item.riskFlags.contains { flag in
                flag.localizedCaseInsensitiveContains("risk") || flag.localizedCaseInsensitiveContains("external")
            }
        case .failed:
            // Sends that need a look: failed, or interrupted where they may have gone out.
            item.state().needsAttention
        case .sent:
            item.status.caseInsensitiveCompare("sent") == .orderedSame
        case .requiresAuth:
            item.requiresAuthentication
        case .attachments:
            item.hasAttachments
        case .externalRecipients:
            item.riskFlags.contains { $0.localizedCaseInsensitiveContains("external") }
                || item.recipientSummary.split(separator: ",").count > 1
        }
    }
}
