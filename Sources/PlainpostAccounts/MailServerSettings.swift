import Foundation
import PlainpostCore

/// How a mail connection is protected. Plain text exists only as
/// `onThisMac`, for a server on this Mac (Proton Mail Bridge), which the
/// transports speak to over loopback; discovery never produces it.
public enum MailSocketSecurity: String, Codable, Sendable {
    case ssl
    case startTLS
    case onThisMac
}

public struct MailServerEndpoint: Equatable, Codable, Sendable {
    public let host: String
    public let port: Int
    public let security: MailSocketSecurity

    public init(host: String, port: Int, security: MailSocketSecurity) {
        self.host = host
        self.port = port
        self.security = security
    }

    /// What the IMAP transport speaks: SSL on 993, STARTTLS on 143, or a
    /// server on this Mac.
    public var isSupportedIMAP: Bool {
        (security == .ssl && port == 993) || (security == .startTLS && port == 143) || isOnThisMac
    }

    /// What the SMTP transport speaks: SSL on 465, STARTTLS on 587, or a
    /// server on this Mac.
    public var isSupportedSMTP: Bool {
        (security == .ssl && port == 465) || (security == .startTLS && port == 587) || isOnThisMac
    }

    private var isOnThisMac: Bool {
        security == .onThisMac && (1...65535).contains(port) && MailTransportSecurityPolicy.isLoopback(host)
    }
}

/// The autoconfig username placeholders Plainpost understands:
/// `%EMAILADDRESS%` and `%EMAILLOCALPART%`.
public enum MailUsernameTemplate: String, Codable, Sendable {
    case emailAddress
    case localPart
}

public struct MailServerSettings: Equatable, Codable, Sendable {
    public let imap: MailServerEndpoint
    public let smtp: MailServerEndpoint
    public let username: MailUsernameTemplate

    public init(imap: MailServerEndpoint, smtp: MailServerEndpoint, username: MailUsernameTemplate) {
        self.imap = imap
        self.smtp = smtp
        self.username = username
    }

    public func username(for email: EmailAddress) -> String {
        switch username {
        case .emailAddress:
            return email.rawValue
        case .localPart:
            guard let at = email.rawValue.lastIndex(of: "@") else { return email.rawValue }
            return String(email.rawValue[..<at])
        }
    }

    /// The fallback prefill: `imap.<domain>:993` over SSL and
    /// `smtp.<domain>:587` over STARTTLS, signing in with the address.
    public static func guess(domain: String) -> MailServerSettings {
        MailServerSettings(
            imap: MailServerEndpoint(host: "imap.\(domain)", port: 993, security: .ssl),
            smtp: MailServerEndpoint(host: "smtp.\(domain)", port: 587, security: .startTLS),
            username: .emailAddress
        )
    }
}

/// What a provider's app password looks like once spaces and dashes are gone.
public enum AppPasswordRule: Equatable, Sendable {
    case sixteenLetters
    case sixteenAlphanumerics
    /// An Apple app-specific password as Apple shows it, `xxxx-xxxx-xxxx-xxxx`
    /// (or the 16 letters without dashes). Only spaces are removed: the
    /// dashes are kept as typed.
    case appleDashed

    public func normalized(_ value: String) -> String {
        switch self {
        case .appleDashed: String(value.filter { !$0.isWhitespace })
        case .sixteenLetters, .sixteenAlphanumerics: String(value.filter { !$0.isWhitespace && $0 != "-" })
        }
    }

    public func isValid(_ value: String) -> Bool {
        let characters = normalized(value)
        if self == .appleDashed {
            let groups = characters.split(separator: "-", omittingEmptySubsequences: false)
            let letters = { (group: Substring) in group.allSatisfy { $0.isASCII && $0.isLetter } }
            return (groups.count == 4 && groups.allSatisfy { $0.count == 4 && letters($0) })
                || (groups.count == 1 && characters.count == 16 && letters(groups[0]))
        }
        guard characters.count == 16 else { return false }
        switch self {
        case .appleDashed:
            return false
        case .sixteenLetters:
            return characters.allSatisfy { $0.isASCII && $0.isLetter }
        case .sixteenAlphanumerics:
            return characters.allSatisfy { $0.isASCII && ($0.isLetter || $0.isNumber) }
        }
    }
}

/// The guided app-password screen for one provider.
public struct AppPasswordGuide: Equatable, Sendable {
    public let providerName: String
    public let profile: MailProviderProfile
    public let helpURL: URL
    public let steps: [String]
    public let formatHint: String
    public let rule: AppPasswordRule
    /// iCloud custom domains sign in with the iCloud address, not the
    /// custom one, so the screen asks for it (prefilled with the entered address).
    public let asksForICloudAddress: Bool

    public init(
        providerName: String,
        profile: MailProviderProfile,
        helpURL: URL,
        steps: [String],
        formatHint: String,
        rule: AppPasswordRule,
        asksForICloudAddress: Bool
    ) {
        self.providerName = providerName
        self.profile = profile
        self.helpURL = helpURL
        self.steps = steps
        self.formatHint = formatHint
        self.rule = rule
        self.asksForICloudAddress = asksForICloudAddress
    }
}

/// Where the email-first setup sends an address.
public enum MailSetupRoute: Equatable, Sendable {
    case google(workspace: Bool)
    case microsoft(business: Bool)
    case appPassword(AppPasswordGuide)
    /// Servers discovered by autoconfig; the user only types a password.
    case password(MailServerSettings, providerName: String?)
    /// The open Server settings form.
    case serverSettings(prefill: MailServerSettings, note: String?)
}
