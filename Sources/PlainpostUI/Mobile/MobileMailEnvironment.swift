#if os(iOS)
import Combine
import PlainpostCore
import SwiftUI

/// One piece of sync work the host app runs itself, for the Mailboxes Activity section.
public struct MobileHostActivity: Equatable, Identifiable, Sendable {
    public enum Kind: Equatable, Sendable { case syncing, failed }
    public let kind: Kind
    public let accountTitle: String
    public let detail: String?
    public let fraction: Double?
    public var id: String { kind == .failed ? "host-sync-failure" : "host-sync" }

    public init(kind: Kind, accountTitle: String, detail: String? = nil, fraction: Double? = nil) {
        self.kind = kind
        self.accountTitle = accountTitle
        self.detail = detail
        self.fraction = fraction
    }
}

/// What the iPhone shell needs from the app that hosts it: the account menu, a status line
/// and the app's own sync. The app owns one, keeps its published
/// values current and sets its actions; the shell reads it and calls them.
@MainActor
public final class MobileMailEnvironment: ObservableObject {
    /// A status line the host must keep on screen: a held account switch, a released failed
    /// send, a deferred notification open.
    @Published public var banner: AnyView?
    /// A passing line shown above the toolbar until dismissed (a notification whose message
    /// is gone).
    @Published public var notice: String?
    /// The selected account's address, shown read-only in Compose's From row when there's more
    /// than one account. Nil when there's only one (F7).
    @Published public var fromAddress: String?
    /// Why the account is read-only, when it is: the line a mailbox list and Compose show.
    /// Nil while it's writable, or when the host can't say (the shell then says so generically).
    @Published public var readOnlyReason: MobileReadOnlyReason?
    /// The host's own sync, running or failed, listed in the Mailboxes Activity section.
    @Published public var hostActivities: [MobileHostActivity] = []
    /// Pull to refresh: the host's sync, awaited. A sync already running is joined.
    public var syncAction: @MainActor () async -> Void = {}
    /// Retry after the host's sync failed: the sync restarted, even when one is still running
    /// (its wait may never end while offline), and awaited. Nil falls back to `syncAction`.
    public var retryAction: (@MainActor () async -> Void)?
    /// Set by the shell: waits for the mail actions already on their way to the core (a request
    /// answered in milliseconds). The host awaits it before it replaces the runtime, so none is cut
    /// off with the old one. Nothing waits for an undo window: the core holds the change.
    public internal(set) var settleStartedActions: @MainActor () async -> Void = {}
    /// Set by the shell: shows a notification's message in All Inboxes, or All Inboxes itself
    /// for nil, in the session already on screen. False when the shell is gone, and the host
    /// must open it another way.
    public internal(set) var openNotificationMessage: @MainActor (String?) -> Bool = { _ in false }

    /// The iPhone's onboarding: it outlives a runtime replaced mid-way.
    public let onboarding: OnboardingModel
    /// The session the cover's pages work on; nil until the shell shows.
    @Published var onboardingSession: MailSession?
    private let accounts = AccountsReader()

    private final class AccountsReader {
        var read: (@MainActor () throws -> Bool)?
    }
    private struct AccountsNotKnown: Error {}

    public init() {
        let accounts = accounts
        onboarding = OnboardingModel(
            defaults: .standard,
            // No session yet is "not known", never "no accounts".
            hasAccounts: {
                guard let read = accounts.read else { throw AccountsNotKnown() }
                return try read()
            },
            steps: OnboardingModel.iPhoneSteps(mailClientEntitled: MobileMailClientEntitlement.isGranted)
        )
    }

    /// The shell's session, once it shows: the gate can read the accounts.
    func attachOnboarding(to session: MailSession) {
        accounts.read = { [weak session] in
            guard let read = session?.mailAccountsExist else { throw AccountsNotKnown() }
            return try read()
        }
        if let onboardingSession, onboardingSession !== session { onboarding.runtimeReplaced() }
        onboardingSession = session
        onboarding.start()
    }

    public func sync() async {
        await syncAction()
    }

    public func retrySync() async {
        await (retryAction ?? syncAction)()
    }
}

/// Whether this build carries Apple's `com.apple.developer.mail-client` entitlement: set by the
/// `PLAINPOST_MAIL_CLIENT_ENTITLED` build setting, through Info.plist.
public enum MobileMailClientEntitlement {
    public static var isGranted: Bool {
        #if DEBUG
        if ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_MAIL_CLIENT_ENTITLED"] == "1" { return true }
        #endif
        return Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_MAIL_CLIENT_ENTITLED") as? String == "YES"
    }
}
#endif
