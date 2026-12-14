import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// One user response intent. The frozen command keeps its operation ID until
/// the durable receipt is terminal; a changed response is a new intent.
struct CalendarResponseIntent: Codable, Equatable, Sendable {
    var command: NodeCalendarCommand
    var receipt: NodeCalendarReceipt?
    /// Last ledger write; orders eviction of settled history. Absent in older ledgers.
    var updatedAt: Date?
    /// The core stopped checking it (P7-u1): final, outcome unknown, never sent again. Absent in older ledgers.
    var abandoned: Bool?
    var response: NodeCalendarParticipation { command.response ?? .none }
    /// Nothing more happens to it: a terminal receipt, or given up.
    var isFinal: Bool { abandoned == true || receipt.map(ThreadInvitationViewModel.isTerminal) == true }
    /// Settled history that can never produce another external effect.
    var isEvictable: Bool {
        guard abandoned != true, let receipt, ThreadInvitationViewModel.isTerminal(receipt) else { return false }
        return receipt.delivery != .uncertain && receipt.calendar != .uncertain
    }
    var isSuccessful: Bool {
        guard let receipt else { return false }
        return receipt.calendar == .confirmed && [.confirmed, .notNeeded].contains(receipt.delivery)
    }
}

/// The responses this process sent, by invitation: what a card shows while its operation is on its way, shared by the
/// thread card and the event popover of the same calendar. The core keeps the durable ledger (phase 7 decision 12):
/// it follows every response to its end, and a relaunch reads the invitation's state from it; the pre-switch
/// `response-intents.json` is handed to the core once (`CalendarSwitchImport`).
@MainActor final class CalendarResponseIntentStore {
    private final class WeakStore { weak var value: CalendarResponseIntentStore? }
    private static var stores: [String: WeakStore] = [:]
    /// One live ledger per calendar: the thread card and the event popover share it instead of overwriting each other.
    static func shared(key: String) -> CalendarResponseIntentStore {
        if let existing = stores[key]?.value { return existing }
        let store = CalendarResponseIntentStore()
        let box = WeakStore(); box.value = store
        stores = stores.filter { $0.value.value != nil }
        stores[key] = box
        return store
    }
    /// The ledger of a calendar service: by its account, else its own.
    static func shared(for service: any CalendarServing) -> CalendarResponseIntentStore {
        if let calendar = service as? any AccountCalendar { return shared(key: "account:" + calendar.accountID) }
        return CalendarResponseIntentStore()
    }
    private var intents: [String: CalendarResponseIntent] = [:]
    private let limit: Int
    private let clock: () -> Date
    init(limit: Int = 512, clock: @escaping () -> Date = Date.init) {
        self.limit = limit; self.clock = clock
    }
    subscript(invitationID: String) -> CalendarResponseIntent? {
        get { intents[invitationID] }
        set {
            var value = newValue
            value?.updatedAt = clock()
            intents[invitationID] = value
            evict(keeping: invitationID)
        }
    }
    /// Only settled history is evicted, oldest successful entries first.
    /// Unresolved, uncertain or possibly admitted intents are never evicted,
    /// so the ledger may exceed its limit rather than re-enable a send.
    private func evict(keeping current: String) {
        guard intents.count > limit else { return }
        let candidates = intents.filter { $0.key != current && $0.value.isEvictable }
            .sorted { ($0.value.isSuccessful ? 0 : 1, $0.value.updatedAt ?? .distantPast) < ($1.value.isSuccessful ? 0 : 1, $1.value.updatedAt ?? .distantPast) }
        for (id, _) in candidates.prefix(intents.count - limit) { intents[id] = nil }
    }
}

/// Selection handed from a thread card to the week view: the opaque event,
/// its connection/calendar scope and the original occurrence identity.
public struct CalendarEventSelection: Equatable, Sendable {
    public let eventID: String
    public let connectionID: String
    public let calendarID: String
    public let recurrenceID: String
    public let start: NodeCalendarTime
    public init(event: NodeCalendarEvent) {
        eventID = event.id; connectionID = event.connectionID; calendarID = event.calendarID
        recurrenceID = event.recurrenceID; start = event.start
    }
    func matches(_ event: NodeCalendarEvent) -> Bool {
        event.id == eventID && event.connectionID == connectionID && event.calendarID == calendarID && event.recurrenceID == recurrenceID
    }
}

/// Where "Back to thread" returns after "Show in calendar".
struct ThreadCalendarReturn: Equatable {
    let selection: CalendarEventSelection
    let destination: PlainpostDestination
    let messageID: String
}

public enum ThreadInvitationAvailability: Equatable, Sendable {
    case respond(NodeCalendarConnection)
    case explanation(String)
}

public struct ThreadInvitationCardModel: Identifiable, Equatable, Sendable {
    public var id: String { invitation.id }
    public var invitation: NodeCalendarInvitation
    public var event: NodeCalendarEvent?
    public var availability: ThreadInvitationAvailability
    var intent: CalendarResponseIntent?
    public var isSubmitting = false
    public var message: String?
    /// The destination calendar chosen for a new attendee copy.
    public var selectedDestination: String?
    public var receipt: NodeCalendarReceipt? { intent?.receipt }
    /// The core stopped checking this response (P7-u1): its outcome is unknown for good.
    public var outcomeUnknown: Bool { intent?.abandoned == true }
}

@MainActor
public final class ThreadInvitationViewModel: ObservableObject {
    @Published public private(set) var cards: [ThreadInvitationCardModel] = []
    @Published public private(set) var reachabilityMessage: String?
    private var connections: [NodeCalendarConnection] = []
    private let service: any CalendarServing
    private let intents: CalendarResponseIntentStore
    private var messageIDs: [String] = []
    /// Advances on every thread read; fences invitation reads.
    private var generation: UInt64 = 0
    /// Advances only on stop (account switch or leaving); fences response results.
    private var lifetime: UInt64 = 0
    private var updatesTask: Task<Void, Never>?
    private var changesTask: Task<Void, Never>?
    /// A Node without the calendar capability enabled shows no cards.
    private var calendarEnabled: Bool?
    /// The mail account of a message (nil when unknown): on a merged calendar its invitations are read from that
    /// account's calendar, and a Direct account's never wait on the Node's capability (P7-u3).
    var messageAccount: (@MainActor (String) -> String?)?

    public convenience init(service: any CalendarServing) {
        self.init(service: service, intents: CalendarResponseIntentStore())
    }
    init(service: any CalendarServing, intents: CalendarResponseIntentStore) {
        self.service = service; self.intents = intents
    }

    public func cards(forMessageID messageID: String) -> [ThreadInvitationCardModel] {
        cards.filter { $0.invitation.messageID == messageID }
    }

    /// Reads invitations for a thread. The Node prepares old messages lazily; a `pending_parse` placeholder is read
    /// again when the core announces the thread's invitations changed (decision 5; P7-d removed the backoff poll).
    public func prepare(messageIDs requested: [String]) async {
        var seen: Set<String> = []
        let ids = requested.filter { !$0.isEmpty && $0.utf8.count <= 512 && !$0.contains("\0") && seen.insert($0).inserted }
        let started = beginGeneration()
        if ids != messageIDs { cards = []; reachabilityMessage = nil }
        messageIDs = ids
        guard !ids.isEmpty else { return }
        if calendarEnabled != true, !onlyDirectMessages(ids) {
            do {
                calendarEnabled = try await service.capabilities().enabled
            } catch let error as NodeCalendarError where error == .unsupported {
                calendarEnabled = false
            } catch {
                // An unreachable Node keeps the last known capability; reads report it.
            }
            guard generation == started else { return }
            if calendarEnabled == false { cards = []; return }
        }
        observeUpdates()
        await reload(generation: started)
        guard generation == started else { return }
        // Reopening re-reads the persisted durable status of every known intent.
        for card in cards where card.intent != nil {
            await refreshReceipt(invitationID: card.id)
            guard generation == started else { return }
        }
    }

    public func respond(invitation: NodeCalendarInvitation, response: NodeCalendarParticipation) async {
        guard [.accepted, .tentative, .declined].contains(response),
              let card = cards.first(where: { $0.id == invitation.id }), card.invitation == invitation,
              Self.canRespond(card, response: response),
              case let .respond(connection) = card.availability else { return }
        let started = lifetime
        let intent: CalendarResponseIntent
        if let existing = card.intent, existing.receipt == nil, existing.response == response {
            // Admission was never confirmed: replay the same frozen operation.
            intent = existing
        } else {
            let scope: NodeCalendarScope = invitation.recurrenceID.isEmpty && card.event?.recurring == true ? .series : .occurrence
            // The destination is sent only when the user had to choose one.
            let target = Self.destinationOptions(card).count > 1 ? card.selectedDestination : nil
            intent = .init(command: .init(
                operationID: UUID().uuidString, connectionID: connection.id, generation: connection.generation,
                eventID: invitation.eventID, invitationID: invitation.id, revision: invitation.revision,
                scope: scope, response: response, targetCalendarID: target))
            // Persisted before dispatch so a crash or recreated view keeps this operation.
            intents[invitation.id] = intent
        }
        update(invitation.id) { $0.intent = intent; $0.isSubmitting = true; $0.message = nil }
        do {
            let receipt = try await service.submit(intent.command)
            guard lifetime == started else { return }
            // A repeated identical intent may be answered with its original receipt.
            guard receipt.operationID == intent.command.operationID || receipt.eventID == intent.command.eventID else { throw NodeCalendarError.invalidResponse }
            update(invitation.id) { $0.isSubmitting = false }
            apply(receipt, invitationID: invitation.id)
        } catch {
            guard lifetime == started, !(error is CancellationError) else { return }
            update(invitation.id) { $0.isSubmitting = false }
            await submissionFailed(error, intent: intent)
        }
    }

    /// Chooses where a new attendee copy is saved; only an eligible writable
    /// calendar of the responding connection can be chosen.
    public func selectDestination(invitationID: String, calendarID: String) {
        guard let card = cards.first(where: { $0.id == invitationID }),
              Self.destinationOptions(card).contains(where: { $0.id == calendarID }) else { return }
        update(invitationID) { $0.selectedDestination = calendarID; $0.message = nil }
    }

    /// Account switch or leaving the thread: stale cards are cleared and late
    /// results discarded. Durable intents remain for the next reopen.
    public func stop() {
        generation &+= 1; lifetime &+= 1
        updatesTask?.cancel(); updatesTask = nil
        changesTask?.cancel(); changesTask = nil
        cards = []; messageIDs = []; reachabilityMessage = nil
    }

    // MARK: Presentation

    /// A response the core stopped checking (P7-u1): final, and it may have been saved.
    nonisolated public static func abandonedText(receipt: NodeCalendarReceipt?) -> String {
        receipt?.calendar == .confirmed
            ? "Calendar saved; couldn’t confirm the response was sent"
            : "Couldn’t confirm this response. It may have been saved; check your calendar."
    }

    nonisolated public static func statusText(receipt: NodeCalendarReceipt) -> String {
        if receipt.calendar == .confirmed && receipt.delivery == .pending {
            return receipt.code == "remap_required"
                ? "Calendar saved; response waiting for a sending mailbox" : "Calendar saved; response pending"
        }
        if receipt.delivery == .uncertain {
            return "Response delivery is uncertain"
        }
        switch receipt.calendar {
        case .pending:
            return receipt.code == "remap_required"
                ? "Response waiting for a sending mailbox" : "Response pending; calendar not saved yet"
        case .inFlight: return "Saving response to calendar"
        case .uncertain:
            if receipt.code == "disconnected" {
                return receipt.delivery == .failed
                    ? "Response not sent; the calendar was disconnected"
                    : "Response not confirmed; the calendar was disconnected"
            }
            return receipt.code == "stale_generation"
                ? "Response not confirmed; the calendar connection changed while it was saving"
                : "Checking whether the calendar saved your response"
        case .failed:
            switch receipt.code {
            case "stale_generation": return "Response not saved; the calendar connection changed"
            case "disconnected": return "Response not saved; the calendar was disconnected"
            case "trust_changed": return "Response not saved; account access changed"
            case "conflict": return "Response not saved; the invitation or event changed"
            default: return "Response not saved to calendar"
            }
        case .confirmed, .notNeeded:
            switch receipt.delivery {
            case .inFlight: return "Calendar saved; sending response"
            case .failed:
                switch receipt.code {
                case "stale_revision": return "Calendar saved; response not sent because the event changed"
                case "disconnected": return "Calendar saved; response not sent because the calendar was disconnected"
                case "delivery_rejected": return "Calendar saved; the mail server rejected the response"
                default: return "Calendar saved; response not sent"
                }
            // Confirmed means SMTP or provider submission, never read or recipient delivery.
            case .confirmed: return "Response sent"
            case .notNeeded: return receipt.owner == .email ? "Calendar saved" : "Response sent"
            case .pending, .uncertain: return "Calendar saved; response pending"
            }
        }
    }

    /// Terminal receipts have no further automatic worker progress.
    nonisolated static func isTerminal(_ receipt: NodeCalendarReceipt) -> Bool {
        // Work settled by a reconnect or disconnect never progresses again.
        if receipt.code == "stale_generation" || receipt.code == "disconnected" { return true }
        switch receipt.calendar {
        case .failed: return true
        case .confirmed, .notNeeded: return [.confirmed, .notNeeded, .failed, .uncertain].contains(receipt.delivery)
        default: return false
        }
    }

    /// Placeholder revision while a calendar of the connection is still syncing.
    nonisolated static let indexPending = "calendar_index_pending"
    nonisolated static let indexPendingText = "Calendar is still syncing. Respond when it finishes."

    /// What a card's time label resolves: the event's span or the invitation's, and the start alone.
    nonisolated static func timeSpans(_ card: ThreadInvitationCardModel) -> [(start: NodeCalendarTime, end: NodeCalendarTime)] {
        let start = card.event?.start ?? card.invitation.start, end = card.event?.end ?? card.invitation.end
        guard let start else { return [] }
        return (end.map { [(start, $0)] } ?? []) + [(start, start)]
    }

    nonisolated static func canRespond(_ card: ThreadInvitationCardModel, response: NodeCalendarParticipation) -> Bool {
        guard case .respond = card.availability, !card.isSubmitting else { return false }
        guard let intent = card.intent else {
            return destinationOptions(card).count <= 1 || card.selectedDestination != nil
        }
        // Given up: it may have been saved, so nothing is sent over it.
        guard intent.abandoned != true else { return false }
        // Unconfirmed admission may only replay the same frozen response.
        guard let receipt = intent.receipt else { return intent.response == response }
        // Admitted/pending intents and uncertain delivery never offer another send.
        guard isTerminal(receipt), receipt.delivery != .uncertain else { return false }
        if receipt.calendar == .failed || receipt.delivery == .failed { return true }
        return response != intent.response
    }

    nonisolated static func availability(invitation: NodeCalendarInvitation, event: NodeCalendarEvent?, connections: [NodeCalendarConnection]) -> ThreadInvitationAvailability {
        let attendee = invitation.attendeeAddress
        switch invitation.state {
        case .superseded: return .explanation("The organizer sent a newer version of this invitation. Respond to the latest one.")
        case .cancelled: return .explanation("The organizer cancelled this event.")
        case .informational:
            switch invitation.revision {
            case "invalid_calendar": return .explanation("This calendar attachment couldn’t be read as a meeting invitation.")
            case "invitation_limit": return .explanation("This message has more calendar invitations than Plainpost can show. Respond from your calendar provider.")
            default: return .explanation("This calendar message is for information only. There’s nothing to respond to.")
            }
        case .unresolved:
            if invitation.revision == "pending_parse" { return .explanation("Checking this invitation…") }
            if invitation.revision == Self.indexPending { return .explanation(Self.indexPendingText) }
            if attendee.isEmpty {
                return .explanation("This invitation isn’t addressed to one of your verified addresses. It may have been forwarded, so Plainpost won’t respond for you.")
            }
            return .explanation("Plainpost couldn’t match this invitation to a single event. Respond from your calendar provider.")
        case .actionable:
            break
        }
        guard invitation.method.uppercased() == "REQUEST" else {
            return .explanation("Plainpost can’t respond to this kind of calendar message.")
        }
        if let event, event.cancelled { return .explanation("The organizer cancelled this event.") }
        if let event, !event.attendeeAddress.isEmpty, event.attendeeAddress.lowercased() != attendee.lowercased() {
            return .explanation("Your calendar lists a different attendee for this event, so Plainpost won’t respond as \(attendee).")
        }
        let matches = connections.filter { $0.enabled && $0.attendeeAddress.lowercased() == attendee.lowercased() && (event == nil || $0.id == event?.connectionID) }
        guard let connection = matches.first else {
            return .explanation("No connected calendar responds as \(attendee). Connect one in Calendar settings to respond.")
        }
        guard matches.count == 1 else {
            return .explanation("More than one calendar connection responds as \(attendee). Plainpost won’t guess which one to use.")
        }
        if let event {
            let collection = connection.calendars.first { $0.id == event.calendarID }
            if collection?.writable == false || connection.kind == .google && !event.canRespond {
                return .explanation(event.disabledReason.isEmpty ? "This calendar is read-only, so Plainpost can’t save a response." : event.disabledReason)
            }
        } else if connection.kind == .google {
            return .explanation("Google Calendar hasn’t made this invitation available yet. Check again later or respond in Google Calendar.")
        } else if !connection.calendars.isEmpty && !connection.calendars.contains(where: \.writable) {
            return .explanation("This calendar connection has no writable calendar, so Plainpost can’t save a response.")
        }
        return .respond(connection)
    }

    /// Calendars that could hold a new attendee copy for an invitation without a
    /// resolved event: the connection's writable basic CalDAV calendars.
    nonisolated static func destinationOptions(_ card: ThreadInvitationCardModel) -> [NodeCalendarCollection] {
        guard case let .respond(connection) = card.availability, card.event == nil, connection.kind == .caldav else { return [] }
        return connection.calendars.filter { $0.writable && !$0.scheduling }
    }

    /// Where the response will be saved, stated before submission. With several
    /// possible calendars nothing is claimed until the user chooses one.
    nonisolated static func destination(_ card: ThreadInvitationCardModel) -> String? {
        guard case let .respond(connection) = card.availability else { return nil }
        if let event = card.event {
            return connection.calendars.first { $0.id == event.calendarID }?.name ?? "Calendar for \(connection.attendeeAddress)"
        }
        let options = destinationOptions(card)
        if options.count > 1 {
            return options.first { $0.id == card.selectedDestination }?.name
        }
        if options.count == 1 { return options[0].name + " (or the existing event if it’s already in your calendar)" }
        return "The matching event in your calendar for \(connection.attendeeAddress)"
    }

    nonisolated static func unreachableMessage(_ error: Error) -> String {
        switch error as? NodeCalendarError {
        case .unauthorized: return "Calendar authorization expired. Reconnect in Calendar settings."
        case .unsupported:
            return NodeWording.current.isHosted ? PlainpostSyncCopy.invitationsNotNow : "Calendar is unavailable. Update your server to respond to invitations."
        case .conflict: return "Calendar access changed. Showing the last known invitation status."
        default: return "Can’t reach \(NodeWording.current.yourName). Showing the last known invitation status."
        }
    }

    // MARK: Loading

    /// The thread's messages by mail account, in the order each account first appears (an unknown account is nil).
    private func messagesByAccount(_ ids: [String]) -> [(account: String?, ids: [String])] {
        var groups: [(account: String?, ids: [String])] = []
        for id in ids {
            let account = messageAccount?(id)
            if let index = groups.firstIndex(where: { $0.account == account }) {
                groups[index].ids.append(id)
            } else {
                groups.append((account, [id]))
            }
        }
        return groups
    }

    /// Every message is a Direct account's: its calendar is this device's own, whatever the Node offers.
    private func onlyDirectMessages(_ ids: [String]) -> Bool {
        guard let direct = (service as? any AccountCalendar)?.directAccountIDs, !direct.isEmpty, let messageAccount else { return false }
        return ids.allSatisfy { messageAccount($0).map(direct.contains) ?? false }
    }

    private func reload(generation started: UInt64) async {
        let ids = messageIDs
        do {
            var invitations: [NodeCalendarInvitation] = []
            for (account, accountIDs) in messagesByAccount(ids) {
                for start in stride(from: 0, to: accountIDs.count, by: 200) {
                    let batch = Array(accountIDs[start..<min(accountIDs.count, start + 200)])
                    if let calendar = service as? any AccountCalendar {
                        invitations += try await calendar.invitations(messageIDs: batch, accountID: account)
                    } else {
                        invitations += try await service.invitations(messageIDs: batch)
                    }
                    guard generation == started else { return }
                }
            }
            let order = Dictionary(ids.enumerated().map { ($1, $0) }, uniquingKeysWith: { first, _ in first })
            var unique: Set<String> = []
            invitations = invitations.enumerated()
                .filter { order[$0.element.messageID] != nil && unique.insert($0.element.id).inserted }
                .sorted { (order[$0.element.messageID] ?? 0, $0.offset) < (order[$1.element.messageID] ?? 0, $1.offset) }
                .map(\.element)
            if invitations.contains(where: { $0.state == .actionable }) {
                connections = try await service.connections()
                guard generation == started else { return }
            }
            var next: [ThreadInvitationCardModel] = []
            for invitation in invitations {
                let previous = cards.first { $0.id == invitation.id }
                // Only the Node-resolved projected event is read; the invitation
                // identity is never a stored event ID.
                var event = previous?.event?.id == invitation.calendarEventID ? previous?.event : nil
                if let eventID = invitation.calendarEventID {
                    do { event = try await service.event(id: eventID) }
                    catch let error as NodeCalendarError where error == .unavailable || error == .deliveryUncertain {}
                    catch { event = nil }
                    guard generation == started else { return }
                }
                // A possibly admitted intent is kept even when the invitation
                // changed; reconciliation releases it only if the Node never saw it.
                let intent = intents[invitation.id]
                next.append(.init(
                    invitation: invitation, event: event,
                    availability: Self.availability(invitation: invitation, event: event, connections: connections),
                    intent: intent, isSubmitting: previous?.isSubmitting ?? false, message: previous?.message,
                    selectedDestination: previous?.selectedDestination))
            }
            // The cards' times are the core's (decision 11), resolved off the main actor before they draw (in the
            // device's zone, the cards' calendar).
            await CalendarTimes.prepare(spans: next.flatMap(Self.timeSpans), zone: TimeZone.current)
            guard generation == started else { return }
            cards = next
            reachabilityMessage = nil
        } catch {
            guard generation == started, !(error is CancellationError) else { return }
            // Offline keeps the last durable status already on screen.
            reachabilityMessage = Self.unreachableMessage(error)
        }
    }

    private func refreshReceipt(invitationID: String) async {
        // An in-flight submission owns its intent until the Node answers.
        guard let intent = intents[invitationID], cards.first(where: { $0.id == invitationID })?.isSubmitting != true else { return }
        let started = lifetime
        do {
            let receipts = try await service.receipts(operationIDs: [intent.command.operationID])
            guard lifetime == started else { return }
            // One requested operation: an alias answers with its original receipt.
            if let receipt = receipts.first { apply(receipt, invitationID: invitationID) }
        } catch {
            guard lifetime == started, !(error is CancellationError) else { return }
            if (error as? NodeCalendarError) == .deliveryUncertain {
                // The core gave it up (P7-u1): final, never sent again, and no more polling. Its last receipt may have
                // been applied meanwhile: the same operation is enough.
                guard var given = intents[invitationID], given.command.operationID == intent.command.operationID,
                      given.abandoned != true else { return }
                given.abandoned = true
                intents[invitationID] = given
                update(invitationID) { card in
                    card.intent = given
                    card.message = nil
                }
            } else if intents[invitationID] != intent {
                return
            } else if (error as? NodeCalendarError) == .unknownOperation {
                guard intent.receipt == nil else { return }
                // Only the Node's explicit unknown-operation signal proves it was never admitted.
                intents[invitationID] = nil
                update(invitationID) { card in
                    card.intent = nil
                    if case .respond = card.availability, card.message == nil {
                        card.message = "\(NodeWording.current.yourNameCapitalized) didn’t receive this response. Choose a response to send it."
                    }
                }
            } else {
                // 409s (authority, trust, mailbox mapping) and outages keep the intent.
                reachabilityMessage = Self.unreachableMessage(error)
            }
        }
    }

    /// No submit failure proves non-admission on its own (a 409, rejected
    /// authentication or an unreadable 2xx can follow durable admission), so the
    /// frozen intent is kept and reconciled through operations/read.
    private func submissionFailed(_ error: Error, intent: CalendarResponseIntent) async {
        let id = intent.command.invitationID
        switch error as? NodeCalendarError {
        case .unavailable:
            update(id) { $0.message = "Can’t reach \(NodeWording.current.yourName). Your response isn’t confirmed; choose it again to resend the same response." }
        case .conflict:
            update(id) { $0.message = "Response not confirmed. The invitation, calendar connection, or sending mailbox may have changed. Checking…" }
            await reload(generation: beginGeneration())
        case .unauthorized:
            update(id) { $0.message = "Calendar authorization expired. Your response isn’t confirmed; reconnect in Calendar settings." }
        case .targetCalendarRequired:
            update(id) { $0.message = "Choose which calendar saves this response, then respond again." }
        case .calendarIndexPending:
            // The Node refused before admission: no operation exists to reconcile.
            if intents[id]?.command.operationID == intent.command.operationID { intents[id] = nil }
            update(id) { card in
                card.intent = nil
                card.message = Self.indexPendingText
            }
            await reload(generation: beginGeneration())
        default:
            update(id) { $0.message = "Plainpost couldn’t confirm that \(NodeWording.current.yourName) received this response. Checking again…" }
        }
    }

    private func apply(_ receipt: NodeCalendarReceipt, invitationID: String? = nil) {
        guard let index = cards.firstIndex(where: { card in invitationID.map { card.id == $0 } ?? (card.intent?.command.operationID == receipt.operationID) }),
              var intent = cards[index].intent, intent.receipt != receipt else { return }
        intent.receipt = receipt
        intents[cards[index].id] = intent
        cards[index].intent = intent
        cards[index].message = nil
    }

    private func beginGeneration() -> UInt64 {
        generation &+= 1
        return generation
    }

    private func update(_ invitationID: String, _ change: (inout ThreadInvitationCardModel) -> Void) {
        guard let index = cards.firstIndex(where: { $0.id == invitationID }) else { return }
        change(&cards[index])
    }

    // MARK: Shared refresh

    private func observeChanges() {
        guard changesTask == nil, let calendar = service as? any AccountCalendar else { return }
        let started = lifetime
        changesTask = Task { [weak self] in
            for await change in await calendar.calendarChanges() {
                guard let self, self.lifetime == started, !Task.isCancelled else { return }
                switch change.scope {
                case .invitations, .window:
                    // A parsed invitation, a resolved event or a settled response: read the thread's cards again.
                    let current = self.generation
                    await self.reload(generation: current)
                    for card in self.cards where card.intent.map({ !$0.isFinal }) == true {
                        await self.refreshReceipt(invitationID: card.id)
                    }
                case .receipts:
                    for card in self.cards where card.intent.map({ change.operationIDs.isEmpty || change.operationIDs.contains($0.command.operationID) }) == true {
                        await self.refreshReceipt(invitationID: card.id)
                    }
                case .connections, .access:
                    break
                }
            }
        }
    }

    private func observeUpdates() {
        observeChanges()
        guard updatesTask == nil else { return }
        let service = service, started = lifetime
        updatesTask = Task { [weak self] in
            let stream = await service.receiptUpdates()
            for await receipt in stream {
                guard let self, self.lifetime == started else { return }
                await self.receiptObserved(receipt)
            }
        }
    }

    private func receiptObserved(_ receipt: NodeCalendarReceipt) async {
        apply(receipt)
        guard receipt.calendar == .confirmed,
              cards.contains(where: { $0.invitation.eventID == receipt.eventID || $0.event?.id == receipt.eventID || $0.intent?.command.operationID == receipt.operationID })
        else { return }
        // A confirmed response (invitation identity) or calendar edit (stored
        // event) re-reads invitations, picking up a newly resolved event.
        await reload(generation: beginGeneration())
    }
}
