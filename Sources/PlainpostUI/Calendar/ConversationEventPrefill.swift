import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import SwiftUI

/// The form's start for B: one conversation's subject and people.
enum ConversationEventPrefill {
    /// The thread's From, To and Cc in first-seen order, oldest message first, and the newest
    /// message's subject and Message-ID. Without a Message-ID or an account there is nothing to
    /// link back to, so there is no chip. Nil for no messages.
    static func draft(
        messages: [MessageSummary], accountID: String?, ownAddresses: Set<String>, now: Date, timezoneID: String
    ) -> CalendarEventDraft? {
        let ordered = messages.enumerated().sorted {
            ($0.element.sentAt ?? .distantPast, $0.offset) < ($1.element.sentAt ?? .distantPast, $1.offset)
        }.map(\.element)
        guard let newest = ordered.last else { return nil }
        let linked = ordered.last { !($0.rfcMessageID ?? "").isEmpty }
        var draft = CalendarEventDraft.fromConversation(
            subject: newest.subject,
            participants: ordered.flatMap { [$0.from] + $0.to + $0.cc }.map(\.rawValue),
            ownAddresses: ownAddresses,
            messageID: linked?.rfcMessageID ?? "",
            accountID: accountID ?? "",
            now: now,
            timezoneID: timezoneID
        )
        if linked == nil || accountID == nil { draft.sourceEmail = nil }
        return draft
    }
}

extension ConversationEventPrefill {
    /// B, ⌘K and New Event on a conversation, on both apps: the form's start and the names its
    /// guest chips show.
    struct Start {
        let draft: CalendarEventDraft
        let guestNames: [String: String]
    }

    /// The conversation's draft, or the next half hour when it has no messages.
    static func start(
        messages: [MessageSummary], accountID: String?, ownAddresses: Set<String>, now: Date, timeZone: TimeZone
    ) -> Start {
        var calendar = Calendar.current
        calendar.timeZone = timeZone
        let draft = Self.draft(messages: messages, accountID: accountID, ownAddresses: ownAddresses, now: now, timezoneID: timeZone.identifier)
            ?? .slot(.nextHalfHour(after: now, calendar: calendar), timezoneID: timeZone.identifier)
        return Start(draft: draft, guestNames: guestNames(messages: messages))
    }

    /// The display names the thread gives its senders, by lowercased address, for the guest chips.
    static func guestNames(messages: [MessageSummary]) -> [String: String] {
        var names: [String: String] = [:]
        for message in messages {
            guard let name = message.fromDisplayName?.trimmingCharacters(in: .whitespacesAndNewlines), !name.isEmpty else { continue }
            names[message.from.rawValue.lowercased()] = name
        }
        return names
    }
}

extension MailSession {
    /// The event form's start for the conversation `messageID` is in.
    @MainActor
    func conversationEventStart(messageID: String, now: Date = Date(), timeZone: TimeZone = .current) -> ConversationEventPrefill.Start {
        ConversationEventPrefill.start(
            messages: conversationMessages(messageID), accountID: menuAccount(forMessageID: messageID)?.id.rawValue,
            ownAddresses: menuOwnAddresses, now: now, timeZone: timeZone
        )
    }
}

#if os(macOS)
/// The form over the mail: a popover from the conversation header's row, or the same place over
/// the list. It is one anchor for both, so that it stays put while the reader rebuilds.
struct CalendarConversationFormAnchor: View {
    @ObservedObject var coordinator: CalendarCreateCoordinator
    let suggestions: RecipientSuggestionProvider
    /// This window's handle: only the window that opened the form shows it.
    let owner: ObjectIdentifier
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset

    var body: some View {
        ZStack {
            if let form = coordinator.form, coordinator.formOwner == owner {
                Anchored(form: form, suggestions: suggestions).id(form.id)
            }
        }
        // In the header's row, far enough in for the form (360 wide, centred under this) to stay
        // inside the window.
        .frame(width: 28, height: 28)
        .padding(.top, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .padding(.trailing, 190 + overlayInset)
        .allowsHitTesting(false)
    }

    private struct Anchored: View {
        @ObservedObject var form: CalendarEventCreateModel
        let suggestions: RecipientSuggestionProvider
            @State private var presented = false

        var body: some View {
            Color.clear
                .popover(isPresented: Binding(get: { presented && form.isOpen }, set: { if !$0 { form.cancel() } }), arrowEdge: .bottom) {
                    CalendarEventForm(model: form, suggestions: suggestions)
                }
                // A popover presented in the anchor's first update never shows.
                .task {
                    try? await Task.sleep(for: .milliseconds(80))
                    presented = true
                }
                .accessibilityIdentifier("calendar.create.conversationAnchor")
        }
    }
}
#endif
