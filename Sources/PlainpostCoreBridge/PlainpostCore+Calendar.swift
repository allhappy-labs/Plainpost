import Foundation
import PlainpostProtocolTypes

/// The calendar's requests (phase 7 plan, decisions 3–5; P7-b1). `CoreCalendarService` (PlainpostAccountRuntime) is
/// the apps' calendar; it doesn't link this bridge (A8), so the host hands it these two as its transport:
///
///     CoreCalendarTransport(call: { try core.calendarCall($0) }, submit: { try await core.calendarSubmit($0) })
///
/// Both answer the core's response envelope as it came, so a refusal keeps `error.calendarProblem` (node-calendar-v1's
/// category and code) and `error.calendarBusy`, which `CoreError.failed` would drop. The calls (`CalendarAccess`,
/// `CalendarConnections`, `CalendarWindow`, `CalendarEvent`, `CalendarInvitations`, `CalendarReceipts`) are bounded
/// local reads of either role; the submits (`CalendarCapabilities`, `CalendarRefresh`, `CalendarConfigure`,
/// `CalendarDisconnect`, `CalendarCommand`, `CalendarFollowOperation`) are the writer's (the Mac app sends them over
/// the service's core-submit XPC instead). The core's `CalendarChanged` events come on `events`, and the host
/// forwards them to `CoreCalendarService.coreEvent(_:)`.
extension PlainpostCore {
    /// A calendar call, answered synchronously: the core's response envelope.
    public nonisolated func calendarCall(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.ResponseEnvelope {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try Self.envelope(of: callRaw(envelope))
    }

    /// A calendar submit: the CallResult's response envelope. Cancelling the task asks the core to stop it.
    public func calendarSubmit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        return try await submitRaw(envelope)
    }

    /// What the core's node-calendar-v1 codec (`core/calendar/wire`, the Node's and the core's one codec) makes of
    /// `wire` as a fixture `family` (protocol-v1.json's `family` names): accepted, and the SHA-256 of the canonical
    /// bytes. `DebugCalendarWireCheck`, debugHooks only: the Swift reader of node-calendar-v1 runs through it
    /// (decision 3), so Swift keeps no calendar codec of its own.
    public nonisolated func debugCalendarWireCheck(family: String, wire: String) throws -> CoreAPIV1.DebugCalendarWireCheckResult {
        let result = try call(.debugCalendarWireCheck(.init(family: family, wire: wire)))
        guard case .debugCalendarWireCheckResult(let answer) = result else { throw Self.unexpected(result) }
        return answer
    }

    static func envelope(of raw: Data) throws -> CoreAPIV1.ResponseEnvelope {
        do {
            return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw CoreError.undecodable(String(describing: error))
        }
    }
}
