import Foundation

/// What the apps keep of the big providers once detection runs in the Go core
/// (`core/provider/autoconfig`, through `ProviderDetecting`): the app-password
/// screens' copy, the Proton Mail Bridge note, provider names for account rows,
/// and which domains are Google's and Microsoft's consumer mail (the provider
/// picker's no-lookup flavour). Nothing here touches the network.
public enum MailProviderCatalog {
    public static let protonBridgeNote = "Proton Mail works through Proton Mail Bridge. Enter Bridge's details below."

    /// The consumer route for a picked Google or Microsoft address on their own
    /// mail domains (gmail.com, outlook.com…); nil for any other domain, which
    /// the picker then treats as Workspace or Microsoft 365.
    public static func consumerRoute(forDomain domain: String) -> MailSetupRoute? {
        let domain = normalizedHost(domain)
        if googleDomains.contains(domain) { return .google(workspace: false) }
        if microsoftDomains.contains(domain) { return .microsoft(business: false) }
        return nil
    }

    /// The guided app-password screen for a provider detection named, with the
    /// servers it found; nil for a provider without one.
    public static func appPasswordGuide(
        for kind: MailProviderKind, profile: MailProviderProfile, asksForICloudAddress: Bool
    ) -> AppPasswordGuide? {
        switch kind {
        case .icloud: icloudGuide(customDomain: asksForICloudAddress, profile: profile)
        case .yahoo: yahooGuide(profile: profile)
        case .aol: aolGuide(profile: profile)
        case .fastmail: fastmailGuide(profile: profile)
        case .gmail, .microsoft, .other: nil
        }
    }

    /// The provider's name for an account's IMAP host, for account rows.
    /// Nil for hosts Plainpost doesn't know; callers show the domain instead.
    public static func name(forHost imapHost: String) -> String? {
        let host = normalizedHost(imapHost)
        let names: [(suffix: String, name: String)] = [
            ("gmail.com", "Gmail"), ("googlemail.com", "Gmail"),
            ("office365.com", "Outlook"), ("outlook.com", "Outlook"), ("hotmail.com", "Outlook"),
            ("me.com", "iCloud"), ("icloud.com", "iCloud"),
            ("yahoo.com", "Yahoo"),
            ("aol.com", "AOL"),
            ("fastmail.com", "Fastmail"), ("messagingengine.com", "Fastmail"),
            ("purelymail.com", "Purelymail"),
        ]
        return names.first { hasSuffix(host, $0.suffix) }?.name
    }

    // MARK: Guides

    public static func icloudGuide(customDomain: Bool, profile: MailProviderProfile = .icloud) -> AppPasswordGuide {
        AppPasswordGuide(
            providerName: "iCloud",
            profile: profile,
            helpURL: URL(string: "https://account.apple.com/account/manage")!,
            steps: [
                "Go to account.apple.com and sign in",
                "Choose Sign-In and Security › App-Specific Passwords",
                "Create one named Plainpost and paste it here",
            ],
            formatHint: "xxxx-xxxx-xxxx-xxxx",
            rule: .appleDashed,
            asksForICloudAddress: customDomain
        )
    }

    /// Google's app password, the alternative to Google sign-in that a Google route offers
    /// (detection itself always routes Google to sign-in). It needs 2-Step Verification on.
    public static let googleGuide = AppPasswordGuide(
        providerName: "Google",
        profile: .gmail,
        helpURL: URL(string: "https://myaccount.google.com/apppasswords")!,
        steps: [
            "Turn on 2-Step Verification for your Google account",
            "Open Google's App passwords page and sign in",
            "Create one named Plainpost and paste it here",
        ],
        formatHint: "xxxx xxxx xxxx xxxx",
        rule: .sixteenLetters,
        asksForICloudAddress: false
    )

    public static let yahooGuide = yahooGuide(profile: .yahoo)

    public static func yahooGuide(profile: MailProviderProfile) -> AppPasswordGuide {
        AppPasswordGuide(
            providerName: "Yahoo",
            profile: profile,
            helpURL: URL(string: "https://login.yahoo.com/myaccount/security/app-password")!,
            steps: [
                "Open Yahoo's app password page and sign in",
                "Enter Plainpost as the app name and choose Generate password",
                "Copy the password and paste it here",
            ],
            formatHint: "xxxx xxxx xxxx xxxx",
            rule: .sixteenLetters,
            asksForICloudAddress: false
        )
    }

    public static let aolGuide = aolGuide(profile: .aol)

    public static func aolGuide(profile: MailProviderProfile) -> AppPasswordGuide {
        AppPasswordGuide(
            providerName: "AOL",
            profile: profile,
            helpURL: URL(string: "https://login.aol.com/account/security/app-passwords")!,
            steps: [
                "Open AOL's app password page and sign in",
                "Enter Plainpost as the app name and choose Generate password",
                "Copy the password and paste it here",
            ],
            formatHint: "xxxx xxxx xxxx xxxx",
            rule: .sixteenLetters,
            asksForICloudAddress: false
        )
    }

    public static let fastmailGuide = fastmailGuide(profile: .fastmail)

    public static func fastmailGuide(profile: MailProviderProfile) -> AppPasswordGuide {
        AppPasswordGuide(
            providerName: "Fastmail",
            profile: profile,
            helpURL: URL(string: "https://app.fastmail.com/settings/security/apps")!,
            steps: [
                "Open Fastmail's Settings › Privacy & Security › App passwords and sign in",
                "Choose New app password, name it Plainpost and pick “Mail (IMAP/SMTP)” access",
                "Copy the password and paste it here",
            ],
            formatHint: "16 letters and numbers",
            rule: .sixteenAlphanumerics,
            asksForICloudAddress: false
        )
    }

    /// Proton Mail Bridge's route as detection gives it (Bridge's defaults on this Mac), for
    /// previews and tests.
    public static let protonRoute = MailSetupRoute.serverSettings(
        prefill: MailServerSettings(
            imap: MailServerEndpoint(host: "127.0.0.1", port: 1143, security: .onThisMac),
            smtp: MailServerEndpoint(host: "127.0.0.1", port: 1025, security: .onThisMac),
            username: .emailAddress
        ),
        note: protonBridgeNote
    )

    // MARK: Domain lists

    // The core's detection catalog (`core/provider/autoconfig/catalog.go`) has the same two lists; both
    // are pinned to Protocol/autoconfig-v1/fixtures/consumer-domains.json (ConsumerDomainVectorTests and
    // the Go TestVectorAutoconfigConsumerDomains), so a change lands in the vector and both lists.

    static let googleDomains: Set<String> = ["gmail.com", "googlemail.com"]

    /// Microsoft's consumer mail domains (Outlook.com).
    static let microsoftDomains: Set<String> = Set(
        ["outlook.com", "hotmail.com", "live.com", "msn.com", "passport.com", "windowslive.com"]
            + ["at", "be", "cl", "cz", "de", "dk", "es", "fr", "hu", "ie", "in", "it", "jp", "kr", "lv", "my",
               "ph", "pt", "sa", "sg", "sk", "co.id", "co.il", "co.th", "co.uk", "com.ar", "com.au", "com.br",
               "com.gr", "com.tr", "com.vn"].map { "outlook.\($0)" }
            + ["be", "ca", "cl", "cz", "de", "dk", "es", "fi", "fr", "gr", "hu", "it", "lt", "lv", "my", "nl",
               "no", "ph", "rs", "se", "sg", "sk", "co.id", "co.il", "co.in", "co.jp", "co.kr", "co.th", "co.uk",
               "co.za", "com.ar", "com.au", "com.br", "com.hk", "com.tr", "com.tw", "com.vn"].map { "hotmail.\($0)" }
            + ["at", "be", "ca", "cl", "cn", "de", "dk", "fi", "fr", "hk", "ie", "in", "it", "jp", "nl", "no",
               "ru", "se", "co.in", "co.kr", "co.uk", "co.za", "com.ar", "com.au", "com.co", "com.mx", "com.my",
               "com.ph", "com.pt", "com.sg"].map { "live.\($0)" }
    )

    // MARK: Matching

    static func normalizedHost(_ host: String) -> String {
        var host = host.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        while host.hasSuffix(".") { host.removeLast() }
        return host
    }

    private static func hasSuffix(_ host: String, _ suffix: String) -> Bool {
        host == suffix || host.hasSuffix("." + suffix)
    }
}
