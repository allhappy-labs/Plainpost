import SwiftUI

/// The hosted sign-in sheet's content, one view for both apps (email-passkey sign-in design §8): Sign in with
/// Apple, Continue with email, Sign in with a passkey, in that order; then the code, the no-account question and
/// the passkey offer. The shells present it (the iPhone's turn-on and "Needs Plainpost Sync" sheets, the Mac's
/// turn-on window and Settings) and close it when the model finishes. Platform tweaks only: the software
/// keyboard's one-time-code field on iPhone, Return to submit on the Mac. Where the platform has AutoFill-assisted
/// passkey requests (the iPhone) the email field is a user-name field and the system suggests passkeys on it while
/// it is shown (`HostedSignInModel.beginPasskeyAutoFill`, #99).
public struct HostedSignInView: View {
    @ObservedObject var model: HostedSignInModel
    /// The header's close; off where the host has its own (the turn-on flow's Not now).
    var showsClose = true
    @FocusState private var focused: Bool

    public init(model: HostedSignInModel, showsClose: Bool = true) {
        self.model = model
        self.showsClose = showsClose
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: title, close: showsClose ? { model.cancel() } : nil, identifier: "hosted-sign-in.header")
            switch model.step {
            case .choose, .methods, .stepUp, .done:
                choose
            case .code:
                codeEntry
            case .noAccount:
                noAccount
            case .offerPasskey:
                offerPasskey
            }
            // At the code the address it went to has its own line.
            if let message = model.message, !(model.step == .code && message == HostedSignInFlow.message(HostedSignInCopy.sentCode, address: model.sentTo)) {
                StatusMessage(HostedSignInFlow.isNotice(message) ? .info : .error, message)
                    .accessibilityIdentifier("hosted-sign-in.message")
            }
        }
        .disabled(model.working)
        .accessibilityIdentifier("hosted-sign-in")
    }

    private var title: String {
        switch model.step {
        case .code: HostedSignInCopy.codeTitle
        case .offerPasskey: HostedSignInCopy.offerPasskeyTitle
        default: model.purpose == .signIn ? HostedSignInCopy.title : HostedSignInCopy.stepUpTitle
        }
    }

    private var choose: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            if model.purpose == .signIn {
                Text(HostedSignInCopy.intro)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
            Button { Task { await model.signInWithApple() } } label: {
                Label(HostedSignInCopy.signInWithApple, systemImage: "applelogo").frame(maxWidth: .infinity)
            }
            .buttonStyle(.plainpost(.primary))
            .accessibilityIdentifier("hosted-sign-in.apple")
            if model.offersPasskey {
                Button { Task { await model.signInWithPasskey() } } label: {
                    Label(HostedSignInCopy.signInWithPasskey, systemImage: "person.badge.key").frame(maxWidth: .infinity)
                }
                .buttonStyle(.plainpost(.secondary))
                .accessibilityIdentifier("hosted-sign-in.passkey")
            }
            if model.offersEmail {
                PlainpostTextField(
                    HostedSignInCopy.emailPlaceholder, text: $model.address, kind: model.offersPasskeyAutoFill ? .signInEmail : .email,
                    identifier: "hosted-sign-in.address", onSubmit: { Task { await model.continueWithEmail() } })
                    .onAppear { model.beginPasskeyAutoFill() }
                    .onDisappear { model.endPasskeyAutoFill() }
                Button { Task { await model.continueWithEmail() } } label: {
                    Text(HostedSignInCopy.continueWithEmail).frame(maxWidth: .infinity)
                }
                .buttonStyle(.plainpost(.secondary))
                .disabled(model.address.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                .accessibilityIdentifier("hosted-sign-in.email")
            }
        }
    }

    private var codeEntry: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            if let sentTo = model.sentTo {
                Text(HostedSignInCopy.enterCode(sentTo: sentTo))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityIdentifier("hosted-sign-in.sent-to")
            }
            PlainpostTextField(
                HostedSignInCopy.codePlaceholder, text: $model.code, kind: .oneTimeCode, focus: $focused,
                identifier: "hosted-sign-in.code", onSubmit: { Task { await model.submitCode() } })
            ActionButtonRow {
                Button(HostedSignInCopy.newCode) { Task { await model.sendNewCode() } }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityLabel(HostedSignInCopy.sendNewCode)
                    .accessibilityIdentifier("hosted-sign-in.send-new")
            } primary: {
                Button(HostedSignInCopy.verify) { Task { await model.submitCode() } }
                    .buttonStyle(.plainpost(.primary))
                    .keyboardShortcut(.defaultAction)
                    .disabled(model.code.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    .accessibilityIdentifier("hosted-sign-in.verify")
            }
            Button(HostedSignInCopy.useAnotherWay) { model.useAnotherWay() }
                .buttonStyle(.plainpost(.link, size: .inline))
                .accessibilityIdentifier("hosted-sign-in.another-way")
        }
        .onAppear { focused = true }
    }

    private var noAccount: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Text(HostedSignInCopy.noAccountDetail)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            Button { Task { await model.createAccount() } } label: {
                Text(HostedSignInCopy.createAccount).frame(maxWidth: .infinity)
            }
            .buttonStyle(.plainpost(.primary))
            .accessibilityIdentifier("hosted-sign-in.create")
            Button { Task { await model.signInWithApple() } } label: {
                Label(HostedSignInCopy.signInWithAppleInstead, systemImage: "applelogo").frame(maxWidth: .infinity)
            }
            .buttonStyle(.plainpost(.secondary))
            .accessibilityIdentifier("hosted-sign-in.apple-instead")
            Button(HostedSignInCopy.useAnotherWay) { model.useAnotherWay() }
                .buttonStyle(.plainpost(.link, size: .inline))
        }
    }

    private var offerPasskey: some View {
        ActionButtonRow {
            Button(HostedSignInCopy.notNow) { model.skipPasskey() }
                .buttonStyle(.plainpost(.secondary))
                .accessibilityIdentifier("hosted-sign-in.not-now")
        } primary: {
            Button(HostedSignInCopy.addPasskey) { Task { await model.addPasskey() } }
                .buttonStyle(.plainpost(.primary))
                .keyboardShortcut(.defaultAction)
                .accessibilityIdentifier("hosted-sign-in.add-passkey")
        }
    }
}
