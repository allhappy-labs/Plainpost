#if DEBUG
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import SwiftUI

/// DEBUG: onboarding's Add your email in a given state, over a scripted setup that never reaches
/// a server, so every state can be seen and captured without an account. The iPhone app opens it
/// with `PLAINPOST_SETUP_PREVIEW=<scenario>`, the seeded Mac app with the same variable.
public enum OnboardingSetupPreviewScenario: String, CaseIterable, Sendable {
    case welcome, picker
    case gmail, gmailGuide = "gmail-guide", gmailConnecting = "gmail-connecting", gmailError = "gmail-error"
    case gmailReady = "gmail-ready"
    /// Google's guide over a check that never ends, whose session is replaced once the check runs,
    /// as the iPhone's runtime is when the first account is stored (`testPasswordStaysWhileChecked`).
    case gmailCheckSwap = "gmail-check-swap"
    case microsoft, microsoftWaiting = "microsoft-waiting", microsoftError = "microsoft-error"
    case other, otherDetecting = "other-detecting", icloudGuide = "icloud-guide"
    case password, passwordError = "password-error", serverSettings = "server-settings"

    public static let environmentKey = "PLAINPOST_SETUP_PREVIEW"

    /// The scenario this launch asked for.
    public static var requested: OnboardingSetupPreviewScenario? {
        ProcessInfo.processInfo.environment[environmentKey].flatMap(Self.init(rawValue:))
    }

    static let longGmail = "alexandra.whitfield-jones@gmail.com"
    static let outlook = "alexandra.whitfield@outlook.com"
    static let name = "Alexandra Whitfield"

    /// `PLAINPOST_SETUP_PREVIEW_TYPED=1`: the checking and failed states stop at the guide, for a
    /// test to type the password and press Connect as a person does.
    static var typesPassword: Bool { ProcessInfo.processInfo.environment["PLAINPOST_SETUP_PREVIEW_TYPED"] == "1" }

    var setupMode: ScriptedSetup.Mode {
        switch self {
        case .gmailConnecting, .gmailCheckSwap: .hang
        case .gmailError, .passwordError: .fail
        default: .succeed
        }
    }

    var microsoftMode: ScriptedSetup.Mode {
        self == .microsoftWaiting ? .hang : .fail
    }

    /// Takes the page to this scenario's state, as a person would.
    @MainActor
    func drive(_ model: EmailFirstSetupModel) async {
        switch self {
        case .welcome, .picker:
            return
        case .gmail, .gmailGuide, .gmailConnecting, .gmailError, .gmailReady, .gmailCheckSwap:
            model.choose(.google)
            model.email = Self.longGmail
            guard self != .gmail else { return }
            await model.continueWithEmail()
            model.setup.displayName = Self.name
            guard self != .gmailGuide, self != .gmailCheckSwap else { return }
            if Self.typesPassword, self == .gmailConnecting || self == .gmailError { return }
            model.setup.appPassword = "abcd efgh ijkl mnop"
            await model.connect()
        case .microsoft, .microsoftWaiting, .microsoftError:
            model.choose(.microsoft)
            model.email = Self.outlook
            model.typedName = Self.name
            guard self != .microsoft else { return }
            await model.continueWithEmail()
            await model.connect()
        case .other:
            model.choose(.other)
            model.email = "alex@studio-whitfield.co"
        case .otherDetecting:
            model.choose(.other)
            model.email = "alex@studio-whitfield.co"
            await model.continueWithEmail()
        case .icloudGuide:
            model.choose(.other)
            model.email = "alex.whitfield@icloud.com"
            await model.continueWithEmail()
        case .password, .passwordError:
            model.choose(.other)
            model.email = "alex@whitfield.studio"
            await model.continueWithEmail()
            guard self == .passwordError else { return }
            model.setup.imapPassword = "not-the-password"
            await model.connect()
        case .serverSettings:
            model.choose(.other)
            model.email = "alex@unknown-host.example"
            await model.continueWithEmail()
        }
    }
}

/// The detector the preview answers from: no DNS, no network.
struct ScriptedDetector: ProviderDetecting {
    func route(for email: EmailAddress) async -> MailSetupRoute {
        let domain = email.rawValue.split(separator: "@").last.map(String.init)?.lowercased() ?? ""
        if domain == "studio-whitfield.co" {
            try? await Task.sleep(for: .seconds(3600))
        }
        if domain == "icloud.com" { return .appPassword(MailProviderCatalog.icloudGuide(customDomain: false)) }
        if let known = MailProviderCatalog.consumerRoute(forDomain: domain) { return known }
        if domain == "whitfield.studio" {
            return .password(
                MailServerSettings(
                    imap: MailServerEndpoint(host: "imap.purelymail.com", port: 993, security: .ssl),
                    smtp: MailServerEndpoint(host: "smtp.purelymail.com", port: 465, security: .ssl),
                    username: .emailAddress),
                providerName: "Purelymail")
        }
        return .serverSettings(prefill: .guess(domain: domain), note: nil)
    }
}

/// A setup that waits forever, fails, or adds the account without storing anything.
struct ScriptedSetup: AccountSetupHandling {
    enum Mode: Sendable { case hang, fail, succeed }
    struct Failure: Error {}
    let mode: Mode

    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        switch mode {
        case .hang:
            try await Task.sleep(for: .seconds(3600))
            throw Failure()
        case .fail:
            try await Task.sleep(for: .milliseconds(300))
            throw Failure()
        case .succeed:
            try await Task.sleep(for: .milliseconds(300))
            return AccountSetupResult(
                account: Account(
                    id: AccountID("acc_setup_preview"), displayName: request.displayName, email: request.email,
                    imapHost: request.imapHost, imapPort: request.imapPort,
                    smtpHost: request.smtpHost, smtpPort: request.smtpPort),
                imapVerified: true, smtpVerified: true)
        }
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}

/// Onboarding's real pages on the preview's setup, opened at Add your email and driven to the
/// scenario's state.
public struct OnboardingSetupPreview: View {
    private let scenario: OnboardingSetupPreviewScenario
    @StateObject private var onboarding: OnboardingModel
    /// Replaced mid-check in `gmailCheckSwap`, as the iPhone's runtime replaces its own.
    @State private var accountSetup: AccountSetupViewModel
    @StateObject private var aiSettings = AIProviderSettingsViewModel.preview()
    @StateObject private var notificationPermission = NotificationPermissionModel()
    private let splits = InboxSplitsModel()

    public init(scenario: OnboardingSetupPreviewScenario) {
        self.scenario = scenario
        let defaults = UserDefaults(suiteName: "Plainpost.setupPreview") ?? .standard
        defaults.removeObject(forKey: OnboardingModel.completedKey)
        if scenario == .welcome {
            defaults.removeObject(forKey: OnboardingModel.stepKey)
        } else {
            defaults.set(OnboardingStep.addEmail.rawValue, forKey: OnboardingModel.stepKey)
        }
        #if os(iOS)
        let steps = OnboardingModel.iPhoneSteps(mailClientEntitled: false)
        #else
        let steps = OnboardingModel.macSteps
        #endif
        let model = OnboardingModel(defaults: defaults, hasAccounts: { false }, steps: steps)
        model.start()
        _onboarding = StateObject(wrappedValue: model)
        let microsoftMode = scenario.microsoftMode
        _accountSetup = State(initialValue: AccountSetupViewModel(
            setup: ScriptedSetup(mode: scenario.setupMode),
            microsoftAuthorization: { _ in
                switch microsoftMode {
                case .hang:
                    try await Task.sleep(for: .seconds(3600))
                    throw CancellationError()
                case .fail, .succeed:
                    try await Task.sleep(for: .milliseconds(300))
                    throw GmailOAuthAuthorizer.Error.invalidCallback
                }
            }))
    }

    public var body: some View {
        OnboardingView(
            model: onboarding,
            accountSetup: accountSetup,
            nodeAccountPage: nil,
            aiSettings: aiSettings,
            aiServices: nil,
            splits: splits,
            notificationPermission: notificationPermission,
            detector: ScriptedDetector(),
            debugSetupDriver: { [scenario] model in
                try? await Task.sleep(for: .milliseconds(400))
                await scenario.drive(model)
            }
        )
        .task {
            guard scenario == .gmailCheckSwap else { return }
            // Once the check runs, a new session takes over the page, as on the iPhone.
            while !accountSetup.isSubmitting {
                try? await Task.sleep(for: .milliseconds(100))
                if Task.isCancelled { return }
            }
            try? await Task.sleep(for: .milliseconds(800))
            accountSetup = AccountSetupViewModel(setup: ScriptedSetup(mode: .hang))
        }
    }
}
#endif
