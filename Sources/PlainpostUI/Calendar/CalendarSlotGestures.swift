#if os(macOS)
import AppKit
import Foundation
import PlainpostCalendarPresentation
import SwiftUI

/// The week grid's geometry: points to slots and slots to frames. Pure, so the gestures can be
/// checked without a window. `x` counts from the grid's leading edge, gutter included.
struct CalendarGridGeometry {
    let gutter: CGFloat
    let columnWidth: CGFloat
    let hourHeight: CGFloat
    let days: [Date]
    let calendar: Calendar

    /// The day under `x`, clamped to the week.
    func dayIndex(atX x: CGFloat) -> Int {
        min(max(Int(((x - gutter) / columnWidth).rounded(.down)), 0), max(days.count - 1, 0))
    }

    private func minute(atY y: CGFloat) -> Double { Double(y / hourHeight * 60) }

    /// A click in the timed grid. Nil in the hour labels.
    func click(at point: CGPoint) -> CalendarSlot? {
        guard point.x >= gutter, !days.isEmpty else { return nil }
        return .click(at: minute(atY: point.y), day: days[dayIndex(atX: point.x)], calendar: calendar)
    }

    /// A drag in the timed grid stays in the day it started on, as a week calendar's does.
    func drag(from start: CGPoint, to end: CGPoint) -> CalendarSlot? {
        guard start.x >= gutter, !days.isEmpty else { return nil }
        let day = days[dayIndex(atX: start.x)]
        return .drag(from: (day, minute(atY: start.y)), to: (day, minute(atY: end.y)), calendar: calendar)
    }

    /// A click or drag in the all-day row.
    func allDay(fromX start: CGFloat, toX end: CGFloat) -> CalendarSlot? {
        guard start >= gutter, !days.isEmpty else { return nil }
        return .allDay(from: days[dayIndex(atX: start)], to: days[dayIndex(atX: end)], calendar: calendar)
    }

    /// The block for a timed slot; nil when its day isn't in this week. A slot running into the
    /// next day stops at midnight.
    func frame(of slot: CalendarSlot) -> CGRect? {
        guard let index = days.firstIndex(where: { calendar.isDate($0, inSameDayAs: slot.start) }) else { return nil }
        let startMinute = CGFloat(CalendarWeekLayout.minute(slot.start, calendar: calendar))
        let top = startMinute / 60 * hourHeight
        let length = CGFloat(slot.end.timeIntervalSince(slot.start) / 3600) * hourHeight
        return CGRect(
            x: gutter + CGFloat(index) * columnWidth + 3, y: top, width: columnWidth - 5,
            height: max(15, min(length, hourHeight * 24 - top) - 2)
        )
    }

    /// The block for an all-day slot, clipped to this week.
    func allDayFrame(of slot: CalendarSlot, height: CGFloat) -> CGRect? {
        guard let first = days.first, let last = days.last,
              let weekEnd = calendar.date(byAdding: .day, value: 1, to: last),
              slot.start < weekEnd, slot.end > first else { return nil }
        let start = days.firstIndex { calendar.isDate($0, inSameDayAs: slot.start) } ?? 0
        let lastDay = slot.end.addingTimeInterval(-1)
        let end = days.firstIndex { calendar.isDate($0, inSameDayAs: lastDay) } ?? days.count - 1
        return CGRect(x: gutter + CGFloat(start) * columnWidth + 3, y: 3, width: CGFloat(end - start + 1) * columnWidth - 6, height: height)
    }
}

/// Clicks and drags on an empty part of the grid. Moving less than this is a click.
private let calendarClickSlop: CGFloat = 4

enum CalendarSlotGestureRules {
    /// A click right after an event's popover closed is what closed it.
    static func startsCreate(popoverClosedAt: Date?, now: Date) -> Bool {
        guard let popoverClosedAt else { return true }
        return now.timeIntervalSince(popoverClosedAt) > 0.4
    }
}

/// The layer under the event buttons in the timed grid or the all-day row. The slot under a drag
/// lives in gesture state, so a cancelled gesture leaves no block; the final slot comes when it
/// ends. A drag past the visible part of the grid scrolls it.
struct CalendarSlotGestureLayer: View {
    let slot: (CGPoint, CGPoint, _ isClick: Bool) -> CalendarSlot?
    let dragging: GestureState<CalendarSlot?>
    let ended: (CalendarSlot) -> Void
    @State private var scroller = AutoscrollAnchor()

    var body: some View {
        Color.clear
            .contentShape(Rectangle())
            .background(AutoscrollReader(anchor: scroller))
            .gesture(
                DragGesture(minimumDistance: 0)
                    .updating(dragging) { value, state, _ in
                        guard !Self.isClick(value) else { return }
                        state = slot(value.startLocation, value.location, false)
                    }
                    .onChanged { value in
                        if !Self.isClick(value), let event = NSApp.currentEvent { scroller.view?.autoscroll(with: event) }
                    }
                    .onEnded { value in
                        if let final = slot(value.startLocation, value.location, Self.isClick(value)) { ended(final) }
                    }
            )
            .accessibilityHidden(true)
    }

    private static func isClick(_ value: DragGesture.Value) -> Bool {
        hypot(value.translation.width, value.translation.height) < calendarClickSlop
    }
}

final class AutoscrollAnchor {
    weak var view: NSView?
}

private struct AutoscrollReader: NSViewRepresentable {
    let anchor: AutoscrollAnchor
    func makeNSView(context: Context) -> NSView {
        let view = NSView()
        anchor.view = view
        return view
    }
    func updateNSView(_ view: NSView, context: Context) { anchor.view = view }
}

/// The dashed block of a slot being dragged or a form that is open.
struct CalendarSlotBlock: View {
    let title: String

    var body: some View {
        // The week's event block, with a dashed edge while it isn't an event yet.
        Text(title).font(PlainpostTokens.Typography.footnote.weight(.semibold)).lineLimit(2)
            .padding(.leading, PlainpostTokens.Spacing.s).padding(.trailing, PlainpostTokens.Spacing.xs).padding(.vertical, PlainpostTokens.Spacing.xs)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            .background(PlainpostTokens.Palette.accent.opacity(0.20))
            .overlay(alignment: .leading) { Rectangle().fill(PlainpostTokens.Palette.accent).frame(width: 3) }
            .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous))
            .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous).strokeBorder(PlainpostTokens.Palette.accent.opacity(0.6), style: StrokeStyle(lineWidth: 1, dash: [3, 2])))
    }
}
#endif
