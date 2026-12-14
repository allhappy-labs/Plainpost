import Foundation

/// The personal meeting link saved in Settings › Calendars: the person's own standing room on any service (Zoom,
/// Google Meet, Teams, Webex, Whereby, Jitsi…), which new events can add. The core's twin is admission's
/// `personalMeetingLink`; `CalendarDraftVectorTests` holds the two to the same answer on calendar-draft-v1's links.
public enum PersonalMeetingLink {
    /// The link when it is `http` or `https` with a host of letters, digits, hyphens and dots, and a path that decodes
    /// to UTF-8. Percent-encoded hosts, ports and links carrying a username or password are refused.
    public static func validated(_ raw: String) -> URL? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let parts = URLComponents(string: trimmed),
              let scheme = parts.scheme?.lowercased(), scheme == "https" || scheme == "http",
              parts.user == nil, parts.password == nil,
              parts.port == nil,
              let host = parts.percentEncodedHost?.lowercased(),
              host.range(of: "^[a-z0-9-]+(\\.[a-z0-9-]+)*$", options: .regularExpression) != nil,
              parts.percentEncodedPath.removingPercentEncoding != nil,
              let url = parts.url
        else { return nil }
        return url
    }

    /// The service a valid link goes to, for a line under the meeting menu: its host without `www.`.
    public static func host(_ raw: String) -> String? {
        guard let host = validated(raw)?.host?.lowercased() else { return nil }
        return host.hasPrefix("www.") ? String(host.dropFirst(4)) : host
    }
}
