import PlainpostCalendarPresentation
import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import SwiftUI
import PlainpostCore

/// Pure presentation for invitation cards; invitation text, links and
/// addresses are untrusted and rendered verbatim.
@MainActor enum ThreadInvitationPresentation {
    /// Whether a thread shows invitation cards: the Node offers Calendar, or the calendar covers a Direct account,
    /// whose calendar is this device's own whatever the Node says (P7-u3). The model then asks each message's account.
    static func hostsCards(authority: (any AccountCalendar)?, availability: CalendarAvailability) -> Bool {
        guard let authority else { return false }
        return availability.showsCalendar || !authority.directAccountIDs.isEmpty
    }

    /// The resolved calendar event is authoritative; otherwise the invitation's
    /// own payload details are shown, so unseen invitations still render.
    static func title(_ card: ThreadInvitationCardModel) -> String {
        if let title = card.event?.title, !title.isEmpty { return title }
        return card.invitation.title.isEmpty ? "Calendar invitation" : card.invitation.title
    }

    static func location(_ card: ThreadInvitationCardModel) -> String {
        card.event?.location ?? card.invitation.location
    }

    static func timeLabel(_ card: ThreadInvitationCardModel, calendar: Calendar) -> String {
        if let event = card.event { return CalendarEventPopover.timeLabel(event: event, calendar: calendar) }
        if let start = card.invitation.start, let end = card.invitation.end {
            return CalendarEventPopover.timeLabel(start: start, end: end, calendar: calendar)
        }
        if let occurrence = occurrenceLabel(card.invitation.recurrenceID, calendar: calendar) { return "Occurrence · " + occurrence }
        return "Event time isn’t available for this invitation."
    }

    static func originalTimezone(_ card: ThreadInvitationCardModel, calendar: Calendar) -> String? {
        guard let start = card.event?.start ?? card.invitation.start, start.kind == .dateTime, !start.timezone.isEmpty,
              start.timezone != calendar.timeZone.identifier else { return nil }
        return "Original timezone: " + start.timezone
    }

    static func meetingLink(_ card: ThreadInvitationCardModel) -> URL? {
        card.invitation.meetingURL.flatMap { safeMeetingLink(in: $0) } ?? safeMeetingLink(in: location(card))
    }

    static func scope(_ card: ThreadInvitationCardModel) -> String? {
        if !card.invitation.recurrenceID.isEmpty { return "Applies to this occurrence only" }
        return card.event?.recurring == true ? "Applies to the entire series" : nil
    }

    static func status(_ card: ThreadInvitationCardModel) -> String? {
        if card.outcomeUnknown { return ThreadInvitationViewModel.abandonedText(receipt: card.receipt) }
        if let receipt = card.receipt { return ThreadInvitationViewModel.statusText(receipt: receipt) }
        if card.isSubmitting { return "Sending response to \(NodeWording.current.yourName)…" }
        guard let response = card.event?.response else { return nil }
        switch response {
        case .accepted: return "Calendar shows Accepted"
        case .tentative: return "Calendar shows Maybe"
        case .declined: return "Calendar shows Declined"
        case .needsAction:
            if case .respond = card.availability { return "Awaiting your response" }
            return nil
        case .none: return nil
        }
    }

    /// The response currently reflected by the durable intent or calendar.
    static func selectedResponse(_ card: ThreadInvitationCardModel) -> NodeCalendarParticipation? {
        if let intent = card.intent, intent.receipt?.calendar != .failed { return intent.response }
        return card.event?.response
    }

    /// Only an ASCII https URL with a named host, no credentials and the
    /// default port is offered as a meeting link.
    static func safeMeetingLink(in text: String) -> URL? {
        let separators = CharacterSet.whitespacesAndNewlines.union(CharacterSet(charactersIn: "<>,;\"'()"))
        for token in text.components(separatedBy: separators) where token.lowercased().hasPrefix("https://") {
            guard token.utf8.count <= 2_048,
                  token.unicodeScalars.allSatisfy({ $0.value > 0x20 && $0.value < 0x7F }),
                  let components = URLComponents(string: token), components.scheme?.lowercased() == "https",
                  let host = components.host?.lowercased(), host.contains("."), !host.hasSuffix("."),
                  host != "localhost", !host.hasSuffix(".local"),
                  host.rangeOfCharacter(from: CharacterSet(charactersIn: "0123456789.").inverted) != nil,
                  components.user == nil, components.password == nil,
                  components.port == nil || components.port == 443,
                  let url = components.url else { continue }
            return url
        }
        return nil
    }

    private static func instant(_ value: String) -> Date? {
        let formatter = ISO8601DateFormatter()
        if let date = formatter.date(from: value) { return date }
        formatter.formatOptions.insert(.withFractionalSeconds)
        return formatter.date(from: value)
    }

    private static func occurrenceLabel(_ recurrenceID: String, calendar: Calendar) -> String? {
        // A recurrence ID is the occurrence's original instant (RFC 3339), not a calendar time: no zone rule applies.
        guard !recurrenceID.isEmpty, let date = Self.instant(recurrenceID) else { return nil }
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US"); formatter.timeZone = calendar.timeZone
        formatter.dateFormat = "EEEE, MMMM d, HH:mm z"
        return formatter.string(from: date)
    }
}

/// Every invitation carried by one message, above that message's body: the Mac's reader and the iPhone's
/// conversation show the same cards.
struct ThreadInvitationCards: View {
    @ObservedObject var model: ThreadInvitationViewModel
    let messageID: String
    var showInCalendar: ((CalendarEventSelection) -> Void)?
    /// Set when returning from Calendar, to restore this message position.
    var scrollIntoView: (() -> Void)?

    var body: some View {
        let cards = model.cards(forMessageID: messageID)
        if !cards.isEmpty {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                ForEach(cards) { card in
                    ThreadInvitationCard(
                        card: card,
                        reachability: model.reachabilityMessage,
                        respond: { response in Task { await model.respond(invitation: card.invitation, response: response) } },
                        showInCalendar: showInCalendar,
                        chooseDestination: { calendarID in model.selectDestination(invitationID: card.id, calendarID: calendarID) }
                    )
                }
            }
            .id(ThreadInvitationCards.scrollID(messageID: messageID))
            .onAppear { scrollIntoView?() }
        }
    }

    static func scrollID(messageID: String) -> String { "calendar-invitations-" + messageID }
}

/// A thread reader with the invitation cards it may show, the same on both apps: the device calendar's model when
/// it hosts cards (`ThreadInvitationPresentation.hostsCards`), else none. Each message's invitations are its own
/// mail account's (`MailSession.menuAccount(forMessageID:)`). The reader is one view whatever the calendar does: a
/// calendar that turns up after the thread shows adds its cards without rebuilding the reader (its scroll, folds
/// and bodies stay). A new calendar starts a new model.
struct ThreadInvitationReaderHost<Content: View>: View {
    let session: MailSession
    let authority: (any AccountCalendar)?
    let availability: CalendarAvailability
    @ViewBuilder let content: (ThreadInvitationViewModel?) -> Content
    // Kept for the host's life (a plain class: it publishes nothing).
    @State private var slot = ThreadInvitationModelSlot()

    var body: some View {
        content(slot.model(authority: authority, availability: availability) { [session] in
            session.menuAccount(forMessageID: $0)?.id.rawValue
        })
    }
}

/// The reader's invitation model: one per calendar, kept while that calendar hosts cards. It changes only with the
/// inputs the host's body reads, so it needs no publishing of its own.
@MainActor
final class ThreadInvitationModelSlot {
    private var current: (accountID: String, model: ThreadInvitationViewModel)?
    private let makeIntents: (any AccountCalendar) -> CalendarResponseIntentStore

    init(intents: @escaping (any AccountCalendar) -> CalendarResponseIntentStore = { CalendarResponseIntentStore.shared(for: $0) }) {
        makeIntents = intents
    }

    /// The model for this calendar, the same one while it stays; nil when there are no cards to host. A model let go
    /// stops, so its late reads land nowhere.
    func model(
        authority: (any AccountCalendar)?, availability: CalendarAvailability,
        messageAccount: @escaping @MainActor (String) -> String?
    ) -> ThreadInvitationViewModel? {
        guard let authority, ThreadInvitationPresentation.hostsCards(authority: authority, availability: availability) else {
            release()
            return nil
        }
        if let current, current.accountID == authority.accountID { return current.model }
        release()
        let model = ThreadInvitationViewModel(service: authority, intents: makeIntents(authority))
        model.messageAccount = messageAccount
        current = (authority.accountID, model)
        return model
    }

    /// Lets the model go. It stops after this view update: a body never publishes changes.
    private func release() {
        guard let gone = current?.model else { return }
        current = nil
        Task { @MainActor in gone.stop() }
    }
}

extension View {
    /// Reads a thread's invitations while it shows, and stops when it goes: both readers call it. A model that arrives
    /// (or changes) while the thread shows reads it too.
    func threadInvitations(_ invitations: ThreadInvitationViewModel?, messageIDs: [String]) -> some View {
        task(id: ThreadInvitationRead(model: invitations.map(ObjectIdentifier.init), messageIDs: messageIDs)) {
            await invitations?.prepare(messageIDs: messageIDs)
        }
        .onDisappear { invitations?.stop() }
    }
}

/// What a thread's invitation read depends on: the model and the messages.
private struct ThreadInvitationRead: Equatable {
    let model: ObjectIdentifier?
    let messageIDs: [String]
}

struct ThreadInvitationCard: View {
    let card: ThreadInvitationCardModel
    var reachability: String?
    var calendar: Calendar = .current
    let respond: (NodeCalendarParticipation) -> Void
    var showInCalendar: ((CalendarEventSelection) -> Void)?
    var chooseDestination: ((String) -> Void)?

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                Image(systemName: "calendar").foregroundStyle(PlainpostTokens.Palette.accent).accessibilityHidden(true)
                Text(ThreadInvitationPresentation.title(card)).font(PlainpostTokens.Typography.headline).lineLimit(2)
            }
            Text(ThreadInvitationPresentation.timeLabel(card, calendar: calendar)).font(PlainpostTokens.Typography.callout)
            if let timezone = ThreadInvitationPresentation.originalTimezone(card, calendar: calendar) {
                Text(timezone).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
            let location = ThreadInvitationPresentation.location(card)
            if !location.isEmpty {
                Label(location, systemImage: "mappin.and.ellipse").font(PlainpostTokens.Typography.callout).textSelection(.enabled)
            }
            if let link = ThreadInvitationPresentation.meetingLink(card), let host = link.host {
                Link(destination: link) { Text(verbatim: "Join meeting (" + host + ")") }.font(PlainpostTokens.Typography.callout)
            }
            details
            if case let .explanation(text) = card.availability {
                StatusMessage(.neutral, text, systemImage: "info.circle")
            }
            if let status = ThreadInvitationPresentation.status(card) {
                Text(status).font(PlainpostTokens.Typography.callout.weight(.medium))
                    .accessibilityLabel("Response status: " + status)
                    .accessibilityIdentifier("calendar.invitation.status")
            }
            if let message = card.message ?? reachability {
                Text(message).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText).fixedSize(horizontal: false, vertical: true)
            }
            actions
        }
        .padding(PlainpostTokens.Spacing.m)
        .frame(maxWidth: .infinity, alignment: .leading)
        .plainpostSurface(.inset)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Calendar invitation: " + ThreadInvitationPresentation.title(card))
        .accessibilityIdentifier("calendar.invitation." + card.id)
    }

    @ViewBuilder private var details: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            if !card.invitation.organizer.isEmpty { LabeledContent("Organizer", value: card.invitation.organizer) }
            if !card.invitation.attendeeAddress.isEmpty { LabeledContent("Responding as", value: card.invitation.attendeeAddress) }
            let options = ThreadInvitationViewModel.destinationOptions(card)
            if options.count > 1, let chooseDestination, card.intent == nil {
                Picker("Saves to", selection: Binding(get: { card.selectedDestination ?? "" }, set: { chooseDestination($0) })) {
                    Text("Choose a calendar").tag("")
                    ForEach(options, id: \.id) { Text($0.name).tag($0.id) }
                }
                .pickerStyle(.menu)
                .accessibilityIdentifier("calendar.invitation.destination")
            } else if let destination = ThreadInvitationViewModel.destination(card) {
                LabeledContent("Saves to", value: destination)
            }
            if let scope = ThreadInvitationPresentation.scope(card) { Text(scope).foregroundStyle(PlainpostTokens.Palette.secondaryText) }
        }
        .font(PlainpostTokens.Typography.caption)
    }

    @ViewBuilder private var actions: some View {
        let respondable = if case .respond = card.availability { true } else { false }
        // One line on the Mac; on a phone Show in calendar wraps under the answers.
        FlowLayout(spacing: PlainpostTokens.Spacing.s, lineSpacing: PlainpostTokens.Spacing.s, stretchesLast: false) {
            if respondable {
                responseButton("Accept", .accepted, symbol: "checkmark")
                responseButton("Maybe", .tentative, symbol: "questionmark")
                responseButton("Decline", .declined, symbol: "xmark")
            }
            if let event = card.event, let showInCalendar {
                Button("Show in calendar", systemImage: "calendar") { showInCalendar(CalendarEventSelection(event: event)) }
                    .accessibilityIdentifier("calendar.invitation.show")
            }
        }
        // Touch targets stay full size on a phone.
        #if os(macOS)
        .controlSize(.small)
        #endif
    }

    private func responseButton(_ title: String, _ response: NodeCalendarParticipation, symbol: String) -> some View {
        let selected = ThreadInvitationPresentation.selectedResponse(card) == response
        return Button { respond(response) } label: {
            Label(title, systemImage: selected ? symbol + ".circle.fill" : symbol)
        }
        .buttonStyle(.bordered)
        .tint(selected ? PlainpostTokens.Palette.accent : nil)
        .disabled(!ThreadInvitationViewModel.canRespond(card, response: response))
        .accessibilityLabel(title)
        .accessibilityValue(selected ? "Selected" : "")
        .accessibilityIdentifier("calendar.invitation.respond." + response.rawValue)
    }
}

#if DEBUG
@_spi(DesignPreview)
public enum ThreadInvitationDesignPreview {
    /// Synthetic invitation cards rendered by the production card view.
    @MainActor public static func view(scenario: String) -> AnyView {
        let fixture = ThreadInvitationFixtureService(scenario: scenario)
        let intents = CalendarResponseIntentStore()
        if let receipt = fixture.receipt {
            intents["design-invite"] = .init(command: .init(operationID: receipt.operationID, connectionID: "design", generation: 1, eventID: "design-identity", invitationID: "design-invite", revision: "1", scope: .occurrence, response: .accepted), receipt: receipt)
        }
        let model = ThreadInvitationViewModel(service: fixture, intents: intents)
        return AnyView(
            ScrollView {
                ThreadInvitationCards(model: model, messageID: "design-message", showInCalendar: { _ in })
                    .frame(maxWidth: 640, alignment: .leading)
                    #if os(iOS)
                    .padding(16)
                    #else
                    .padding(24)
                    #endif
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            .background(PlainpostTokens.Palette.canvas)
            .task { await model.prepare(messageIDs: ["design-message"]) }
        )
    }
}

private struct ThreadInvitationFixtureService: CalendarServing {
    let scenario: String
    var receipt: NodeCalendarReceipt? {
        switch scenario {
        case "pending": .init(operationID: "design-op", owner: .email, calendar: .confirmed, delivery: .pending, code: "", eventID: "design-identity", revision: "2")
        case "uncertain": .init(operationID: "design-op", owner: .email, calendar: .confirmed, delivery: .uncertain, code: "acceptance_unknown", eventID: "design-identity", revision: "2")
        default: nil
        }
    }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.caldav], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] {
        [.init(id: "design", generation: 1, kind: .caldav, sendingMailbox: "design-mailbox", attendeeAddress: "me@example.test", delivery: .email, enabled: true, calendars: [.init(id: "work", name: "Work", color: "#557AC6", timezone: "Europe/Zurich", writable: true, scheduling: false)])]
    }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] {
        func invitation(_ id: String, event: String, state: NodeCalendarInvitationState = .actionable) -> NodeCalendarInvitation {
            .init(id: id, eventID: event.replacingOccurrences(of: "event", with: "identity"), messageID: "design-message", uid: event + "@example.test", organizer: "anna@example.test", attendeeAddress: "me@example.test", recurrenceID: "", method: "REQUEST", revision: "1", state: state, sequence: 0, stamp: "20260913T080000Z", calendarEventID: event)
        }
        switch scenario {
        case "superseded": return [invitation("design-invite", event: "design-event", state: .superseded)]
        case "multi": return [invitation("design-invite", event: "design-event"), invitation("design-invite-2", event: "design-event-2")]
        default: return [invitation("design-invite", event: "design-event")]
        }
    }
    func event(id: String) async throws -> NodeCalendarEvent {
        let second = id == "design-event-2"
        return .init(id: id, connectionID: "design", calendarID: "work", recurrenceID: "", organizer: "anna@example.test", revision: "1", sequence: 0, stamp: "", title: second ? "Quarterly planning" : "Design review", location: second ? "Studio 2" : "Room 4 · https://meet.example.com/design-review", notes: "", start: .init(kind: .dateTime, value: second ? "2026-09-18T14:00:00+02:00" : "2026-09-17T09:30:00+02:00", timezone: "Europe/Zurich"), end: .init(kind: .dateTime, value: second ? "2026-09-18T15:30:00+02:00" : "2026-09-17T10:30:00+02:00", timezone: "Europe/Zurich"), recurring: false, cancelled: false, attendeeAddress: "me@example.test", response: receipt == nil ? .needsAction : .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "", threadID: "design-thread", messageID: "design-message", providerLink: "")
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { receipt.map { [$0] } ?? [] }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { throw NodeCalendarError.unsupported }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unsupported }
}
#endif
