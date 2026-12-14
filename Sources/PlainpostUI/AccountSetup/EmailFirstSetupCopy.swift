import Foundation
import PlainpostAccounts

/// Every string of the email-first setup screens, in one place so the jargon
/// audit can read them. IMAP and SMTP appear only in Server settings.
public enum EmailFirstSetupCopy {
    public static let title = "Add your email"
    public static let emailPlaceholder = "you@example.com"
    public static let continueButton = "Continue"
    public static let joinWithCode = "Already use Plainpost on another device? Join with a code"
    public static let cancel = "Cancel"
    public static let useDifferentEmail = "Use a different email"
    /// The short action under the address on a provider's step; VoiceOver reads `useDifferentEmail`.
    public static let change = "Change"
    /// The step's title once the account is in.
    public static let readyTitle = "You're all set"
    /// The provider list's title after an account was added.
    public static let addAnotherTitle = "Add another account"
    public static let continueWithGoogle = "Continue with Google"
    public static let googleDetail = "Your browser opens Google. Allow Plainpost to read and send your mail."
    /// A picked Google's address step: Gmail connects with an app password (SPEC-H §8.1).
    public static let connectGmail = "Connect Gmail"
    public static let gmailAppPasswordDetail =
        "Gmail connects with an app password from your Google account. The next step shows how to make one."
    public static let continueWithMicrosoft = "Continue with Microsoft"
    public static let microsoftDetail = "Your browser opens Microsoft. Allow Plainpost to read and send your mail."
    public static let appPasswordLabel = "App password"
    public static let passwordLabel = "Password"
    public static let connect = "Connect"
    public static let addAnother = "Add Another Account"
    public static let done = "Done"
    public static let checkingMail = "Checking your mail…"
    public static let privacy = "Your password stays on \(OnboardingCopy.thisDevice)."
    public static let nameLabel = "Your name"
    public static let nameDetail = "Shown to recipients"
    public static let emailAccessibilityLabel = "Email address"

    // The provider picker, the first screen.
    public static let pickerTitle = "Add your email"
    public static let pickerSubtitle = "Choose where your mail lives. Plainpost connects to it directly."
    public static let allProviders = "All providers"
    public static let googleName = "Google"
    public static let googleProviders = "Gmail and Google Workspace"
    public static let microsoftName = "Microsoft"
    public static let microsoftProviders = "Outlook, Hotmail, Microsoft 365"
    public static let otherName = "Other mail"
    public static let otherProviders = "iCloud, Yahoo or any IMAP / SMTP account"
    public static let signInWithGoogle = "Sign in with Google"
    public static let signInWithMicrosoft = "Sign in with Microsoft"
    public static let otherTitle = "Add your email"
    public static let otherDetail = "Plainpost finds your mail settings. Most providers only need a password."
    public static let googlePlaceholder = "you@gmail.com"
    public static let microsoftPlaceholder = "you@outlook.com"

    /// Where a password for discovered servers goes.
    public static func connectingTo(incoming: String, outgoing: String) -> String {
        incoming.caseInsensitiveCompare(outgoing) == .orderedSame
            ? "Connecting to \(incoming)" : "Connecting to \(incoming) and \(outgoing)"
    }

    // Server settings (the collapsed fallback, the only place for server words).
    public static let serverSettings = "Server settings"
    public static let username = "Username"
    public static let incoming = "Incoming mail (IMAP)"
    public static let outgoing = "Outgoing mail (SMTP)"
    public static let host = "Server"
    public static let port = "Port"
    public static let sameAsIncoming = "Same password as incoming"
    public static let incomingServer = "Incoming server"
    public static let incomingPort = "Incoming port"
    public static let outgoingServer = "Outgoing server"
    public static let outgoingPort = "Outgoing port"
    public static let ssl = "SSL"
    public static let startTLS = "STARTTLS"
    public static let onThisMac = "On \(OnboardingCopy.thisDevice)"
    public static let unsupported = "Unsupported"

    /// What the transports will speak to a typed host and port.
    public static func securityCaption(host: String, port: String, kind: MailServerDirection) -> String {
        switch AccountSetupViewModel.serverEndpoint(host: host, port: port, kind: kind)?.security {
        case .ssl?: ssl
        case .startTLS?: startTLS
        case .onThisMac?: onThisMac
        case nil: unsupported
        }
    }

    /// `text` without a provider's own UI labels, which the guides quote
    /// (“Mail (IMAP/SMTP)” is Fastmail's wording, not Plainpost's).
    public static func withoutQuotedProviderLabels(_ text: String) -> String {
        var result = ""
        var quoted = false
        for character in text {
            if character == "“" { quoted = true; continue }
            if character == "”" { quoted = false; continue }
            if !quoted { result.append(character) }
        }
        return result
    }

    public static func lookingUp(_ domain: String) -> String { "Looking up \(domain)…" }
    public static func ready(_ email: String) -> String { "\(IdentifierLineBreaks.breakable(email)) is connected and ready to use." }
    /// The Microsoft step's button while the browser's sign-in is open; the instruction shows above it.
    public static let waitingForMicrosoft = "Waiting for Microsoft…"
    /// A provider the lookup named (iCloud, Yahoo…), on its app-password step.
    public static func connectProvider(_ name: String) -> String { "Connect \(name)" }
    /// The open Server settings, when nothing was found for the domain.
    public static func noSettingsFound(_ domain: String) -> String {
        "Plainpost couldn't find the settings for \(IdentifierLineBreaks.breakable(domain)). Enter them below."
    }

    public static func appPasswordTitle(_ provider: String) -> String { "\(provider) needs an app password" }
    public static func open(_ host: String) -> String { "Open \(IdentifierLineBreaks.breakable(host))" }

    /// The guide's link, named as its steps name the page it opens ("Open Google's App passwords
    /// page" → "Open App passwords"), short enough for one line; a guide with no page name in its
    /// steps names the site, as its steps do.
    public static func openLink(_ guide: AppPasswordGuide) -> String {
        switch guide.providerName {
        case "Google", "Fastmail": "Open App passwords"
        case "Yahoo", "AOL": "Open app passwords"
        default: open(guide.helpURL.host ?? guide.providerName)
        }
    }
    public static func signingInTo(_ provider: String) -> String { "Signing in to \(provider)" }
    public static let iCloudAddressLabel = "iCloud address"
    public static let iCloudAddressDetail = "Your own domain signs in with your iCloud address."

    /// The default path: the email step, Google, Microsoft, the guided
    /// app-password titles and the finish, for the given provider names.
    public static func defaultPathStrings(providers: [String]) -> [String] {
        [
            title, pickerTitle, pickerSubtitle, allProviders, googleName, googleProviders, microsoftName,
            microsoftProviders, otherName, connectGmail, gmailAppPasswordDetail, signInWithMicrosoft, otherTitle, otherDetail,
            googlePlaceholder, microsoftPlaceholder, emailPlaceholder, continueButton, joinWithCode, cancel, useDifferentEmail,
            lookingUp("example.com"), continueWithMicrosoft, change, readyTitle, addAnotherTitle, waitingForMicrosoft, noSettingsFound("example.com"),
            microsoftDetail, appPasswordLabel, passwordLabel, connect, addAnother, done, checkingMail,
            privacy, ready("you@example.com"),
        ] + providers.map(appPasswordTitle)
    }

    public static func appPasswordStrings(_ guide: AppPasswordGuide) -> [String] {
        [appPasswordTitle(guide.providerName), openLink(guide), guide.formatHint, connectProvider(guide.providerName)]
            + guide.steps
            + (guide.asksForICloudAddress ? [iCloudAddressLabel, iCloudAddressDetail] : [])
    }
}
