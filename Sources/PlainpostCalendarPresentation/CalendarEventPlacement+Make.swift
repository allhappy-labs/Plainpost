extension CalendarEventPlacement {
    /// A placement as the layouts make one, for the grids' geometry and its tests.
    package static func make(
        eventID: String, dayIndex: Int, columnIndex: Int, columnCount: Int, startMinute: Double, endMinute: Double, allDaySpan: Int
    ) -> CalendarEventPlacement {
        .init(eventID: eventID, dayIndex: dayIndex, columnIndex: columnIndex, columnCount: columnCount,
              startMinute: startMinute, endMinute: endMinute, allDaySpan: allDaySpan)
    }
}
