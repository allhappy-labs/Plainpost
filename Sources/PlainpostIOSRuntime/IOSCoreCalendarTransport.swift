import Foundation
import PlainpostAccountRuntime
import PlainpostCoreBridge
import PlainpostProtocolTypes

extension IOSCoreMailEngine {
    /// The iPhone calendar's way to its in-process writer core (P7-u1; phase 7 decision 5): calls and submits both go
    /// to the core the engine runs, found per request, so a calendar built before the core opened works once it has.
    public static func calendarTransport() -> CoreCalendarTransport {
        CoreCalendarTransport(
            call: { request in
                guard let core = current?.core else { throw PlainpostCore.CoreError.closed }
                return try core.calendarCall(request)
            },
            submit: { request in
                guard let core = current?.core else { throw PlainpostCore.CoreError.closed }
                return try await core.calendarSubmit(request)
            })
    }
}
