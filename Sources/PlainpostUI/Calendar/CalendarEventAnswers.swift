import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport

/// Accept, Maybe and Decline for an event its provider lets the user answer as its own attendee, when there is no
/// invitation email here to answer it from: a Google invitation Google put in the calendar, its email never opened
/// on this device (an opened one answers through its card, `ThreadInvitationViewModel`). Google delivers the answer;
/// the core writes it to the event (`ResponseService.providerAttendee`). One model for every event of the calendar.
@MainActor
final class CalendarEventAnswers: ObservableObject {
    struct State: Equatable {
        /// The answer just given; nil until one is.
        var answer: NodeCalendarParticipation?
        var isSubmitting = false
        var message: String?
    }

    /// What answering an event needs: this model, and the event's connection (its generation goes in the command).
    struct Target {
        let model: CalendarEventAnswers
        let connection: NodeCalendarConnection
    }

    @Published private(set) var states: [String: State] = [:]
    private let service: any CalendarServing
    private let answered: @MainActor () async -> Void

    /// `answered` runs once the core took an answer (the calendar reloads).
    init(service: any CalendarServing, answered: @escaping @MainActor () async -> Void = {}) {
        self.service = service
        self.answered = answered
    }

    static let answers: [NodeCalendarParticipation] = [.accepted, .tentative, .declined]

    /// Whether an event is answered from its details: someone else's Google event whose attendee the user is
    /// (Google's `self`, `canRespond`), with no invitation email linked to answer it instead. Only Google answers
    /// for its attendee; a CalDAV event answers through its invitation email.
    nonisolated static func offers(_ event: NodeCalendarEvent, connection: NodeCalendarConnection?) -> Bool {
        guard let connection, connection.kind == .google, connection.enabled, connection.id == event.connectionID else { return false }
        let attendee = event.attendeeAddress.trimmingCharacters(in: .whitespaces).lowercased()
        return event.canRespond && event.messageID.isEmpty && !event.cancelled && !event.revision.isEmpty && !attendee.isEmpty
            && attendee != event.organizer.trimmingCharacters(in: .whitespaces).lowercased()
    }

    func state(_ event: NodeCalendarEvent) -> State { states[event.id] ?? State() }

    /// The answer showing: the one just given, else the event's own.
    func selected(_ event: NodeCalendarEvent) -> NodeCalendarParticipation? {
        if let answer = states[event.id]?.answer { return answer }
        return Self.answers.contains(event.response) ? event.response : nil
    }

    /// The response the details say: the answer just given over the event's own (the calendar catches up when
    /// Google's copy syncs back).
    func shownResponse(_ event: NodeCalendarEvent) -> NodeCalendarParticipation { states[event.id]?.answer ?? event.response }

    /// Whether a button takes a tap: not while an answer is on its way. The selected one stays enabled (filled, not
    /// greyed); answering it again does nothing.
    func canAnswer(_ event: NodeCalendarEvent, _ response: NodeCalendarParticipation) -> Bool {
        !state(event).isSubmitting
    }

    func respond(_ event: NodeCalendarEvent, connection: NodeCalendarConnection, response: NodeCalendarParticipation) async {
        guard Self.offers(event, connection: connection), Self.answers.contains(response), canAnswer(event, response),
              selected(event) != response else { return }
        let before = states[event.id]?.answer
        states[event.id] = State(answer: response, isSubmitting: true)
        let command = NodeCalendarCommand(
            operationID: UUID().uuidString, connectionID: connection.id, generation: connection.generation,
            eventID: event.id, invitationID: "", revision: event.revision, scope: .occurrence, response: response)
        do {
            let receipt = try await service.submit(command)
            guard receipt.calendar != .failed, receipt.operationID == command.operationID || receipt.eventID == event.id else {
                throw NodeCalendarError.invalidResponse
            }
            states[event.id] = State(answer: response)
            await answered()
        } catch {
            states[event.id] = State(answer: before, message: "Your answer couldn’t be sent. Try again.")
        }
    }
}
