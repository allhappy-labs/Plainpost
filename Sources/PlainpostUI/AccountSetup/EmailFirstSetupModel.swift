import Combine
import Foundation
import PlainpostAccounts
import PlainpostCore

/// The name a device gives for its owner. A Mac's is the user's. An iPhone's is always "Mobile
/// User", which is nobody's, so an account there starts from its address.
public enum DeviceOwnerName {
    public static var current: String {
        #if os(macOS)
        NSFullUserName()
        #else
        ""
        #endif
    }
}

/// The email-first account setup: one field for the address, detection, then
/// the route's single action (Google or Microsoft sign-in, a guided app
/// password, a password for discovered servers, or Server settings). It
/// drives `AccountSetupViewModel` for the actual add, so onboarding's "Add
/// your email" and Settings › Add Account behave the same.
@MainActor
public final class EmailFirstSetupModel: ObservableObject {
    /// The picker's choices. Google and Microsoft go straight to their sign-in; Other looks the
    /// address up (and still lands on Google or Microsoft when that's where the mail lives).
    public enum Provider: String, CaseIterable, Identifiable, Sendable {
        case google, microsoft, other
        public var id: String { rawValue }
    }

    public enum Phase: Equatable {
        case enterEmail
        case detecting(domain: String)
        case route(MailSetupRoute)
        case connecting
        case connected(email: String)
        case failed(String)
    }

    @Published public var email = ""
    /// Nil: the provider picker shows. Set: the address step for that provider.
    @Published public private(set) var provider: Provider?
    /// The name typed on the address step (the iPhone asks before a Google or Microsoft
    /// sign-in); empty uses the device owner's, or the address's.
    @Published public var typedName = ""
    @Published public private(set) var phase: Phase = .enterEmail
    /// Collapsed by default; open for the Server settings route and when a
    /// provider's sign-in isn't available in this build.
    @Published public var isServerSettingsExpanded = false
    /// The outgoing password follows the incoming one.
    @Published public var isSameAsIncoming = true
    /// The route being set up; kept through `connecting` and `failed`.
    @Published public private(set) var route: MailSetupRoute?
    @Published public private(set) var setup: AccountSetupViewModel
    public private(set) var addedAccountIDs: [AccountID] = []
    /// Told about each account this model connects (onboarding keeps them app-wide).
    public var onAccountAdded: ((AccountID) -> Void)?

    private let detector: any ProviderDetecting
    private let displayName: () -> String
    private var generation: UInt64 = 0

    public init(
        setup: AccountSetupViewModel,
        detector: any ProviderDetecting,
        displayName: @escaping () -> String = { DeviceOwnerName.current }
    ) {
        self.setup = setup
        self.detector = detector
        self.displayName = displayName
    }

    public var canContinue: Bool { Self.parse(email) != nil }

    /// The domain as typed, for "Looking up example.com…".
    public var typedDomain: String {
        email.trimmingCharacters(in: .whitespacesAndNewlines).split(separator: "@").last.map(String.init) ?? ""
    }

    /// Why the route's sign-in can't run here; the Server settings open instead.
    public var unavailableMessage: String? {
        switch route {
        case .google? where !setup.isGoogleSignInAvailable:
            AccountSetupViewModel.googleSignInUnavailableMessage
        case .microsoft? where !setup.isMicrosoftSignInAvailable: AccountSetupViewModel.microsoftSignInUnavailableMessage
        default: nil
        }
    }

    /// Microsoft has basic auth off, so a password for its servers can't work: its Server
    /// settings stay shut, and Connect comes only with them. Google's app passwords do work.
    private var serverSettingsWontWork: Bool {
        if case .microsoft? = route { return unavailableMessage != nil }
        return false
    }

    /// Connect on a screen whose sign-in isn't available.
    public var showsConnect: Bool { !serverSettingsWontWork || isServerSettingsExpanded }

    /// The route's note above Server settings (Proton Mail Bridge).
    public var note: String? {
        if case .serverSettings(_, let note)? = route { return note }
        return nil
    }

    /// Where a password for discovered servers goes. Discovery comes over
    /// DNS and HTTPS the user can't vouch for, so the hosts are shown.
    public var discoveredServersLine: String? {
        guard case .password(let settings, _)? = route else { return nil }
        return EmailFirstSetupCopy.connectingTo(incoming: settings.imap.host, outgoing: settings.smtp.host)
    }

    public var isBusy: Bool {
        switch phase {
        case .detecting, .connecting: true
        default: false
        }
    }

    /// Picks a provider: its address step shows.
    public func choose(_ provider: Provider) {
        guard !isBusy else { return }
        self.provider = provider
        if phase != .enterEmail { useDifferentEmail() }
    }

    /// Back to the provider picker; cancels a lookup or a sign-in in flight, as
    /// `useDifferentEmail` does. Refused while an add is being verified.
    public func showAllProviders() {
        guard canUseDifferentEmail else { return }
        useDifferentEmail()
        provider = nil
    }

    /// The route for a picked Google or Microsoft: no lookup, the address only picks the
    /// consumer or the business flavour. Nil for Other, which looks the address up.
    private func chosenRoute(domain: String) -> MailSetupRoute? {
        let known = MailProviderCatalog.consumerRoute(forDomain: domain)
        switch provider {
        case .google?:
            if case .google? = known { return known }
            return .google(workspace: true)
        case .microsoft?:
            if case .microsoft? = known { return known }
            return .microsoft(business: true)
        case .other?, nil:
            return nil
        }
    }

    /// The route an address is set up on: Gmail mail connects with a Google app password (SPEC-H §8.1), on this
    /// device and on a Sync Node alike, so a Google address goes straight to Google's app-password guide.
    func setupRoute(for detected: MailSetupRoute) -> MailSetupRoute {
        if case .google = detected {
            return .appPassword(MailProviderCatalog.googleGuide)
        }
        return detected
    }

    /// The step's title: the picked provider's, or "You're all set" once the account is in.
    public var stepTitle: String {
        if case .connected = phase { return EmailFirstSetupCopy.readyTitle }
        // A lookup that named the provider (iCloud, Yahoo…) titles its app-password step.
        if provider == .other, case .appPassword(let guide)? = route, phase != .enterEmail {
            return EmailFirstSetupCopy.connectProvider(guide.providerName)
        }
        return switch provider ?? .other {
        case .google: EmailFirstSetupCopy.connectGmail
        case .microsoft: EmailFirstSetupCopy.signInWithMicrosoft
        case .other: EmailFirstSetupCopy.otherTitle
        }
    }

    /// The step's lead under its title. None on an app-password guide, whose own heading and
    /// numbered steps say what to do (the address step's "the next step shows how" is stale there).
    public var stepDetail: String? {
        if case .connected(let address) = phase { return EmailFirstSetupCopy.ready(address) }
        if case .appPassword? = route, phase != .enterEmail { return nil }
        // Nothing was found: the open Server settings say so, rather than "most need only a password".
        if case .serverSettings(_, let note)? = route, note == nil, phase != .enterEmail {
            return EmailFirstSetupCopy.noSettingsFound(typedDomain)
        }
        return switch provider ?? .other {
        case .google: EmailFirstSetupCopy.gmailAppPasswordDetail
        case .microsoft: EmailFirstSetupCopy.microsoftDetail
        case .other: EmailFirstSetupCopy.otherDetail
        }
    }

    /// The provider list's title: "Add another account" once this setup has added one.
    public var pickerTitle: String {
        addedAccountIDs.isEmpty ? EmailFirstSetupCopy.pickerTitle : EmailFirstSetupCopy.addAnotherTitle
    }

    /// Change, under the address, while it can be used: hidden (not dimmed) while an add is checked.
    public var showsChangeAddress: Bool { canUseDifferentEmail && phase != .connecting }

    /// What the step's primary button says while it works, in place of its title: the lookup,
    /// the sign-in's wait, the check of the mail, the first sync. Nil while nothing is under way.
    public var busyActionTitle: String? {
        switch phase {
        case .detecting(let domain):
            return EmailFirstSetupCopy.lookingUp(domain)
        case .connecting:
            if case .syncing = setup.status { return setup.syncStatusMessage }
            switch route {
            case .google? where setup.gmailSignInState != .idle: return setup.gmailSignInReadinessMessage
            case .microsoft? where setup.microsoftSignInState == .waitingForBrowser: return EmailFirstSetupCopy.waitingForMicrosoft
            case .microsoft? where setup.microsoftSignInState != .idle: return setup.microsoftSignInReadinessMessage
            default: return EmailFirstSetupCopy.checkingMail
            }
        default:
            return nil
        }
    }

    /// What to do while the step waits, shown above its button: finish the browser's sign-in.
    public var busyInstruction: String? {
        guard phase == .connecting, case .microsoft? = route, setup.microsoftSignInState == .waitingForBrowser else { return nil }
        return setup.microsoftSignInReadinessMessage
    }

    /// Why the last try failed, shown beside the button that made it.
    public var failureMessage: String? {
        if case .failed(let message) = phase { return message }
        return nil
    }

    /// The address step's button: Microsoft signs in from it; Google's app password and Other continue to the next
    /// step.
    public var addressActionTitle: String {
        switch provider ?? .other {
        case .google: EmailFirstSetupCopy.continueButton
        case .microsoft: EmailFirstSetupCopy.continueWithMicrosoft
        case .other: EmailFirstSetupCopy.continueButton
        }
    }

    /// The address step's button starts a sign-in (and the name is asked for there on the iPhone).
    public var signsInFromAddressStep: Bool {
        switch provider {
        case .microsoft?: true
        case .google?, .other?, nil: false
        }
    }

    /// The route's sign-in can start as soon as the address is in (Google or Microsoft, and
    /// available here): the address step's button does both.
    public var signsInRightAway: Bool {
        switch route {
        case .google?, .microsoft?: unavailableMessage == nil
        default: false
        }
    }

    public func continueWithEmail() async {
        guard let address = Self.parse(email), phase == .enterEmail || isFailedWithoutRoute else { return }
        generation += 1
        let current = generation
        let domain = typedDomain.lowercased()
        let detected: MailSetupRoute
        if let chosen = chosenRoute(domain: domain) {
            detected = chosen
        } else {
            phase = .detecting(domain: domain)
            detected = await detector.route(for: EmailAddress(address))
            guard current == generation, phase == .detecting(domain: domain) else { return }
        }
        let setupRoute = self.setupRoute(for: detected)
        let typed = typedName.trimmingCharacters(in: .whitespacesAndNewlines)
        let name = typed.isEmpty ? displayName().trimmingCharacters(in: .whitespacesAndNewlines) : typed
        setup.prepare(route: setupRoute, email: address, displayName: name.isEmpty ? Self.addressName(address) : name)
        route = setupRoute
        isSameAsIncoming = true
        switch setupRoute {
        case .serverSettings: isServerSettingsExpanded = true
        default: isServerSettingsExpanded = unavailableMessage != nil && !serverSettingsWontWork
        }
        phase = .route(setupRoute)
    }

    /// Runs the route's action and waits for the add to finish.
    public func connect() async {
        guard let route, !isBusy else { return }
        generation += 1
        let current = generation
        phase = .connecting
        // An add finishing as its runtime is replaced still reports here.
        let setup = setup
        if setup.displayName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            setup.displayName = Self.addressName(setup.email)
        }
        switch route {
        case .google:
            // Only a Sync Node's Google route is left, and the page connects it on the Node: Gmail mail never
            // signs in with Google here (SPEC-H §8.1).
            phase = .route(route)
            return
        case .microsoft where setup.isMicrosoftSignInAvailable:
            await setup.signInWithMicrosoft()
        case .appPassword:
            try? await setup.submit()
        default:
            if isSameAsIncoming { setup.smtpPassword = setup.imapPassword }
            try? await setup.submit()
        }
        guard current == generation else { return }
        switch setup.status {
        case .connected(let accountID):
            let id = AccountID(accountID)
            if !addedAccountIDs.contains(id) {
                addedAccountIDs.append(id)
                onAccountAdded?(id)
            }
            phase = .connected(email: setup.lastConnectedEmail ?? email)
        case .failed(let message):
            phase = .failed(message)
        default:
            phase = .route(route)
        }
    }

    /// The session under this page was replaced (adding the first account brings a new runtime,
    /// on the iPhone as soon as the account is stored, while its first check still runs): the
    /// page stays where it is, and what comes next works on the new session.
    public func adopt(_ newSetup: AccountSetupViewModel) {
        guard newSetup !== setup else { return }
        let old = setup
        setup = newSetup
        // The page's fields now show the new session's setup: what was typed on them goes along,
        // so a check under way doesn't show empty fields, and a retry after it has them.
        let onRoute: Bool = switch phase {
        case .route, .connecting, .failed: route != nil
        case .enterEmail, .detecting, .connected: false
        }
        guard onRoute, let route else { return }
        let typedName = old.displayName.trimmingCharacters(in: .whitespacesAndNewlines)
        let name = !typedName.isEmpty ? typedName
            : DeviceOwnerName.current.isEmpty ? Self.addressName(email) : DeviceOwnerName.current
        newSetup.prepare(route: route, email: email, displayName: name)
        newSetup.username = old.username
        newSetup.imapHost = old.imapHost
        newSetup.imapPort = old.imapPort
        newSetup.smtpHost = old.smtpHost
        newSetup.smtpPort = old.smtpPort
        newSetup.imapPassword = old.imapPassword
        newSetup.smtpPassword = old.smtpPassword
        newSetup.appPassword = old.appPassword
        newSetup.appPasswordSignInAddress = old.appPasswordSignInAddress
    }

    /// False while an add is being verified: the address can't change under
    /// it. A browser sign-in still waiting can be left (it is cancelled).
    public var canUseDifferentEmail: Bool { !setup.isSubmitting }

    /// Back to the address field; cancels a lookup or a sign-in in flight.
    /// Refused while an add is being verified.
    public func useDifferentEmail() {
        guard canUseDifferentEmail else { return }
        generation += 1
        setup.cancelGoogleSignIn()
        setup.cancelMicrosoftSignIn()
        setup.clearProviderChoice()
        route = nil
        isServerSettingsExpanded = false
        phase = .enterEmail
    }

    /// After an add: a clean form for the next address.
    public func addAnother() {
        generation += 1
        setup.resetForNewAccount()
        email = ""
        provider = nil
        route = nil
        isServerSettingsExpanded = false
        isSameAsIncoming = true
        phase = .enterEmail
    }

    private var isFailedWithoutRoute: Bool {
        if case .failed = phase { return route == nil }
        return false
    }

    private static func addressName(_ address: String) -> String {
        String(address.trimmingCharacters(in: .whitespacesAndNewlines).prefix { $0 != "@" })
    }

    /// The trimmed address when it has a name, one "@" and a dotted domain.
    static func parse(_ value: String) -> String? {
        let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, !trimmed.contains(where: \.isWhitespace) else { return nil }
        let parts = trimmed.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty else { return nil }
        let domain = parts[1]
        let labels = domain.split(separator: ".", omittingEmptySubsequences: false)
        guard labels.count >= 2, labels.allSatisfy({ !$0.isEmpty }) else { return nil }
        return trimmed
    }
}
