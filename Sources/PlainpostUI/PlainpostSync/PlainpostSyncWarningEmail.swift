import Combine
import PlainpostAccountRuntime
import SwiftUI

/// The address Plainpost Sync warns before an erase (spec §9.5, P2-13): the turn-on step and
/// Settings' row share this. Central holds it, so the model asks Central alone, and with no Central
/// or no mail sender behind it nothing shows. Never on your own server, which has no Central.
@MainActor
public final class PlainpostSyncWarningEmailModel: ObservableObject {
    public enum Phase: Equatable, Sendable {
        case enter
        case code
    }

    /// Nil: nothing to offer.
    @Published public private(set) var email: HostedEmail?
    @Published public private(set) var phase: Phase = .enter
    @Published public var address = ""
    @Published public var code = ""
    @Published public private(set) var message: String?
    @Published public private(set) var working = false
    /// Settings: Change is open.
    @Published public private(set) var isChanging = false
    /// The other accounts on this device, for the field's menu.
    @Published public private(set) var others: [String] = []

    private let central: @MainActor () -> (any HostedCentralServing)?
    private let candidates: @MainActor () -> [String]
    /// The shared sign-in sheet: a fresh strong sign-in (Apple or a passkey) when Central answers
    /// `recent_sign_in_required` (the warning address needs a strong session, §5), signing in again when the
    /// session ended. Bound to `account`, the account signed in when the change started (review B1).
    private let signIn: HostedSignInGate.SignIn
    private let account: @MainActor () async -> HostedSignInAccount?

    init(
        central: @escaping @MainActor () -> (any HostedCentralServing)?, candidates: @escaping @MainActor () -> [String],
        signIn: @escaping HostedSignInGate.SignIn = { _, _ in .cancelled }, account: @escaping @MainActor () async -> HostedSignInAccount? = { nil }
    ) {
        self.central = central
        self.candidates = candidates
        self.signIn = signIn
        self.account = account
    }

    /// The request, and once more after signing in when Central asks for it, on the same account.
    private func steppingUp<T>(_ request: () async throws -> T) async throws -> T {
        let account = await account()
        return try await HostedSignInGate.run(account: account, signIn: signIn, request)
    }

    public var isOffered: Bool { email != nil }
    /// The turn-on step has something to ask.
    public var needsAsking: Bool { email?.state == HostedEmail.State.none || email?.state == .pending }
    public var hasAddress: Bool { email?.state == .verified || email?.state == .undeliverable }
    public var codeSentTo: String? { email?.pendingAddress }

    /// What Settings' row says.
    public var rowText: String {
        guard let email, hasAddress, let current = email.address else { return PlainpostSyncCopy.warningEmailAdd }
        return email.state == .undeliverable ? PlainpostSyncCopy.warningEmailUndeliverable(address: current) : PlainpostSyncCopy.warningEmailRow(address: current)
    }

    /// Reads Central's answer. Without a session it asks nothing: it never prompts for a sign-in
    /// on its own, and the row stays away until there is one.
    public func load() async {
        guard let central = central(), await central.hasSession() else {
            apply(nil)
            return
        }
        guard let status = try? await central.status() else { return }
        apply(status.email)
    }

    /// What a status read said. A code on its way opens at the code.
    public func apply(_ next: HostedEmail?) {
        email = next
        if next?.pendingAddress != nil {
            phase = .code
        } else if phase == .code {
            phase = .enter
        }
        fillAddress()
    }

    /// Prefills the first account on this device, and keeps anything typed.
    private func fillAddress() {
        var seen = Set<String>()
        let unique = candidates().filter { seen.insert($0).inserted }
        if address.isEmpty, !hasAddress, let first = unique.first { address = first }
        others = unique.filter { $0 != address }
    }

    public func startChange() {
        isChanging = true
        phase = .enter
        address = ""
        message = nil
    }

    public func cancelChange() {
        isChanging = false
        phase = .enter
        address = ""
        code = ""
        message = nil
    }

    public func sendCode() async {
        let value = address.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !working, !value.isEmpty, let central = central() else { return }
        working = true
        defer { working = false }
        message = nil
        do {
            let answer = try await steppingUp { try await central.beginEmail(address: value) }
            email = answer
            code = ""
            if answer.state == .verified, answer.pendingAddress == nil {
                // The address this session's email sign-in just proved: no second code (§8).
                address = ""
                phase = .enter
                isChanging = false
            } else {
                address = value
                phase = .code
            }
        } catch {
            fail(error)
        }
    }

    /// True once the code was right.
    @discardableResult
    public func verify() async -> Bool {
        let value = code.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !working, !value.isEmpty, let central = central() else { return false }
        working = true
        defer { working = false }
        message = nil
        do {
            email = try await steppingUp { try await central.verifyEmail(code: value) }
            code = ""
            address = ""
            phase = .enter
            isChanging = false
            return true
        } catch {
            fail(error)
            return false
        }
    }

    /// Back to the address, for a new code.
    public func sendNew() {
        phase = .enter
        code = ""
        message = nil
        if address.isEmpty, let pending = email?.pendingAddress { address = pending }
    }

    public func remove() async {
        guard !working, let central = central() else { return }
        working = true
        defer { working = false }
        message = nil
        do {
            try await steppingUp { try await central.deleteEmail() }
            email = HostedEmail(state: .none, address: nil, pendingAddress: nil)
            address = ""
            code = ""
            phase = .enter
            isChanging = false
        } catch {
            fail(error)
        }
    }

    private func fail(_ error: any Error) {
        if let notice = HostedSignInGate.notice(for: error) {
            message = notice
            return
        }
        if case HostedCentralError.signInRequired = error {
            // Signed out, or the session was revoked and its refresh refused, and the sheet closed (review S4).
            message = HostedSignInCopy.signInAgain
            return
        }
        guard case HostedCentralError.refused(let refusal) = error else {
            message = PlainpostSyncCopy.warningEmailTryLater
            return
        }
        switch refusal {
        case .emailInvalid: message = PlainpostSyncCopy.warningEmailInvalid
        case .emailCodeInvalid: message = PlainpostSyncCopy.warningEmailWrongCode
        case .emailCodeExpired: message = PlainpostSyncCopy.warningEmailExpiredCode
        case .recentSignInRequired: message = HostedSignInCopy.stepUp
        case .unauthenticated: message = HostedSignInCopy.signInAgain
        case .emailUnavailable:
            // Central's sender went away: there is nothing to offer any more.
            email = nil
        default: message = PlainpostSyncCopy.warningEmailTryLater
        }
    }
}

/// The address, or the code it was sent, with whatever else the place offers beside the button.
private struct PlainpostSyncWarningEmailForm<Secondary: View>: View {
    @ObservedObject var model: PlainpostSyncWarningEmailModel
    var verify: @MainActor () async -> Void
    @ViewBuilder var secondary: Secondary

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            switch model.phase {
            case .enter:
                HStack {
                    PlainpostTextField(
                        PlainpostSyncCopy.warningEmailField, text: $model.address, kind: .email,
                        identifier: "plainpost-sync.warning-email.address")
                    if !model.others.isEmpty {
                        Menu {
                            ForEach(model.others, id: \.self) { other in
                                Button(other) { model.address = other }
                            }
                        } label: {
                            Image(systemName: "chevron.down.circle")
                                .accessibilityLabel(PlainpostSyncCopy.warningEmailField)
                        }
                        .accessibilityIdentifier("plainpost-sync.warning-email.others")
                    }
                }
                ActionButtonRow {
                    secondary
                } primary: {
                    Button(PlainpostSyncCopy.warningEmailSendCode) { Task { await model.sendCode() } }
                        .buttonStyle(.plainpost(.primary))
                        .disabled(model.working || model.address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                        .accessibilityIdentifier("plainpost-sync.warning-email.send")
                }
            case .code:
                Text(PlainpostSyncCopy.warningEmailEnterCode(address: model.codeSentTo ?? model.address))
                PlainpostTextField(
                    PlainpostSyncCopy.warningEmailCodeField, text: $model.code, kind: .oneTimeCode,
                    identifier: "plainpost-sync.warning-email.code")
                ActionButtonRow {
                    secondary
                    Button(PlainpostSyncCopy.warningEmailNewCode) { model.sendNew() }
                        .buttonStyle(.plainpost(.secondary))
                        .accessibilityLabel(PlainpostSyncCopy.warningEmailSendNew)
                        .accessibilityIdentifier("plainpost-sync.warning-email.send-new")
                } primary: {
                    Button(PlainpostSyncCopy.warningEmailVerify) { Task { await verify() } }
                        .buttonStyle(.plainpost(.primary))
                        .disabled(model.working || model.code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                        .accessibilityIdentifier("plainpost-sync.warning-email.verify")
                }
            }
            if let message = model.message {
                StatusMessage(.error, message)
                    .accessibilityIdentifier("plainpost-sync.warning-email.message")
            }
        }
    }
}

/// The turn-on step. "Not now" goes on with the flow; if Central can't send after all, so does it.
struct PlainpostSyncWarningEmailScreen: View {
    @ObservedObject var sync: PlainpostSyncModel
    @ObservedObject private var model: PlainpostSyncWarningEmailModel

    init(sync: PlainpostSyncModel) {
        self.sync = sync
        model = sync.warningEmail
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: PlainpostSyncCopy.warningEmailTitle)
            Text(PlainpostSyncCopy.warningEmailExplanation)
            PlainpostSyncWarningEmailForm(model: model, verify: { await sync.verifyWarningEmail() }) {
                Button(PlainpostSyncCopy.notNow) { sync.skipWarningEmail() }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.warning-email.not-now")
            }
        }
        .onChange(of: model.isOffered) { _, offered in
            if !offered { sync.skipWarningEmail() }
        }
        .onChange(of: model.hasAddress) { _, verified in
            // Verified without a code (the address this session's email sign-in proved): the step is done.
            if verified { sync.skipWarningEmail() }
        }
    }
}

/// Settings' warning email: one section with the address (Change… and Remove), or None with
/// Add Email…; adding or changing it opens the address field, then the code, as kit rows.
struct PlainpostSyncWarningEmailRows: View {
    @ObservedObject var model: PlainpostSyncWarningEmailModel
    @State private var adding = false

    private var showsForm: Bool { adding || model.isChanging || model.phase == .code }

    var body: some View {
        if model.isOffered {
            FormSection(footer: PlainpostSyncCopy.warningEmailExplanation) {
                if showsForm {
                    form
                } else {
                    FormActionRow {
                        HStack(spacing: FormMetrics.rowSpacing) {
                            FormRowLabel(PlainpostSyncCopy.warningEmailLabel)
                            Spacer(minLength: 0)
                            Text(model.hasAddress ? (model.email?.address ?? "") : PlainpostSyncCopy.warningEmailNone)
                                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                                .lineLimit(1)
                                .truncationMode(.middle)
                        }
                        .accessibilityElement(children: .combine)
                        .accessibilityIdentifier("plainpost-sync.settings.warning-email")
                    } secondary: {
                        if model.hasAddress {
                            FormButton(PlainpostSyncCopy.warningEmailRemove, role: .destructive,
                                       identifier: "plainpost-sync.settings.warning-email-remove") { Task { await model.remove() } }
                        }
                    } primary: {
                        if model.hasAddress {
                            FormButton(PlainpostSyncCopy.warningEmailChangeButton,
                                       identifier: "plainpost-sync.settings.warning-email-change") { model.startChange() }
                        } else {
                            FormButton(PlainpostSyncCopy.warningEmailAddButton,
                                       identifier: "plainpost-sync.settings.warning-email-add") { adding = true }
                        }
                    }
                    if model.email?.state == .undeliverable {
                        FormStatus(.error, model.rowText)
                    }
                    if let message = model.message {
                        FormStatus(.error, message)
                    }
                }
            }
        }
    }

    @ViewBuilder private var form: some View {
        switch model.phase {
        case .enter:
            FormTextField(
                PlainpostSyncCopy.warningEmailField, text: $model.address, kind: .email,
                suggestions: model.others.map { FormSuggestion(id: $0, title: $0) },
                identifier: "plainpost-sync.warning-email.address")
            FormActionRow {
                cancel
            } primary: {
                FormButton(PlainpostSyncCopy.warningEmailSendCode, role: .primary, isWorking: model.working,
                           identifier: "plainpost-sync.warning-email.send") { Task { await model.sendCode() } }
                    .disabled(model.address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        case .code:
            FormStatus(.note, PlainpostSyncCopy.warningEmailEnterCode(address: model.codeSentTo ?? model.address))
            FormTextField(
                PlainpostSyncCopy.warningEmailCodeField, text: $model.code, kind: .oneTimeCode,
                identifier: "plainpost-sync.warning-email.code")
            FormActionRow {
                cancel
                FormButton(PlainpostSyncCopy.warningEmailNewCode, identifier: "plainpost-sync.warning-email.send-new") {
                    model.sendNew()
                }
                .accessibilityLabel(PlainpostSyncCopy.warningEmailSendNew)
            } primary: {
                FormButton(PlainpostSyncCopy.warningEmailVerify, role: .primary, isWorking: model.working,
                           identifier: "plainpost-sync.warning-email.verify") { Task { await verified() } }
                    .disabled(model.code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        if let message = model.message {
            FormStatus(.error, message)
                .accessibilityIdentifier("plainpost-sync.warning-email.message")
        }
    }

    private var cancel: some View {
        FormButton(PlainpostSyncCopy.cancel, identifier: "plainpost-sync.settings.warning-email-cancel") {
            adding = false
            model.cancelChange()
        }
    }

    private func verified() async {
        if await model.verify() { adding = false }
    }
}
