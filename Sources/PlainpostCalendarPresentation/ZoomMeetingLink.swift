import Foundation

/// A Zoom meeting link, as an event's location or notes may carry one: what the event details name "Zoom". The
/// link saved in Settings › Calendars is any service's (`PersonalMeetingLink`).
public enum ZoomMeetingLink {
    /// The link when it is `https` on `zoom.us`, `zoomgov.com` or a subdomain of either, with
    /// a path. Lookalike hosts, ports, percent-encoded hosts and links carrying a username or
    /// password are refused.
    public static func validated(_ raw: String) -> URL? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let parts = URLComponents(string: trimmed),
              parts.scheme?.lowercased() == "https",
              parts.user == nil, parts.password == nil,
              parts.port == nil,
              let host = parts.percentEncodedHost?.lowercased(),
              host.range(of: "^[a-z0-9-]+(\\.[a-z0-9-]+)*$", options: .regularExpression) != nil,
              ["zoom.us", "zoomgov.com"].contains(where: { host == $0 || host.hasSuffix("." + $0) }),
              parts.path.count > 1,
              let url = parts.url
        else { return nil }
        return url
    }
}
