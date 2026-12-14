/// The meeting link a new calendar event asks for. Lives here because the synced calendar
/// preferences remember the last one used.
public enum CalendarMeetingChoice: String, Codable, CaseIterable, Equatable, Sendable {
    case none
    case googleMeet = "google_meet"
    /// The person's own meeting link, whatever its service (stored and sent as "zoom", its first name).
    case zoom
}
