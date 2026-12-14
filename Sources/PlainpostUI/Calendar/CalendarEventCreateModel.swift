import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes
import SwiftUI

/// The synced calendar preferences, as the form and Settings › Calendars read and save them.
protocol CalendarPreferencesStore: Sendable {
    func load() -> CalendarPreferences
    func save(_ preferences: CalendarPreferences)
}

/// The synced links from events to the emails they came from.
protocol CalendarEventLinkStore: Sendable {
    func save(_ link: CalendarEventLink)
    func link(eventID: String) -> CalendarEventLink?
    func delete(eventID: String)
    func resolve(_ link: CalendarEventLink) -> (accountID: String, messageID: MessageID)?
}

/// Both record kinds over the mail store. The event comes first: a link or preference that can't
/// be saved stays a local shortfall and never reads as a failed create.
struct SQLiteCalendarRecordStore: CalendarPreferencesStore, CalendarEventLinkStore {
    let store: SQLiteMailStore

    func load() -> CalendarPreferences {
        (try? store.calendarPreferences()) ?? CalendarPreferences(updatedAt: Date(timeIntervalSince1970: 0))
    }
    func save(_ preferences: CalendarPreferences) { try? store.saveCalendarPreferences(preferences) }
    func save(_ link: CalendarEventLink) { try? store.saveCalendarEventLink(link) }
    func link(eventID: String) -> CalendarEventLink? { (try? store.calendarEventLink(eventID: eventID)) ?? nil }
    func delete(eventID: String) { try? store.deleteCalendarEventLink(eventID: eventID) }
    func resolve(_ link: CalendarEventLink) -> (accountID: String, messageID: MessageID)? {
        (try? store.localMessageID(forRFCMessageID: link.messageID, accountID: link.accountID)) ?? nil
    }
}

/// Where the runtime's calendar records live. Previews and the cached calendar use `transient`.
struct CalendarRecordStores: @unchecked Sendable {
    let preferences: any CalendarPreferencesStore
    let links: any CalendarEventLinkStore
    /// Another device changed a record.
    var remoteChanges: AnyPublisher<Void, Never> = Empty().eraseToAnyPublisher()
    /// Whose records these are: a replaced runtime's differ.
    var identity: AnyHashable = UUID()

    static var transient: CalendarRecordStores {
        let memory = TransientCalendarRecords()
        return CalendarRecordStores(preferences: memory, links: memory)
    }
}

/// Keeps the records for one window's life, with no store behind it.
final class TransientCalendarRecords: CalendarPreferencesStore, CalendarEventLinkStore, @unchecked Sendable {
    private let lock = NSLock()
    private var preferences = CalendarPreferences(updatedAt: Date(timeIntervalSince1970: 0))
    private var links: [String: CalendarEventLink] = [:]

    func load() -> CalendarPreferences { lock.withLock { preferences } }
    func save(_ preferences: CalendarPreferences) { lock.withLock { self.preferences = preferences } }
    func save(_ link: CalendarEventLink) { lock.withLock { links[link.eventID] = link } }
    func link(eventID: String) -> CalendarEventLink? { lock.withLock { links[eventID] } }
    func delete(eventID: String) { _ = lock.withLock { links.removeValue(forKey: eventID) } }
    func resolve(_ link: CalendarEventLink) -> (accountID: String, messageID: MessageID)? { nil }
}

/// A calendar the form can add to.
/// One writable calendar the form offers, keyed by its connection and its ID: two accounts can name a calendar alike
/// (Google calendar IDs, P7-g2).
struct CalendarEventCalendarChoice: Identifiable, Equatable {
    let connection: NodeCalendarConnection
    let collection: NodeCalendarCollection
    /// The connection's account ("" when the calendar can't say).
    var accountID = ""
    var id: String { connection.id + "/" + collection.id }

    /// Whether the draft's calendar is this one: its ID, on its connection when the draft names one.
    func isChosen(by draft: CalendarEventDraft) -> Bool {
        collection.id == draft.calendarID && (draft.connectionID == nil || draft.connectionID == connection.id)
    }

    /// How the synced preferences name it.
    var key: CalendarChoiceKey { CalendarChoiceKey(accountID: accountID, calendarID: collection.id) }
}

/// A create that hasn't shown up in the week yet: the dashed "Saving…" block.
struct CalendarPendingCreate: Equatable, Identifiable {
    let operationID: String
    let eventID: String
    let slot: CalendarSlot
    let title: String
    let calendarID: String
    var state: NodeCalendarStepState
    /// The connection the create went to: with `calendarID`, which account's calendar it is on.
    var connectionID = ""
    var id: String { operationID }
}

/// What a create's toast says and offers.
struct CalendarCreateToast: Hashable {
    enum Action: Hashable { case open, checkAgain, tryAgain }

    let title: String
    var detail: String?
    var action: Action?
    /// Stays until acted on or dismissed: something still needs the user.
    var isSticky = false

    var announcement: String { [title, detail].compactMap { $0 }.joined(separator: ". ") }
    /// Goes by itself after a while: not a sticky one, nor the save still under way.
    var autoDismisses: Bool { !isSticky }
    var actionTitle: String? {
        switch action {
        case .open: "Open"
        case .checkAgain: "Check again"
        case .tryAgain: "Try again"
        case nil: nil
        }
    }
}

/// A create on its way, as the app kept it on disk before the switch to the core (`create-intents.json`): read only by
/// the switch's import (`CalendarSwitchImport`), which hands it to the core.
struct CalendarCreateIntent: Codable, Equatable, Sendable {
    let command: NodeCalendarCommand
    let draft: CalendarEventDraft
    var receipt: NodeCalendarReceipt?
    var isAutomatic = false
    /// The last-used choices and the email link are saved, once, on confirmation.
    var remembered = false
}

/// One new event, from the form to its final receipt. The form closes as soon as the Node admits
/// the command; the model goes on following that operation through `operations/read`, so a closed
/// popover or window loses nothing. Its first receipt is always `pending`.
///
/// One operation ID per submission of a draft:
/// - A send that may have arrived (`deliveryUncertain`) is never called failed: its receipt is read.
///   Only the Node saying it never saw the operation, or a send that never left, is "not saved".
/// - `calendar = failed` means nothing stands, so the next save takes a new ID.
/// - `delivery = failed` is never retried: the event stands, and sending again would duplicate.
/// - Check again only reads.
@MainActor
final class CalendarEventCreateModel: ObservableObject, Identifiable {
    enum Phase: Equatable {
        case editing, submitting
        case admitted(NodeCalendarReceipt)
        case failed(String)
    }

    /// What the week and the toast read. The draft isn't part of it: the form observes this model
    /// itself, and typing doesn't redraw the week.
    let statusChanges = PassthroughSubject<Void, Never>()
    @Published var draft: CalendarEventDraft
    @Published private(set) var calendars: [CalendarEventCalendarChoice] = []
    @Published private(set) var phase: Phase = .editing { willSet { statusChanges.send() } }
    @Published private(set) var isOpen = true { willSet { statusChanges.send() } }
    @Published var showDiscardConfirmation = false
    @Published private(set) var zoomLink = ""
    /// The latest receipt of the admitted operation.
    @Published private(set) var receipt: NodeCalendarReceipt? { willSet { statusChanges.send() } }
    @Published private var ending: Ending? { willSet { statusChanges.send() } }
    @Published private var dismissedToast: CalendarCreateToast? { willSet { statusChanges.send() } }
    /// The Node holds an earlier version of a draft that was edited after a lost reply.
    @Published private(set) var savedEarlierDetails = false

    private(set) var prefill: CalendarEventDraft
    /// Nobody sees a form for it: Ask Mail's Add to Calendar. Takes no last-used choices, and
    /// leaves them alone.
    let isAutomatic: Bool
    /// The draft it was asked for, before the defaults: a retry of the same request finds it.
    let requested: CalendarEventDraft

    private enum Ending: Equatable {
        /// Nothing reached the Node, and the form has closed.
        case unreachable(String)
        /// Following ran out of patience; the Node may still finish.
        case stillUnconfirmed
        /// The Node pruned the finished operation. Done, as far as anyone can say, and nothing
        /// more is said; the ID is never submitted again.
        case forgotten
        case unauthorized
        /// The account's calendar went away (signed out, another account): nothing more to say.
        case stopped
        /// The core stopped checking (P7-u1): the outcome is unknown for good. It may be on the calendar, so it is
        /// never sent again and nothing more is read.
        case abandoned
    }

    private struct Submission {
        let command: NodeCalendarCommand
        let draft: CalendarEventDraft
    }

    private let service: any CalendarServing
    private let preferences: any CalendarPreferencesStore
    private let links: any CalendarEventLinkStore
    private let clock: () -> Date
    private let sleep: @Sendable (Duration) async throws -> Void
    private var submission: Submission?
    private var saveTask: Task<Void, Never>?
    private var followTask: Task<Void, Never>?
    private var updatesTask: Task<Void, Never>?
    private var confirmedAt: Date?
    /// The send may have reached the Node: it is followed, and draws its block.
    private var mayHaveArrived = false
    private var remembered = false
    private var unknownGraceStart: Date?
    /// The last send met a 409. If it never arrived its connection has changed, so it goes again
    /// as a new operation, on the calendars as they are now.
    private var sendConflicted = false
    /// The draft stands as it was sent: Try again brings it back, defaults aside.
    private var keepsDraft = false
    /// A personal meeting link typed in this form, saved with the event.
    private var usesTypedZoomLink = false
    /// Ask Mail was told it couldn't say whether this arrived: the next add asks first.
    private(set) var awaitsChatRetry = false
    /// What this create owes the app once the core confirms it (decision 12): recorded before the send, applied once.
    var effects: CalendarCreateEffects?
    /// The account the create goes through (the effects' key).
    var accountID = ""
    /// The operation whose effects are on the ledger already.
    private var effectsRecorded: String?
    /// The form's guest field: commits what is typed, and answers whether it closed a list.
    var commitTypedGuests: (() -> Void)?
    var closeGuestSuggestions: (() -> Bool)?
    var hasTypedGuest = false
    /// What the conversation calls its people, by lowercased address, for the guest chips.
    var guestNames: [String: String] = [:]
    /// A notification opened its message while this form stayed up, so it says so.
    @Published var openedBehind = false
    /// Runs once the user agrees to discard (the Try again waiting on this form).
    var afterDiscard: (() -> Void)?
    private var enabledConnections: [NodeCalendarConnection] = []

    /// The operation's receipt moves on `receiptUpdates()`, which the core's `calendarChanged{receipts}` feeds
    /// (client-runtime B4d; it was read 15 times in its first three minutes). One read a minute stays as a safety net
    /// until it settles; after `unconfirmedAfterReads` of them an event still not confirmed says so.
    private static let followInterval: Duration = .seconds(60)
    private static let unconfirmedAfterReads = 3
    private static let unknownGrace: TimeInterval = 30

    init(
        draft: CalendarEventDraft, service: any CalendarServing, preferences: any CalendarPreferencesStore,
        links: any CalendarEventLinkStore, connections: [NodeCalendarConnection] = [], isAutomatic: Bool = false, clock: @escaping () -> Date = Date.init,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        self.draft = draft
        self.prefill = draft
        self.requested = draft
        self.isAutomatic = isAutomatic
        self.service = service
        self.preferences = preferences
        self.links = links
        self.clock = clock
        self.sleep = sleep
        apply(connections: connections)
    }

    // MARK: The form

    var isDirty: Bool { draft != prefill || hasTypedGuest }
    var chosenCalendar: NodeCalendarCollection? { chosenChoice?.collection }
    /// The draft's calendar among the form's, on its own connection.
    var chosenChoice: CalendarEventCalendarChoice? { calendars.first { $0.isChosen(by: draft) } }
    var meetingChoices: [CalendarMeetingChoice] { CalendarEventDraft.meetingChoices(for: chosenCalendar) }
    var hasZoomLink: Bool { PersonalMeetingLink.validated(zoomLink) != nil }
    /// What stands in the way of saving, or nil.
    var problem: CalendarEventDraftProblem? { draft.problem(zoomLink: zoomLink, calendars: chosenChoice.map { [$0.collection] } ?? []) }
    var canSave: Bool { isOpen && phase != .submitting && problem == nil }
    /// The line under the form: a failed save, else what is wrong with the draft. A missing
    /// title says nothing: the disabled Save says it.
    var message: String? {
        if case .failed(let message) = phase { return message }
        return problem.flatMap(CalendarEventCreateCopy.message)
    }

    /// Writable calendars of enabled connections, the default calendar, and the last meeting link
    /// when this calendar offers it. A failed read keeps what the week view already knew.
    /// Returns whether the calendars could be read.
    @discardableResult
    func load() async -> Bool {
        reloadPreferences()
        guard let connections = try? await service.connections() else { return false }
        await learnAccounts(of: connections)
        apply(connections: connections)
        return true
    }

    func reloadPreferences() {
        if !usesTypedZoomLink { zoomLink = preferences.load().zoomLink }
        applyDefaults()
    }

    /// "Add meeting link…": used by this event at once, and remembered when it is saved. False when
    /// it isn't a meeting link.
    @discardableResult
    func useZoomLink(_ typed: String) -> Bool {
        guard let valid = PersonalMeetingLink.validated(typed.trimmingCharacters(in: .whitespacesAndNewlines)) else { return false }
        zoomLink = valid.absoluteString
        usesTypedZoomLink = true
        draft.meeting = .zoom
        return true
    }

    /// Picks the calendar; a meeting link it doesn't offer falls back to none.
    func choose(_ choice: CalendarEventCalendarChoice) {
        guard let choice = calendars.first(where: { $0.id == choice.id }) else { return }
        draft.choose(calendar: choice.collection, connectionID: choice.connection.id)
    }

    /// Picks the first offered calendar of this ID (any account).
    func choose(calendarID: String) {
        guard let choice = calendars.first(where: { $0.collection.id == calendarID }) else { return }
        choose(choice)
    }

    /// The draft's calendar is the defaults' pick, not the user's or the prefill's.
    private var calendarFromDefaults = false

    /// Each connection's account, for the preferences' (account, calendar) keys.
    private var connectionAccounts: [String: String] = [:]

    private func learnAccounts(of connections: [NodeCalendarConnection]) async {
        guard let calendar = service as? any AccountCalendar else { return }
        for connection in connections where connectionAccounts[connection.id] == nil {
            connectionAccounts[connection.id] = await calendar.accountID(ofConnection: connection.id)
        }
    }

    private func apply(connections: [NodeCalendarConnection]) {
        if draft.isFromConversation {
            // A conversation's people never include the addresses these calendars invite from.
            let own = Set(connections.map { EmailAddress.normalized($0.attendeeAddress) })
            let isOther: (String) -> Bool = { !own.contains(EmailAddress.normalized($0)) }
            draft.guests = draft.guests.filter(isOther)
            prefill.guests = prefill.guests.filter(isOther)
        }
        let enabled = connections.filter(\.enabled)
        enabledConnections = enabled
        calendars = enabled.flatMap { connection in
            connection.calendars.filter(\.writable).map {
                CalendarEventCalendarChoice(connection: connection, collection: $0, accountID: connectionAccounts[connection.id] ?? "")
            }
        }
        applyDefaults()
    }

    /// Only an untouched form follows the defaults; they aren't the user's edits.
    private func applyDefaults() {
        guard !isDirty, !keepsDraft else { return }
        let saved = preferences.load()
        if draft.calendarID.isEmpty || chosenCalendar == nil || calendarFromDefaults,
           let chosen = CalendarDefaultCalendar.chooseCalendar(
               chosen: saved.defaultCalendarID, lastUsed: saved.lastCalendarID, connections: enabledConnections, accounts: connectionAccounts) {
            draft.calendarID = chosen.collection.id
            draft.connectionID = chosen.connection.id
            // Chosen again once the connections' accounts are known (the saved choice names its account).
            calendarFromDefaults = true
        } else if draft.connectionID == nil, let chosen = chosenChoice {
            // A prefill that named only the ID (Ask Mail's, a draft from before) takes the calendar it found.
            draft.connectionID = chosen.connection.id
        }
        // A meeting link starts chosen only for an event with people to meet, and only where it
        // was last used: Meet on that calendar.
        if !isAutomatic, draft.meeting == .none, !draft.guests.isEmpty {
            switch saved.lastMeeting {
            case .googleMeet where chosenChoice.map({ CalendarChoiceKey(stored: saved.lastCalendarID)?.names(calendarID: $0.collection.id, accountID: $0.accountID) ?? false }) ?? false:
                draft.meeting = .googleMeet
            case .zoom where PersonalMeetingLink.validated(saved.zoomLink) != nil: draft.meeting = .zoom
            default: break
            }
        }
        if !meetingChoices.contains(draft.meeting) { draft.meeting = .none }
        prefill = draft
    }

    /// Dirty: asks first. Otherwise, and while a save is on its way (it finishes anyway), closes.
    func cancel() {
        if phase != .submitting, isDirty {
            showDiscardConfirmation = true
        } else {
            isOpen = false
        }
    }

    /// ⌘⇧, asks, and the second press answers.
    func cancelByKey() {
        if showDiscardConfirmation { discard() } else { cancel() }
    }

    func discard() {
        showDiscardConfirmation = false
        isOpen = false
        // A send that never left: nothing to follow, and nothing to draw.
        if !mayHaveArrived, phase != .submitting, receipt == nil { dropSubmission() }
        let waiting = afterDiscard
        afterDiscard = nil
        waiting?()
    }

    /// "Keep Editing": whatever was waiting on the discard stays undone.
    func keepEditing() {
        showDiscardConfirmation = false
        afterDiscard = nil
    }

    private func dropSubmission() {
        forgetEffects()
        submission = nil
    }

    /// The create's effects leave the ledger: it was refused, never arrived, or its effects were recorded.
    private func forgetEffects() {
        guard let id = submission?.command.operationID else { return }
        effects?.drop(id)
    }

    /// ⌘↩ and Save: what is typed in the guest field becomes a chip, and is validated as one.
    func commitAndSave() {
        commitTypedGuests?()
        beginSave()
    }

    /// The save outlives the form: nothing here belongs to the popover's view.
    func beginSave() {
        guard canSave, saveTask == nil else { return }
        saveTask = Task { [self] in
            await save()
            saveTask = nil
        }
    }

    func save() async {
        guard canSave else { return }
        phase = .submitting
        showDiscardConfirmation = false
        ending = nil
        do {
            guard let current = try await currentSubmission() else { return }
            // The effects ledger keeps the account the create goes through (a Direct account's own calendar, or the
            // Node's), so a sweep after a relaunch reads its receipt there (P7-u2).
            if let calendar = service as? any AccountCalendar {
                accountID = await calendar.accountID(ofConnection: current.command.connectionID)
            }
            guard recordEffects() else { throw CocoaError(.fileWriteUnknown) }
            let result = try await service.submit(current.command)
            guard result.operationID == current.command.operationID else { throw NodeCalendarError.invalidResponse }
            admitted(result)
        } catch let error as NodeCalendarError where error == .deliveryUncertain || error == .unauthorized || error == .invalidResponse || error == .conflict {
            // Rejected authentication, an unreadable 2xx and a 409 can all follow admission.
            sendConflicted = error == .conflict
            await sendMayHaveArrived()
        } catch {
            failed(error)
        }
    }

    /// The same draft sends the same operation again. A draft changed after a failed send first
    /// asks whether that send arrived: only an operation the Node never saw can be replaced; one
    /// it has keeps the earlier details, and the toast says so. Never a second event.
    private func currentSubmission() async throws -> Submission? {
        if let submission {
            if submission.draft == draft { return submission }
            do {
                let known = try await service.receipts(operationIDs: [submission.command.operationID])
                if let result = known.first {
                    savedEarlierDetails = true
                    admitted(result)
                    return nil
                }
                // In neither list: the earlier send may still arrive (P7-n1 review). It goes again as the same
                // operation, never a second event; the toast says it was saved with the earlier details.
                savedEarlierDetails = true
                return submission
            } catch NodeCalendarError.unknownOperation {}
            dropSubmission()
        }
        let create = try draft.wireCreate(zoomLink: zoomLink, calendars: chosenChoice.map { [$0.collection] } ?? [])
        guard let connection = chosenChoice?.connection else {
            throw CalendarEventDraftProblem.noCalendar
        }
        let next = Submission(
            command: .create(operationID: UUID().uuidString, connectionID: connection.id, generation: connection.generation, create),
            draft: draft
        )
        submission = next
        return next
    }

    private func admitted(_ result: NodeCalendarReceipt) {
        mayHaveArrived = true
        if result.calendar == .failed, isOpen {
            // Refused at the door: the form is still here to fix it in.
            dropSubmission()
            mayHaveArrived = false
            receipt = nil
            phase = .failed(CalendarEventCreateCopy.failure(code: result.code))
            return
        }
        isOpen = false
        update(result)
        startFollowing()
    }

    /// The reply was lost: the event and its invitations may exist, so the form closes and the
    /// receipt is read. Ask Mail is waiting for an answer: one read gives it, and otherwise it
    /// hears "can't tell yet" while the receipt goes on being followed.
    private func sendMayHaveArrived() async {
        if isAutomatic, let id = submission?.command.operationID {
            do {
                if let result = try await service.receipts(operationIDs: [id]).first {
                    admitted(result)
                    return
                }
            } catch {}
            awaitsChatRetry = true
        }
        unknownGraceStart = clock()
        mayHaveArrived = true
        isOpen = false
        phase = .submitting
        recordEffects()
        startFollowing(readingFirst: !isAutomatic)
    }

    enum ChatRetryAnswer { case arrived, neverArrived, cantTell }

    /// Before Ask Mail starts anything new: what became of the send it was told about.
    func answerChatRetry() async -> ChatRetryAnswer {
        guard awaitsChatRetry, let id = submission?.command.operationID else { return .neverArrived }
        do {
            if let result = try await service.receipts(operationIDs: [id]).first { update(result) }
            guard let receipt else { return .cantTell }
            awaitsChatRetry = false
            return receipt.calendar == .failed ? .neverArrived : .arrived
        } catch NodeCalendarError.unknownOperation {
            if isWithinUnknownGrace { return .cantTell }
            awaitsChatRetry = false
            guard receipt == nil else { return .arrived }
            stopFollowing()
            dropSubmission()
            mayHaveArrived = false
            ending = nil
            return .neverArrived
        } catch {
            return .cantTell
        }
    }

    /// Ask Mail's retry was of this event, reworded: it stands as first sent.
    func noteEarlierDetails() { savedEarlierDetails = true }

    /// On confirmation, once: a refused create leaves no last-used choice and no email link.
    /// Through the effects ledger when there is one: whoever sees the confirmation first (this model, or the launch
    /// sweep after a relaunch) records the effects, and only once.
    private func rememberConfirmed(eventID: String) {
        guard !remembered, let submission else { return }
        remembered = true
        guard !isAutomatic else { return }
        let stores = CalendarRecordStores(preferences: preferences, links: links)
        if let effects {
            effects.confirmed(submission.command.operationID, eventID: eventID, stores: stores, now: clock())
        } else {
            CalendarCreateEffects.apply(effect(submission), eventID: eventID, stores: stores, now: clock())
        }
    }

    private func effect(_ submission: Submission) -> CalendarCreateEffect {
        CalendarCreateEffect(
            operationID: submission.command.operationID, accountID: accountID, draft: submission.draft,
            typedZoomLink: usesTypedZoomLink ? zoomLink : nil, addedAt: clock())
    }

    /// Before the send: what the create owes once confirmed, durable so a confirmation after a quit still records it.
    @discardableResult
    private func recordEffects() -> Bool {
        guard !isAutomatic, !remembered, let submission, let effects,
              effectsRecorded != submission.command.operationID else { return true }
        // Once per operation: a sweep may already have recorded and dropped it, and must not see it again.
        guard effects.add(effect(submission)) else { return false }
        effectsRecorded = submission.command.operationID
        return true
    }

    /// Nothing reached the Node (or it refused the request outright). Whatever may have arrived
    /// goes through `sendMayHaveArrived` instead.
    private func failed(_ error: Error) {
        let message = CalendarEventCreateCopy.message(error)
        // It never got there, so nothing is owed. A cancelled send may have.
        if !(error is CancellationError) { forgetEffects() }
        if error is CancellationError {
            // The authority is gone: this account's calendar isn't here to ask.
            mayHaveArrived = true
            if !isOpen {
                phase = .editing
                ending = .stopped
                return
            }
        }
        guard isOpen else {
            phase = .editing
            ending = .unreachable(message)
            return
        }
        phase = .failed(message)
    }

    // MARK: Following the receipt

    private func update(_ result: NodeCalendarReceipt) {
        receipt = result
        phase = .admitted(result)
        if result.calendar == .confirmed {
            if confirmedAt == nil { confirmedAt = clock() }
            rememberConfirmed(eventID: result.eventID)
        }
        if ending == .stillUnconfirmed, result.calendar != .uncertain, result.calendar != .pending, result.calendar != .inFlight { ending = nil }
        if Self.isSettled(result) {
            stopFollowing()
            if result.calendar == .failed { forgetEffects() }
        }
    }

    private static func isSettled(_ receipt: NodeCalendarReceipt) -> Bool {
        switch receipt.calendar {
        case .failed: return true
        case .confirmed: return receipt.delivery != .pending && receipt.delivery != .inFlight
        default: return false
        }
    }

    /// Whether anything is still on its way; a coordinator with none can go.
    var isFollowing: Bool { followTask != nil }

    private func stopFollowing() {
        followTask?.cancel()
        followTask = nil
        updatesTask?.cancel()
        updatesTask = nil
    }

    private func startFollowing(readingFirst: Bool = false) {
        stopFollowing()
        if let receipt, Self.isSettled(receipt) { return }
        guard let id = submission?.command.operationID else { return }
        let service = service
        updatesTask = Task { [weak self] in
            for await update in await service.receiptUpdates() where update.operationID == id {
                guard let self, !Task.isCancelled else { return }
                self.update(update)
            }
        }
        // Holds this model, and through its tracking the coordinator's work, until it settles.
        followTask = Task { [self] in
            if readingFirst, !(await read()) { return finishFollowing() }
            var reads = 0
            while !Task.isCancelled {
                do { try await sleep(Self.followInterval) } catch { return finishFollowing() }
                if Task.isCancelled { return }
                guard await read() else { return finishFollowing() }
                reads += 1
                if reads >= Self.unconfirmedAfterReads, receipt?.calendar != .confirmed, ending == nil { ending = .stillUnconfirmed }
            }
        }
    }

    private func finishFollowing() {
        guard !Task.isCancelled else { return }
        followTask = nil
        updatesTask?.cancel()
        updatesTask = nil
    }

    /// Just after a lost reply, "unknown" may only mean the Node hasn't got to it yet.
    private var isWithinUnknownGrace: Bool {
        guard receipt == nil, let unknownGraceStart else { return false }
        return clock().timeIntervalSince(unknownGraceStart) < Self.unknownGrace
    }

    /// Whether to keep reading.
    private func read() async -> Bool {
        guard let id = submission?.command.operationID else { return false }
        do {
            let snapshot = try await service.receiptSnapshot(operationIDs: [id])
            // A confirmed event can arrive in the same answer that gives up on
            // invitation delivery. Record its effects before ending the follow.
            if let result = snapshot.receipts.first { update(result) }
            if snapshot.abandoned.contains(id) {
                if receipt?.calendar != .confirmed { forgetEffects() }
                ending = .abandoned
                return false
            }
            guard let result = snapshot.receipts.first else { return true }
            return !Self.isSettled(result)
        } catch NodeCalendarError.unknownOperation {
            if isWithinUnknownGrace { return true }
            forgetEffects()
            if receipt == nil {
                // Never admitted: nothing was created, and the same operation can go again.
                mayHaveArrived = false
                phase = .editing
                ending = .unreachable(CalendarEventCreateCopy.message(sendConflicted ? NodeCalendarError.conflict : .unavailable))
            } else {
                // Pruned after it finished. Quiet, and never sent again.
                ending = .forgotten
            }
            return false
        } catch NodeCalendarError.unauthorized {
            ending = .unauthorized
            return false
        } catch NodeCalendarError.deliveryUncertain {
            // The core gave it up (P7-u1): final. Nothing is owed unless it was confirmed (already recorded then).
            if receipt?.calendar != .confirmed { forgetEffects() }
            ending = .abandoned
            return false
        } catch let error as NodeCalendarError where error == .unsupported || error == .invalidResponse {
            // Asking again won't change this answer; Check again is there when it might.
            ending = .stillUnconfirmed
            return false
        } catch is CancellationError {
            // A cancelled read is only the end when the authority went, not this task.
            if !Task.isCancelled { ending = .stopped }
            return false
        } catch {
            return true
        }
    }

    /// Reads the same operation again; nothing is sent.
    func checkAgain() async {
        guard submission != nil, mayHaveArrived || receipt != nil else { return }
        ending = nil
        dismissedToast = nil
        stopFollowing()
        if await read() { startFollowing() }
    }

    /// Back to the form with the draft: to resend a send that never arrived, or, after
    /// `calendar = failed`, to fix what was refused and save under a new operation.
    func tryAgain() {
        stopFollowing()
        dismissedToast = nil
        if let receipt, receipt.calendar == .failed {
            phase = .failed(CalendarEventCreateCopy.failure(code: receipt.code))
            dropSubmission()
            self.receipt = nil
            mayHaveArrived = false
        } else if case .unreachable(let message) = ending {
            phase = .failed(message)
        } else {
            phase = .editing
        }
        ending = nil
        isOpen = true
        keepsDraft = true
        if sendConflicted {
            sendConflicted = false
            dropSubmission()
            Task { await load() }
        } else if calendars.isEmpty {
            // After a relaunch it has no calendars yet, and can't save until it does.
            Task { await load() }
        }
    }

    // MARK: What the window shows

    var hasOperation: Bool { submission != nil }
    var operationID: String? { submission?.command.operationID }

    /// The dashed block while the event isn't known to be there. Failed creates have none.
    var pendingCreate: CalendarPendingCreate? {
        guard !isOpen, mayHaveArrived, ending != .forgotten, ending != .stopped, ending != .unauthorized, ending != .abandoned,
              let saved = savedCreate else { return nil }
        let state = receipt?.calendar ?? .pending
        guard state != .failed else { return nil }
        // A confirmed event reaches the week by the next refresh or two.
        if let confirmedAt, clock().timeIntervalSince(confirmedAt) > 120 { return nil }
        var pending = saved
        pending.state = state
        return pending
    }

    /// The saved event, whatever its state: what the toast's Open goes to.
    var savedCreate: CalendarPendingCreate? {
        guard let submission else { return nil }
        let saved = submission.draft
        return CalendarPendingCreate(
            operationID: submission.command.operationID, eventID: receipt?.eventID ?? "",
            slot: CalendarSlot(start: saved.start, end: saved.end, isAllDay: saved.isAllDay),
            title: saved.title.trimmingCharacters(in: .whitespacesAndNewlines), calendarID: saved.calendarID, state: receipt?.calendar ?? .pending,
            connectionID: submission.command.connectionID
        )
    }

    /// The toast for where the operation stands, per the plan's "Saving and status".
    var toast: CalendarCreateToast? {
        let toast = currentToast
        return toast == dismissedToast ? nil : toast
    }

    func dismissToast() {
        dismissedToast = currentToast
        // Ask Mail's refused event has no form to go back to: nothing is left of it.
        if isAutomatic, receipt?.calendar == .failed || { if case .unreachable = ending { true } else { false } }() {
            stopFollowing()
            dropSubmission()
        }
    }

    private var guestsSummary: String? {
        guard let guests = submission?.command.create?.guests, !guests.isEmpty else { return nil }
        let shown = guests.prefix(3).joined(separator: ", ")
        return guests.count > 3 ? "\(shown) and \(guests.count - 3) more" : shown
    }

    private var currentToast: CalendarCreateToast? {
        switch ending {
        case .unreachable(let message):
            return CalendarCreateToast(title: "Event not saved", detail: message, action: isAutomatic ? nil : .tryAgain, isSticky: true)
        case .forgotten, .stopped:
            return nil
        case .unauthorized:
            return CalendarCreateToast(title: "Calendar authorization expired. Reconnect in Settings.", isSticky: true)
        case .stillUnconfirmed where receipt?.calendar != .confirmed:
            return CalendarCreateToast(title: "Couldn't confirm the event yet", action: .checkAgain, isSticky: true)
        case .abandoned where receipt?.calendar == .confirmed:
            return CalendarCreateToast(title: "Event created. Invitations may not have been sent.", detail: guestsSummary, action: .open, isSticky: true)
        case .abandoned:
            return CalendarCreateToast(title: "Couldn't confirm the event", detail: CalendarEventCreateCopy.abandoned, isSticky: true)
        case .stillUnconfirmed, nil:
            break
        }
        // Saving, and a plain success, say nothing: the week draws the event dashed until it's there. A toast is
        // for what needs the user or tells them something they didn't ask for.
        guard !isOpen, let receipt else { return nil }
        switch receipt.calendar {
        case .failed:
            return CalendarCreateToast(
                title: "Event not created", detail: CalendarEventCreateCopy.failure(code: receipt.code), action: isAutomatic ? nil : .tryAgain, isSticky: true
            )
        case .uncertain:
            return CalendarCreateToast(title: "Couldn't confirm the event yet", action: .checkAgain, isSticky: true)
        case .confirmed:
            return confirmedToast(receipt)
        case .pending, .inFlight, .notNeeded:
            return nil
        }
    }

    private func confirmedToast(_ receipt: NodeCalendarReceipt) -> CalendarCreateToast? {
        if savedEarlierDetails, ![NodeCalendarStepState.failed, .uncertain].contains(receipt.delivery) {
            return CalendarCreateToast(title: "Created with your earlier details", action: .open)
        }
        switch receipt.delivery {
        case .failed where receipt.code == "recipient_limit":
            return CalendarCreateToast(title: "Event created. Invitations weren't sent: too many guests for your plan.", detail: guestsSummary, action: .open, isSticky: true)
        case .failed:
            return CalendarCreateToast(title: "Event created. Invitations couldn't be sent.", detail: guestsSummary, action: .open, isSticky: true)
        case .uncertain:
            return CalendarCreateToast(title: "Event created. Invitations may not have been sent.", detail: guestsSummary, action: .checkAgain, isSticky: true)
        case .pending, .inFlight:
            return CalendarCreateToast(title: "Event created · sending invitations", action: .open)
        case .confirmed, .notNeeded:
            switch receipt.code {
            case "meet_unavailable": return CalendarCreateToast(title: "Event created without Google Meet.", action: .open)
            case "invitation_already_sent": return CalendarCreateToast(title: "Event created. Invitations had already gone out, so none were sent again.", action: .open)
            case "invitation_past_event": return CalendarCreateToast(title: "Event created. It has already ended, so no invitations went out.", action: .open)
            default: return nil
            }
        }
    }
}

/// The form's and the toasts' wording.
enum CalendarEventCreateCopy {
    static let noWritableCalendar = "No calendar you can add events to. Connect one in Settings › Calendars."
    /// Ask Mail's send may have arrived, and it can't be told yet.
    static let automaticUncertain = "Couldn't confirm this event yet. It may already be on your calendar, so check before adding it again."
    static let calendarsUnknown = "Couldn't check your calendars. Try again when you're back online."
    /// The core stopped checking a create (P7-u1): final, and it may have arrived.
    static let abandoned = "Plainpost stopped checking. It may already be on your calendar, so check before adding it again."

    static func message(_ problem: CalendarEventDraftProblem) -> String? {
        switch problem {
        case .missingTitle: nil
        case .tooLong("notes"): "Notes can be up to \(CalendarEventDraft.maximumNotes.formatted()) characters."
        case .tooLong("location"): "The location can be up to \(CalendarEventDraft.maximumLocation.formatted()) characters."
        case .tooLong: "The title is too long."
        case .invalidCharacters("location"): "The location has to be one line of plain text."
        case .invalidCharacters("notes"): "The notes contain an invisible character that can't be saved. Remove it and try again."
        case .invalidCharacters: "The title has to be one line of plain text."
        case .endBeforeStart: "The event has to end after it starts."
        case .dateOutOfRange: "Choose a date between 1970 and 2100, for an event of a year or less."
        case .tooManyGuests: "Up to \(CalendarEventDraft.maximumGuests) guests."
        case .invalidGuest(let address): "\(address) isn't a valid email address."
        case .noCalendar: "Choose a calendar."
        case .meetUnavailable: "This calendar doesn't offer Google Meet."
        case .noZoomLink: "Add your meeting link in Settings › Calendars."
        case .invalidTimeZone: "Choose a valid time zone."
        }
    }

    /// Why a send didn't reach the point of admission.
    static func message(_ error: Error) -> String {
        if let problem = error as? CalendarEventDraftProblem { return message(problem) ?? "Add a title." }
        switch error as? NodeCalendarError {
        case .unsupported, .invalidResponse: return "Update Plainpost Sync to create events."
        case .unauthorized: return "Calendar authorization expired. Reconnect in Settings."
        case .conflict: return "This calendar changed. Try again."
        default: return "Couldn't reach Plainpost Sync. Try again."
        }
    }

    /// Why the Node refused a create, with `calendar = failed`.
    static func failure(code: String) -> String {
        switch code {
        case "identity_required": "Choose the address you send invitations from in Settings › Calendars."
        case "meet_unavailable": "This calendar doesn't offer Google Meet."
        case "too_many_guests": "That's more guests than your plan allows. Remove some and try again."
        case "guest_address_unsupported": "This calendar can't invite an address with non-English characters. Remove it and try again."
        case "invitation_limit": "You've sent as many invitations as a day allows. Try again tomorrow."
        default: "The calendar didn't accept this event."
        }
    }
}

/// The creates of one Sync Node account: the open form and every operation still being followed.
/// Shared by the windows of an account and kept alive by what it follows, so a toast still
/// arrives after the popover or the window has gone.
@MainActor
final class CalendarCreateCoordinator: ObservableObject {
    /// "No calendar you can add events to…", until the next attempt.
    @Published private(set) var notice: String?
    /// The event the toast's Open asked for; the week takes it.
    @Published var openRequest: CalendarPendingCreate?
    @Published private(set) var models: [CalendarEventCreateModel] = []

    private(set) var stores: CalendarRecordStores
    /// The week that opened the form. Only that window shows its popover.
    @Published private(set) var formOwner: ObjectIdentifier?
    /// Try again: Calendar should show this week, with the form on it.
    @Published var formWeekRequest: Date?
    /// What confirmed creates owe the app (decision 12); nil without the device's files (previews, tests).
    let effects: CalendarCreateEffects?
    private let service: any CalendarServing
    private var effectsTask: Task<Void, Never>?
    private let clock: () -> Date
    private let sleep: @Sendable (Duration) async throws -> Void
    private var subscriptions: [ObjectIdentifier: AnyCancellable] = [:]
    private var remoteChanges: AnyCancellable?
    /// Ask Mail's sends, one at a time; each ends with what to tell the chat, or nil.
    private var automaticSends: [(draft: CalendarEventDraft, task: Task<String?, Never>)] = []
    private static let maximumKept = 16
    /// Adds that found the same event already on its way and are waiting for its answer.
    private(set) var sharedAutomaticAdds = 0

    /// Each authority's coordinator: held while something is on its way, else only as long as a window holds it.
    private struct Kept {
        weak var coordinator: CalendarCreateCoordinator?
        var held: CalendarCreateCoordinator?
    }
    private static var shared: [ObjectIdentifier: Kept] = [:]

    /// One per authority, held here until nothing is on its way, so that closing the window loses
    /// nothing and a reopened one gets the same creates. `stores` nil keeps what it has.
    ///
    /// An idle one is let go but found again while a window still has it: dropped outright, it was
    /// replaced whenever another authority's window asked in between, and two windows of one
    /// calendar went on with different coordinators. A coordinator holds its authority, so the key
    /// isn't another's while it lives.
    static func shared(
        authority: any AccountCalendar, stores: CalendarRecordStores?, files: CalendarDeviceFiles? = nil
    ) -> CalendarCreateCoordinator {
        let key = ObjectIdentifier(authority)
        for (other, kept) in shared where other != key {
            guard let coordinator = kept.coordinator else { shared[other] = nil; continue }
            shared[other]?.held = coordinator.isIdle ? nil : coordinator
        }
        if let existing = shared[key]?.coordinator {
            if let stores { existing.use(stores) }
            shared[key]?.held = existing
            return existing
        }
        let coordinator = CalendarCreateCoordinator(service: authority, stores: stores ?? .transient, files: files)
        shared[key] = Kept(coordinator: coordinator, held: coordinator)
        return coordinator
    }

    /// With the device's `files`, the coordinator of an account's calendar first hands what the app kept before the
    /// switch to the core (`CalendarSwitchImport`), then settles the effects ledger (the launch sweep), and again on
    /// each `calendarChanged{receipts}`.
    init(
        service: any CalendarServing, stores: CalendarRecordStores, files: CalendarDeviceFiles? = nil, clock: @escaping () -> Date = Date.init,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        self.service = service
        self.stores = stores
        effects = files.map(CalendarCreateEffects.shared)
        self.clock = clock
        self.sleep = sleep
        observeRemoteChanges()
        if let files, let calendar = service as? any AccountCalendar {
            settleEffects(calendar, appDataRoot: files.root.deletingLastPathComponent())
        }
    }

    deinit { effectsTask?.cancel() }

    /// The switch's import, the launch sweep, and a sweep on every receipts change.
    private func settleEffects(_ calendar: any AccountCalendar, appDataRoot: URL) {
        effectsTask = Task { [weak self] in
            guard let effects = self?.effects else { return }
            _ = await CalendarSwitchImport.run(appDataRoot: appDataRoot, calendar: calendar, effects: effects)
            guard let stores = self?.stores, let now = self?.clock() else { return }
            await effects.sweep(calendar, stores: stores, now: now)
            for await change in await calendar.calendarChanges() where change.scope == .receipts {
                guard let self, !effects.pending.isEmpty else { continue }
                await effects.sweep(calendar, stores: self.stores, now: self.clock())
            }
        }
    }

    /// A replaced runtime brings its own store; the creates carry on.
    private func use(_ next: CalendarRecordStores) {
        guard next.identity != stores.identity else { return }
        stores = next
        observeRemoteChanges()
    }

    private func observeRemoteChanges() {
        remoteChanges = stores.remoteChanges.receive(on: DispatchQueue.main).sink { [weak self] in
            MainActor.assumeIsolated { self?.form?.reloadPreferences() }
        }
    }

    /// Nothing open and nothing on its way.
    var isIdle: Bool { form == nil && !models.contains { $0.isFollowing } }

    /// The open form.
    var form: CalendarEventCreateModel? { models.first { $0.isOpen && !$0.isAutomatic } }

    /// Every create the week should draw.
    var pendingCreates: [CalendarPendingCreate] { models.compactMap(\.pendingCreate) }

    /// The newest create with something to say, and the model it belongs to.
    var toast: (toast: CalendarCreateToast, model: CalendarEventCreateModel)? {
        for model in models.reversed() {
            if let toast = model.toast { return (toast, model) }
        }
        return nil
    }

    /// Opens the form on `draft`. No writable calendar: says so instead. A form already open
    /// stays when it has changes, and gives way when it hasn't.
    @discardableResult
    func begin(draft: CalendarEventDraft, connections: [NodeCalendarConnection], owner: ObjectIdentifier? = nil, guestNames: [String: String] = [:]) -> CalendarEventCreateModel? {
        notice = nil
        formOwner = owner
        if let form {
            if form.isDirty { return form }
            form.discard()
        }
        let model = CalendarEventCreateModel(
            draft: draft, service: service, preferences: stores.preferences, links: stores.links,
            connections: connections, clock: clock, sleep: sleep
        )
        model.guestNames = guestNames
        guard !model.calendars.isEmpty || connections.isEmpty else {
            notice = CalendarEventCreateCopy.noWritableCalendar
            return nil
        }
        track(model)
        Task { [weak self, weak model] in
            let known = await model?.load() ?? false
            guard let self, let model, model.calendars.isEmpty else { return }
            // No answer isn't the answer "none".
            self.notice = known ? CalendarEventCreateCopy.noWritableCalendar : CalendarEventCreateCopy.calendarsUnknown
            model.discard()
        }
        return model
    }

    func dismissNotice() { notice = nil }

    /// Creates an event with no form, returning once it is admitted; from then on it is followed
    /// like any other. Throws what to tell the user. Sends go one at a time, and the same event
    /// asked for meanwhile shares the first one's answer.
    func add(_ draft: CalendarEventDraft, connections: [NodeCalendarConnection]) async throws {
        let message: String?
        if let running = automaticSends.first(where: { $0.draft == draft }) {
            sharedAutomaticAdds += 1
            message = await running.task.value
        } else {
            let previous = automaticSends.last?.task
            let task = Task<String?, Never> { [self] in
                _ = await previous?.value
                return await sendAutomatic(draft, connections: connections)
            }
            automaticSends.append((draft, task))
            message = await task.value
            automaticSends.removeAll { $0.task == task }
        }
        if let message { throw AskMailCalendarError.plainpostCalendar(message) }
    }

    private func sendAutomatic(_ draft: CalendarEventDraft, connections: [NodeCalendarConnection]) async -> String? {
        // A send the chat was told about first: a retry, however reworded, never makes a second
        // event. The same time is the same event; anything else waits only for the answer.
        for earlier in models where earlier.isAutomatic && earlier.awaitsChatRetry {
            switch await earlier.answerChatRetry() {
            case .cantTell:
                return CalendarEventCreateCopy.automaticUncertain
            case .arrived where earlier.requested.start == draft.start && earlier.requested.end == draft.end:
                if earlier.requested != draft { earlier.noteEarlierDetails() }
                return nil
            case .arrived, .neverArrived:
                break
            }
        }
        let model: CalendarEventCreateModel
        if let waiting = models.first(where: { $0.isAutomatic && $0.isOpen && $0.requested == draft }) {
            model = waiting
        } else {
            model = CalendarEventCreateModel(
                draft: draft, service: service, preferences: stores.preferences, links: stores.links,
                connections: connections, isAutomatic: true, clock: clock, sleep: sleep
            )
            track(model)
        }
        if let problem = model.problem {
            model.discard()
            return CalendarEventCreateCopy.message(problem) ?? CalendarEventCreateCopy.noWritableCalendar
        }
        await model.save()
        if model.awaitsChatRetry { return CalendarEventCreateCopy.automaticUncertain }
        guard case .failed(let message) = model.phase else { return nil }
        if !model.hasOperation { model.discard() }
        return message
    }

    /// An event that was deleted takes its link back to the email with it, on every device. A
    /// cancelled occurrence of a series doesn't: the series stands.
    func forgetLinks(ofCancelled events: [NodeCalendarEvent]) {
        for event in events where event.cancelled && !event.recurring && stores.links.link(eventID: event.id) != nil {
            stores.links.delete(eventID: event.id)
        }
    }

    func perform(_ action: CalendarCreateToast.Action, on model: CalendarEventCreateModel) {
        switch action {
        case .checkAgain:
            Task { await model.checkAgain() }
        case .tryAgain:
            // Ask Mail's own events have no form: the chat asks again.
            guard !model.isAutomatic else { return }
            let reopen: () -> Void = { [weak self, weak model] in
                guard let self, let model else { return }
                self.formOwner = nil
                model.tryAgain()
                self.formWeekRequest = model.draft.start
            }
            // A form being typed in is never thrown away unasked.
            if let form, form !== model {
                if form.isDirty {
                    form.afterDiscard = reopen
                    form.showDiscardConfirmation = true
                    return
                }
                form.discard()
            }
            reopen()
        case .open:
            openRequest = model.savedCreate
            model.dismissToast()
        }
    }

    /// The week of `owner` takes an unowned form (one reopened by Try again).
    func claimForm(owner: ObjectIdentifier) {
        if formOwner == nil { formOwner = owner }
    }


    private func track(_ model: CalendarEventCreateModel) {
        models.removeAll { (!$0.isOpen || $0.isAutomatic) && !$0.hasOperation }
        if models.count >= Self.maximumKept {
            models.removeAll { !$0.isOpen && $0.toast == nil && $0.pendingCreate == nil }
        }
        models.append(model)
        model.effects = effects
        model.accountID = (service as? any AccountCalendar)?.accountID ?? ""
        subscriptions = subscriptions.filter { id in models.contains { ObjectIdentifier($0) == id.key } }
        subscriptions[ObjectIdentifier(model)] = model.statusChanges.sink { [weak self] _ in
            self?.objectWillChange.send()
        }
    }
}

private struct CalendarRecordStoresKey: EnvironmentKey {
    static let defaultValue: CalendarRecordStores? = nil
}
extension EnvironmentValues {
    /// The synced calendar records, for Settings › Calendars.
    var plainpostCalendarRecordStores: CalendarRecordStores? {
        get { self[CalendarRecordStoresKey.self] }
        set { self[CalendarRecordStoresKey.self] = newValue }
    }
}
