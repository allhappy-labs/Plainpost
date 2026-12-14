import Combine
import PlainpostAccounts
import PlainpostCore
import SwiftUI

/// Sign In Again for a Gmail or Outlook account on the Sync Node that the Node can no longer sign
/// in to (its app password or grant was revoked), on iPhone and Mac. A Gmail account takes a new
/// app password the user enters; an Outlook account a Microsoft sign-in the host runs with the
/// Node's client. The host hands either to the Node (`NodeAccountMove.signNodeInAgain`); the
/// Node checks the address, replaces the credential and syncs the account again. One account at
/// a time.
@MainActor
public final class SyncNodeSignInAgainModel: ObservableObject {
    public enum Outcome: Equatable, Sendable {
        /// The Node took the new sign-in.
        case signedIn
        /// What happened and what to do, and a code to report.
        case failed(String, code: String? = nil)
        /// The Node took the Gmail app password, but this device couldn't keep it, so it can't
        /// sync the account while the Node is away (#102): what happened, and a code to report.
        case signedInNotKeptHere(String, code: String? = nil)

        /// The Node is signed in again (with or without this device's own copy).
        public var isSignedIn: Bool {
            switch self {
            case .signedIn, .signedInNotKeptHere: true
            case .failed: false
            }
        }
    }

    /// The address being signed in again, as `key` spells it.
    @Published public private(set) var signingIn: String?
    /// Each address's last outcome, so the page says what happened.
    @Published public private(set) var outcomes: [String: Outcome] = [:]
    /// Signs the account with this address in again, with the Gmail app password the user
    /// entered (nil for Outlook); the host sets it, since it owns the Node session and the
    /// Microsoft sign-in.
    public var signIn: @MainActor (_ email: String, _ appPassword: String?) async -> Outcome

    public init(signIn: @escaping @MainActor (_ email: String, _ appPassword: String?) async -> Outcome) {
        self.signIn = signIn
    }

    /// Signs `email` in again, then reads the Node's account list, so every page showing
    /// "Needs sign-in" (the Mailboxes sections too) follows.
    public func signInAgain(_ email: String, appPassword: String? = nil, nodeAccounts: SyncNodeAccountsModel?) async {
        guard signingIn == nil else { return }
        let key = Self.key(email)
        signingIn = key
        outcomes[key] = nil
        let outcome = await signIn(email, appPassword)
        outcomes[key] = outcome
        signingIn = nil
        if outcome.isSignedIn { await nodeAccounts?.refresh() }
    }

    public func outcome(for email: String) -> Outcome? { outcomes[Self.key(email)] }
    public func isSigningIn(_ email: String) -> Bool { signingIn == Self.key(email) }

    /// An address as the Node's list and the device's accounts are matched.
    nonisolated static func key(_ address: String) -> String {
        address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }
}

/// A Sync Node account page's rows for what the Node says of the account, when it needs
/// something: its state in the Sync Node page's words (a warning status), and Sign In Again
/// where that fixes it, in one action row.
struct SyncNodeAccountHealthRows: View {
    let email: String
    @ObservedObject var nodeAccounts: SyncNodeAccountsModel
    let signInAgain: SyncNodeSignInAgainModel?

    var body: some View {
        if let row = nodeAccounts.row(for: email), row.health.needsAttention, row.health != .stillSyncing {
            let offersSignIn = row.offersSignInAgain && signInAgain != nil
            let leading = VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                FormStatus(.attention, row.health.title)
                    .accessibilityIdentifier("account.sync-node.health")
                Text(offersSignIn ? AccountSignInPresenter.nodeSignInAgainDetail(isGmail: row.isGmail) : row.health.detail)
                    .font(PlainpostTokens.Typography.caption)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
                // The Node's generic cause speaks of the old password; the line above says what to do.
                if !offersSignIn, let cause = row.cause {
                    Text(cause)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            if let signInAgain {
                SyncNodeSignInAgainControl(email: email, nodeAccounts: nodeAccounts, model: signInAgain) { leading }
            } else {
                leading
            }
        } else if let signInAgain {
            SyncNodeSignInAgainControl(email: email, nodeAccounts: nodeAccounts, model: signInAgain)
        }
    }
}

/// The Sign In Again button for one Node account, with its progress and outcome: a kit action
/// row (`leading` the account's state, the button trailing on the Mac, a row of its own on the
/// iPhone), then the outcome as a status row. The button shows only while the Node can't sign
/// in to that Gmail or Outlook account and the host can sign it in again. A Gmail account's
/// button is "Use an App Password…", which opens the app-password sheet.
struct SyncNodeSignInAgainControl<Leading: View>: View {
    let email: String
    @ObservedObject var nodeAccounts: SyncNodeAccountsModel
    @ObservedObject var model: SyncNodeSignInAgainModel
    private let leading: Leading
    @State private var showsAppPasswordSheet = false

    init(
        email: String, nodeAccounts: SyncNodeAccountsModel, model: SyncNodeSignInAgainModel,
        @ViewBuilder leading: () -> Leading
    ) {
        self.email = email
        self.nodeAccounts = nodeAccounts
        self.model = model
        self.leading = leading()
    }

    var body: some View {
        let row = nodeAccounts.row(for: email)
        let offers = row?.offersSignInAgain == true
        if offers || Leading.self != EmptyView.self {
            FormActionRow {
                leading
            } secondary: {
                EmptyView()
            } primary: {
                if let row, offers {
                    let working = model.isSigningIn(email) && !showsAppPasswordSheet
                    FormButton(working ? "Signing In…" : AccountSignInPresenter.nodeSignInAgainTitle(isGmail: row.isGmail),
                               role: .primary, isWorking: working, identifier: "sync-node.account.\(email).sign-in-again") {
                        if row.isGmail {
                            showsAppPasswordSheet = true
                        } else {
                            Task { await model.signInAgain(email, nodeAccounts: nodeAccounts) }
                        }
                    }
                    .disabled(model.signingIn != nil)
                    .sheet(isPresented: $showsAppPasswordSheet) {
                        SyncNodeAppPasswordSheet(email: email, nodeAccounts: nodeAccounts, model: model) {
                            showsAppPasswordSheet = false
                        }
                    }
                }
            }
        }
        // A failed app password is shown in its sheet while that's open.
        if !showsAppPasswordSheet, case let .failed(message, code)? = model.outcome(for: email) {
            SyncNodeSignInAgainFailure(email: email, message: message, code: code)
        } else if model.outcome(for: email)?.isSignedIn == true {
            FormStatus(.ok, "\(NodeWording.current.yourNameCapitalized) is signed in again")
                .accessibilityIdentifier("sync-node.account.\(email).sign-in-again.done")
            if case let .signedInNotKeptHere(message, code)? = model.outcome(for: email) {
                SyncNodeSignInAgainFailure(email: email, message: message, code: code)
            }
        }
    }
}

extension SyncNodeSignInAgainControl where Leading == EmptyView {
    /// The button and outcome alone, under rows of the caller's own.
    init(email: String, nodeAccounts: SyncNodeAccountsModel, model: SyncNodeSignInAgainModel) {
        self.init(email: email, nodeAccounts: nodeAccounts, model: model) { EmptyView() }
    }
}

/// Why Sign In Again failed, and a code to report.
struct SyncNodeSignInAgainFailure: View {
    let email: String
    let message: String
    let code: String?

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            FormStatus(.attention, message)
                .accessibilityIdentifier("sync-node.account.\(email).sign-in-again.message")
            if let code {
                SyncNodeProblemCode(code: code)
            }
        }
    }
}

/// "Details: <code>", selectable, for a problem's report.
struct SyncNodeProblemCode: View {
    let code: String

    var body: some View {
        Text("Details: \(code)")
            .font(PlainpostTokens.Typography.caption.monospaced())
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .textSelection(.enabled)
    }
}

/// "Use an App Password" for a Gmail account the Sync Node can't sign in to: Google's app-password
/// steps, the field, Cancel and Sign In. Sign In hands the password to the Node, which checks it
/// with Gmail; the sheet closes once the Node took it, and a problem stays in the sheet.
struct SyncNodeAppPasswordSheet: View {
    let email: String
    @ObservedObject var nodeAccounts: SyncNodeAccountsModel
    @ObservedObject var model: SyncNodeSignInAgainModel
    let close: () -> Void
    @State private var password = ""

    private var isWorking: Bool { model.isSigningIn(email) }
    private var canSignIn: Bool {
        !isWorking && MailProviderProfile.gmail.isValidAppPassword(MailProviderProfile.gmail.normalizedAppPassword(password))
    }

    var body: some View {
        FormSheet(
            AccountSignInPresenter.switchSheetTitle,
            cancel: .cancel(isEnabled: !isWorking, action: close),
            confirm: FormSheetAction(
                isWorking ? AccountSignInPresenter.nodeAppPasswordWorkingTitle : AccountSignInPresenter.nodeAppPasswordButtonTitle,
                isEnabled: canSignIn, isWorking: isWorking, identifier: "sync-node.account.app-password.sign-in"
            ) {
                Task {
                    await model.signInAgain(email, appPassword: password, nodeAccounts: nodeAccounts)
                    if model.outcome(for: email)?.isSignedIn == true { close() }
                }
            },
            macWidth: 520, macHeight: 600
        ) {
            FormSection(footer: AccountSignInPresenter.nodeAppPasswordLead()) {}
            AppPasswordGuideFormSections(
                guide: MailProviderCatalog.googleGuide, password: $password, signInAddress: .constant(""),
                isBusy: isWorking, identifier: "sync-node.account.app-password")
            if !isWorking, case let .failed(message, code)? = model.outcome(for: email) {
                FormSection {
                    SyncNodeSignInAgainFailure(email: email, message: message, code: code)
                }
            }
        }
        .interactiveDismissDisabled(isWorking)
    }
}
