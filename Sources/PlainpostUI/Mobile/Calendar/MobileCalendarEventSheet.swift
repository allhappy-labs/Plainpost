#if os(iOS)
import PlainpostNodeTransport
import SwiftUI

/// An event's details: the Mac popover's content, in a sheet that opens as tall as they are (up to full height).
struct MobileCalendarEventSheet: View {
    @ObservedObject var model: CalendarWeekViewModel
    let event: NodeCalendarEvent
    let openMessage: (String) -> Void
    @State private var contentHeight: CGFloat = 0
    @State private var chromeHeight: CGFloat = 0
    @State private var detent: PresentationDetent = .medium

    var body: some View {
        let look = CalendarEventLook(event: event, model: model)
        let fit = Self.fit(content: contentHeight, chrome: chromeHeight)
        PlainpostSheet(
            "", closeIdentifier: "calendar.event.close", detents: [fit, .large], detentSelection: $detent,
            onClose: { model.selectedEventID = nil }
        ) {
            ScrollView {
                CalendarEventPopover(
                    event: event, calendarName: look.calendarName, calendar: model.calendar, tint: look.tint, account: look.account,
                    openThread: { _, messageID in
                        guard !messageID.isEmpty else { return }
                        openMessage(messageID)
                    },
                    edit: { model.edit(event) },
                    responses: model.responses(for: event),
                    answering: model.answering(event),
                    openEmail: model.linkedMessageID(for: event).map { id in { openMessage(id) } },
                    width: nil
                )
                .onGeometryChange(for: CGFloat.self, of: \.size.height) { contentHeight = $0 }
            }
            .scrollBounceBehavior(.basedOnSize)
            // The bar above; the floating sheet's foot is clear of the home indicator already.
            .onGeometryChange(for: CGFloat.self, of: \.safeAreaInsets.top) { chromeHeight = $0 }
        }
        // Opaque: the day's blocks under a glass sheet read through the details.
        .presentationBackground(PlainpostTokens.Palette.windowBackground)
        // The fit follows the details (More on the notes, a response coming in) unless the sheet was pulled up.
        .onChange(of: fit) { _, next in if detent != .large { detent = next } }
        .accessibilityIdentifier("calendar.event.sheet")
    }

    /// The details' own height with the bar above them; half height until they are measured.
    static func fit(content: CGFloat, chrome: CGFloat) -> PresentationDetent {
        content > 0 ? .height((content + chrome).rounded(.up)) : .medium
    }
}

/// Closes as soon as editing ends, whichever way it ended.
struct MobileCalendarEditorSheet: View {
    @ObservedObject var editor: CalendarEventEditorViewModel
    let closed: () -> Void

    var body: some View {
        CalendarEventEditorView(model: editor)
            .padding(.top, PlainpostTokens.Spacing.s)
            .onChange(of: editor.isEditing) { _, editing in if !editing { closed() } }
    }
}
#endif
