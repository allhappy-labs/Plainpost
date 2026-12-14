import PlainpostCore
import SwiftUI

/// The special lists' items as mail rows, so Drafts, Not Sent, Scheduled, Reminders and Agent
/// Approvals read like any mailbox on both apps: who, when, the subject, and what it says.
extension MailRowContent {
    /// A draft saved in the composer: its recipients where a sender would be, "Draft" before the
    /// subject, and its first authored line. A Send that didn't go out says why instead.
    /// `accountLabel` names the draft's account where several are set up (the Mac's row shows it).
    static func draft(_ draft: Draft, problem: DraftSendProblem?, accountLabel: String? = nil) -> MailRowContent {
        let summary = SavedDraftSummary(draft)
        return MailRowContent(
            title: summary.recipientNames,
            date: "",
            marker: Marker(title: "Draft", identifier: "draft.marker"),
            subject: summary.subject,
            preview: summary.preview,
            note: problem.map {
                Note(
                    text: "\($0.title). \($0.detail)",
                    systemImage: "exclamationmark.circle.fill",
                    tint: $0 == .mayHaveBeenSent ? PlainpostTokens.Palette.statusWarning : PlainpostTokens.Palette.statusError,
                    identifier: "draft.send-problem"
                )
            },
            accountLabel: accountLabel
        )
    }

    /// A message held for Send Later: its recipients, when it goes, and "Scheduled".
    static func scheduled(_ row: ScheduledSendRow, time: String) -> MailRowContent {
        MailRowContent(
            title: recipientNames(row.recipients),
            date: row.isSending ? "Sending…" : time,
            marker: Marker(title: row.isSending ? "Sending" : "Scheduled", tint: MailEmptyStateTint.scheduled,
                           identifier: "scheduled.marker"),
            subject: row.subject.isEmpty ? "(No subject)" : row.subject,
            preview: "",
            note: row.isConfirmed ? row.origin.map { Note(text: $0, systemImage: "desktopcomputer", identifier: "scheduled.origin") } : Note(
                text: "Not confirmed by \(NodeWording.current.yourName)",
                systemImage: "exclamationmark.icloud", tint: PlainpostTokens.Palette.statusWarning
            )
        )
    }

    /// A conversation set to come back: its sender, and when.
    static func reminder(_ row: SnoozedRow, time: String) -> MailRowContent {
        let text = MailRowText(sender: row.sender, senderDisplayName: nil, subject: row.subject, preview: "")
        return MailRowContent(
            title: text.sender,
            date: time,
            subject: text.subject,
            preview: "",
            note: row.isConfirmed ? nil : Note(
                text: "Not confirmed by \(NodeWording.current.yourName)",
                systemImage: "exclamationmark.icloud", tint: PlainpostTokens.Palette.statusWarning
            )
        )
    }

    /// A sent message waiting for a reply: its recipients, when the follow-up is due, and
    /// "No Reply" once it is.
    static func followUp(_ row: FollowUpRow, time: String, isUnopenable: Bool) -> MailRowContent {
        MailRowContent(
            title: recipientNames(row.recipients),
            date: row.isDue ? time : "Due \(time)",
            marker: row.isDue ? Marker(title: "No Reply", tint: PlainpostTokens.Palette.statusWarning, identifier: "reminders.followUp.due") : nil,
            subject: row.subject.isEmpty ? "(No subject)" : row.subject,
            preview: "",
            note: isUnopenable ? Note(text: "The sent message isn't on this device", systemImage: unopenableImage) : nil
        )
    }

    /// An agent's message waiting for review, as a mail row: who it's to, when the agent asked,
    /// the subject, and which agent. A request that is no longer waiting says where it ended
    /// (Sent, Declined, Expired; Failed in red); one waiting shows its safety checks. A lock marks
    /// one that needs authentication, a paperclip one with files.
    static func approval(_ item: ApprovalQueueItemModel, now: Date = Date()) -> MailRowContent {
        let state = item.state(now: now)
        var icons: [Icon] = []
        if state == .needsAuthentication { icons.append(Icon(systemImage: "lock.shield", label: "Needs authentication")) }
        if item.hasAttachments { icons.append(Icon(systemImage: "paperclip", label: "Has attachments")) }
        // Agents' drafts are mostly written by AI: the row keeps the line for checks that stand out.
        let risks = ApprovalStatusPresentation.riskTitles(item.riskFlags.filter { $0 != RiskFlag.aiGeneratedBody.rawValue })
        let note: Note? = if state.awaitsReview {
            risks.isEmpty ? nil : Note(text: risks.joined(separator: " · "), systemImage: "exclamationmark.triangle.fill", tint: PlainpostTokens.Palette.statusWarning)
        } else {
            Note(text: state.title, systemImage: state.systemImage, tint: state.tint,
                 identifier: state == .failed ? "approval.failed" : "approval.state")
        }
        return MailRowContent(
            title: item.recipientSummary.isEmpty ? "No Recipients" : recipientNames(item.recipientSummary),
            date: ApprovalStatusPresentation.requestedText(item.requestedAt, now: now),
            subject: ApprovalStatusPresentation.subject(item.subject),
            preview: "Requested by \(item.agentName)",
            note: note,
            icons: icons
        )
    }

    /// A "a@x, Name <b@y>" recipient line as a row's title names it, as drafts do: display names
    /// where it has them, else a name from the address. "No Recipients" when empty.
    static func recipientNames(_ recipients: String) -> String {
        let names = RecipientTokenModel.listParts(recipients).compactMap { part -> String? in
            let address = MailSenderDisplay.address(part)
            guard !address.isEmpty else { return nil }
            return MailSenderDisplay.name(displayName: MailSenderDisplay.explicitName(displayName: nil, address: part), address: address)
        }
        return names.isEmpty ? "No Recipients" : names.joined(separator: ", ")
    }

    #if os(iOS)
    private static let unopenableImage = "iphone.slash"
    #else
    private static let unopenableImage = "exclamationmark.circle"
    #endif
}

#if os(iOS)
/// A draft saved in the composer, as a mail row.
struct MobileSavedDraftRow: View {
    let draft: Draft
    /// Set when the draft is here because its Send didn't go out.
    var problem: DraftSendProblem?

    var body: some View {
        MobileMailRow(content: .draft(draft, problem: problem))
            .equatable()
            .accessibilityElement(children: .combine)
            .accessibilityHint("Opens the draft")
    }
}
#endif
