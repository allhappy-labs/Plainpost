#if os(iOS)
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// Over the whole shell: the event form, wherever it was opened from, and the creates' toasts (in the window's slot).
/// It observes the calendar so that the shell doesn't: mail never redraws for it.
struct MobileCalendarCreatesHost: View {
    @ObservedObject var access: MobileCalendarAccess
    let suggestions: RecipientSuggestionProvider
    /// The window's toasts, where the creates' toasts go.
    let toasts: MailToastFeed
    let showCalendar: () -> Void

    var body: some View {
        if let authority = access.authority {
            MobileCalendarCreatesContent(
                coordinator: access.coordinator(for: authority), suggestions: suggestions, toasts: toasts, showCalendar: showCalendar
            )
                .id(ObjectIdentifier(authority))
        }
    }
}

private struct MobileCalendarCreatesContent: View {
    @ObservedObject var coordinator: CalendarCreateCoordinator
    let suggestions: RecipientSuggestionProvider
    let toasts: MailToastFeed
    let showCalendar: () -> Void

    var body: some View {
        CalendarCreateToastHost(
            coordinator: coordinator, toasts: toasts, formChanged: { _ in }, noticeChanged: { _ in }, showCalendar: showCalendar
        )
            .sheet(item: Binding(
                get: { coordinator.form },
                set: { value in if value == nil { coordinator.form?.cancel() } }
            )) { form in
                CalendarEventForm(model: form, suggestions: suggestions)
            }
    }
}

extension MobileCalendarAccess {
    /// New Event: the form with `draft`, or the route that is in the way. Calendars not known to be
    /// there are read first.
    func beginEvent(_ start: () -> ConversationEventPrefill.Start) async -> CalendarAccessRoute {
        if route != .ready { await refresh() }
        guard route == .ready, let authority else { return route }
        let start = start()
        coordinator(for: authority).begin(draft: start.draft, connections: connections ?? [], guestNames: start.guestNames)
        return .ready
    }
}
#endif
