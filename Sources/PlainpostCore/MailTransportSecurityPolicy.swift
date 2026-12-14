import Foundation

public enum MailTransportSecurityPolicy {
    public static func validateCleartextHarnessHost(_ host: String) throws {
        guard isLoopback(host) else {
            throw PlainpostError.validationFailed(
                "Cleartext mail transport is only allowed for loopback test harnesses."
            )
        }
    }

    /// The host as a connection takes it: trimmed of whitespace, a name without its one trailing dot (`localhost.` is
    /// `localhost`) and an IPv6 literal without its brackets (`[::1]` is `::1`). Every check and every request
    /// reads this one value, so a host the check calls this Mac is the host the core connects to.
    public static func normalizedHost(_ host: String) -> String {
        var value = host.trimmingCharacters(in: .whitespacesAndNewlines)
        if value.count > 2, value.hasPrefix("["), value.hasSuffix("]") {
            value = String(value.dropFirst().dropLast())
        }
        // A name's root dot only: `127.0.0.1.` is no IP literal, and stays a (remote) name.
        if value.count > 1, value.hasSuffix("."), !value.hasSuffix(".."), value.contains(where: \.isLetter) {
            value = String(value.dropLast())
        }
        return value
    }

    /// True only for this Mac itself: `localhost`, `::1`, or an IPv4
    /// literal in 127.0.0.0/8 (after `normalizedHost`). A name that merely starts with "127." is a
    /// remote server and gets TLS.
    public static func isLoopback(_ host: String) -> Bool {
        let normalized = normalizedHost(host).lowercased()
        if normalized == "localhost" || normalized == "::1" {
            return true
        }
        let octets = normalized.split(separator: ".", omittingEmptySubsequences: false)
        guard octets.count == 4 else { return false }
        let values = octets.map { octet -> Int? in
            guard (1...3).contains(octet.count), octet.allSatisfy({ $0.isASCII && $0.isNumber }) else { return nil }
            return Int(octet).flatMap { $0 <= 255 ? $0 : nil }
        }
        return values.allSatisfy { $0 != nil } && values[0] == 127
    }
}

#if DEBUG
/// The DEBUG mail fixture's transport (core-account-registry CR-6, which replaced `CoreMailEngine.Endpoints.tls`): the
/// fixture runs TLS on loopback ports, which the apps' rule would read as plaintext on this Mac. A process run against
/// it (the Mac service's `PLAINPOST_SERVICE_MAIL_FIXTURE`, the iPhone's standalone e2e, the seeded Mac's fixture) turns
/// this on; account setup then names each server's `security` in `AddAccount`'s profile, which the core honours only
/// with `Config.allowTestAnchors`.
public enum MailFixtureTransport {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var value = false
    nonisolated(unsafe) private static var startTLSValue = false

    public static var tlsOnLoopback: Bool {
        get { lock.withLock { value } }
        set { lock.withLock { value = newValue } }
    }

    /// The fixture's SMTP takes STARTTLS rather than TLS from the first byte (the core's own `DebugStartIMAPFixture`'s
    /// SMTP side, which the integration tests run against).
    public static var smtpStartTLS: Bool {
        get { lock.withLock { startTLSValue } }
        set { lock.withLock { startTLSValue = newValue } }
    }
}
#endif
