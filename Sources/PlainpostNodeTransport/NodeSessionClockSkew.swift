import Foundation

/// One of the Node middleware's fixed problem documents: exactly `{type, status}`, with `status` the answer's own
/// HTTP status. Anything else (an application problem, a body with more members) is not one.
public struct NodeSessionFixedProblem: Equatable, Sendable {
    public let type: String
    public let status: Int

    public init?(statusCode: Int, body: Data) {
        guard let object = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
              object.count == 2,
              let type = object["type"] as? String,
              let status = object["status"] as? Int,
              statusCode == status
        else { return nil }
        self.type = type
        self.status = status
    }

    public var isAuthenticationRejected: Bool { type == "urn:plainpost:node-auth-rejected" && status == 401 }
}

/// How the device reads a Node answer that refused its signature, against its own clock (ENG-4). The Node takes a
/// signed request's `issuedAt` within 5 minutes of its own clock and answers anything outside that window
/// `401 node-auth-rejected`, as it answers a removed device. When that answer's `Date` is more than
/// `threshold` off the device clock the device's clock is the cause: reconnecting can't help, fixing the clock does.
///
/// The twin of the Go core's `nodeclient.AuthRejection` (`Protocol/node-session-v1/fixtures/clock-skew-v1.json`).
public enum NodeSessionClockReading: String, Equatable, Sendable {
    /// A node-auth-rejected answer with nothing wrong with the clock: the device left the Node or its key is wrong.
    case authRejected
    /// A node-auth-rejected answer whose `Date` is more than `threshold` off the device clock.
    case clockSkew
    /// Not a node-auth-rejected answer, whatever its `Date`.
    case other

    /// A minute less than the Node's 5-minute window, for the `Date`'s whole seconds and the answer's time on the wire
    /// (the Go core's `ClockSkewThreshold`).
    public static let threshold: TimeInterval = 240

    public static func read(statusCode: Int, body: Data, headers: [String: String], now: Date) -> Self {
        guard NodeSessionFixedProblem(statusCode: statusCode, body: body)?.isAuthenticationRejected == true else { return .other }
        return skew(headers: headers, now: now) == nil ? .authRejected : .clockSkew
    }

    /// How far `now` is ahead of the answer's `Date` (negative: behind), when that is more than `threshold` either
    /// way; nil when it isn't, or the answer has no readable `Date` (which says nothing about the clock).
    public static func skew(headers: [String: String], now: Date) -> TimeInterval? {
        guard let text = headers.first(where: { $0.key.caseInsensitiveCompare("Date") == .orderedSame })?.value,
              let date = parseHTTPDate(text) else { return nil }
        let skew = now.timeIntervalSince(date)
        return abs(skew) > threshold ? skew : nil
    }

    /// An HTTP date in any of the three forms HTTP/1.1 allows (RFC 9110 §5.6.7, as Go's `http.ParseTime` reads them):
    /// IMF-fixdate, RFC 850 and asctime.
    static func parseHTTPDate(_ text: String) -> Date? {
        for formatter in httpDateFormatters { if let date = formatter.date(from: text) { return date } }
        return nil
    }

    private nonisolated(unsafe) static let httpDateFormatters: [DateFormatter] = [
        "EEE, dd MMM yyyy HH:mm:ss 'GMT'", "EEEE, dd-MMM-yy HH:mm:ss 'GMT'", "EEE MMM d HH:mm:ss yyyy",
    ].map { format in
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(identifier: "GMT")
        formatter.calendar = Calendar(identifier: .gregorian)
        formatter.dateFormat = format
        formatter.isLenient = false
        return formatter
    }
}
