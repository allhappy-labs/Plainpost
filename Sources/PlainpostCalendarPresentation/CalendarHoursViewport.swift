import Foundation

/// Where now lies against the hours on screen.
package enum CalendarNowDirection: Equatable, Sendable {
    case above, below
}

/// The part of the day the week's hours show: what drives the scroll fades and the now chip.
package struct CalendarHoursViewport: Equatable, Sendable {
    /// The fade's height at an edge with more hours past it.
    package static let fadeHeight: CGFloat = 12

    package var top: CGFloat
    package var height: CGFloat
    package var contentHeight: CGFloat

    package init(top: CGFloat = 0, height: CGFloat = 0, contentHeight: CGFloat = 0) {
        self.top = top; self.height = height; self.contentHeight = contentHeight
    }

    package var hasMoreAbove: Bool { height > 0 && top > 0.5 }
    package var hasMoreBelow: Bool { height > 0 && top + height < contentHeight - 0.5 }

    /// Whether now (`nowY` points down the day) is above or below what shows, or nil while it
    /// shows. Now under a fade still counts as showing; now whose pill (`clearance` either side
    /// of its line) would be cut by an edge counts as past it, so the chip takes over there.
    package func nowDirection(nowY: CGFloat, clearance: CGFloat = 0) -> CalendarNowDirection? {
        guard height > 0 else { return nil }
        if nowY - clearance < top { return .above }
        if nowY + clearance > top + height { return .below }
        return nil
    }
}

/// Where a week's or a day's hours open: now about a third of the way down when today shows
/// (r11 panel: at 20:03 the 8:00 start left now's pill clipped under the hint strip at the
/// bottom), else the working day's start.
package enum CalendarHoursOpening: Equatable, Sendable {
    /// Now's line, `nowFraction` of the way down the hours on screen.
    case now
    /// This hour's line at the top.
    case hour(Int)

    /// The working day's start: where a week without today opens.
    package static let workdayStartHour = 8
    /// How far down the visible hours now sits when the hours open on it.
    package static let nowFraction: CGFloat = 1.0 / 3.0

    /// Where the hours open. A pending request to show an hour (an event opened from mail, a
    /// new event) wins: its hour sits just under the top, so that event and its popover show.
    /// Else now when today shows, else the working day's start.
    package static func target(showsToday: Bool, requestedHour: Int? = nil) -> CalendarHoursOpening {
        if let requestedHour { return .hour(max(requestedHour - 1, 0)) }
        return showsToday ? .now : .hour(workdayStartHour)
    }
}
