import PlainpostAccountRuntime
import SwiftUI

extension HostedSignInCopy {
    public static let methodsTitle = "Sign-in methods"
    public static let methodsFooter = "Any of these signs in to your Plainpost Sync account. Keep more than one, so losing one doesn’t lock you out."
    public static let appleMethod = "Sign in with Apple"
    public static let emailMethod = "Email code"
    public static let addAnotherPasskey = "Add a Passkey…"
    public static let linkApple = "Add Sign in with Apple…"
    public static let addEmail = "Add an Email Address…"
    public static let changeEmail = "Change Email Address…"
    public static let sendCode = "Send Code"
    public static let remove = "Remove"
    public static let cancelHold = "Remove This Passkey"
    public static let syncedPasskey = "Synced with iCloud Keychain"

    public static func added(_ date: Date) -> String { "Added \(date.formatted(date: .abbreviated, time: .omitted))" }
    public static func onHold(_ date: Date) -> String { "Usable from \(date.formatted(date: .abbreviated, time: .shortened))" }
    public static func lastUsed(_ date: Date) -> String { "Last used \(date.formatted(date: .abbreviated, time: .omitted))" }
    /// The recovery hold's banner (Q3).
    public static func holdBanner(name: String, until: Date) -> String {
        "“\(name)” was added after a sign-in with an email code. It can’t sign in until \(until.formatted(date: .abbreviated, time: .shortened)). If you didn’t add it, remove it now."
    }
}

/// Settings › Plainpost Sync › Sign-in methods, one view for both apps: the hold banner, the methods with Remove
/// (never on the last), and the ways to add one. Hidden when Central has no sign-in methods to show.
struct HostedSignInMethodsSection: View {
    @ObservedObject var model: HostedSignInMethodsModel

    var body: some View {
        if let methods = model.methods {
            FormSection(HostedSignInCopy.methodsTitle, footer: HostedSignInCopy.methodsFooter) {
                // Its own IDs: the held passkey's row below shares the passkey's.
                ForEach(model.heldPasskeys, id: \.holdRowID) { passkey in
                    FormActionRow {
                        FormStatus(.attention, HostedSignInCopy.holdBanner(name: passkey.name, until: passkey.holdUntil ?? Date()))
                    } secondary: {
                        EmptyView()
                    } primary: {
                        FormButton(HostedSignInCopy.cancelHold, role: .destructive,
                                   identifier: "hosted-sign-in-methods.cancel-hold.\(passkey.id)") { Task { await model.cancelHold(passkey) } }
                    }
                    .accessibilityIdentifier("hosted-sign-in-methods.hold")
                }
                ForEach(methods.identities) { identity in
                    row(
                        title: identity.provider == HostedSyncWire.providerApple ? HostedSignInCopy.appleMethod : (identity.label ?? HostedSignInCopy.emailMethod),
                        detail: [identity.provider == HostedSyncWire.providerEmail ? HostedSignInCopy.emailMethod : nil, HostedSignInCopy.lastUsed(identity.lastUsedAt)],
                        systemImage: identity.provider == HostedSyncWire.providerApple ? "applelogo" : "envelope",
                        blocker: model.removalBlocker(identity: identity), identifier: "identity.\(identity.provider)"
                    ) { await model.remove(identity: identity) }
                }
                ForEach(methods.passkeys) { passkey in
                    row(
                        title: passkey.name,
                        detail: [
                            passkey.synced ? HostedSignInCopy.syncedPasskey : nil,
                            model.heldPasskeys.contains(passkey) ? passkey.holdUntil.map(HostedSignInCopy.onHold) : nil,
                            passkey.lastUsedAt.map(HostedSignInCopy.lastUsed) ?? HostedSignInCopy.added(passkey.addedAt),
                        ],
                        systemImage: "person.badge.key",
                        blocker: model.removalBlocker(passkey: passkey), identifier: "passkey.\(passkey.id)"
                    ) { await model.remove(passkey: passkey) }
                }
                if let message = model.message {
                    FormStatus(HostedSignInFlow.isNotice(message) ? .note : .error, message)
                        .accessibilityIdentifier("hosted-sign-in-methods.message")
                }
                emailLink
                // The list's ways to add one, its last rows.
                if model.emailLink == nil, model.offersPasskey || !model.hasApple {
                    FormActionRow {
                        if !model.hasApple {
                            FormButton(HostedSignInCopy.linkApple, identifier: "hosted-sign-in-methods.link-apple") {
                                Task { await model.linkApple() }
                            }
                        }
                        FormButton(model.email == nil ? HostedSignInCopy.addEmail : HostedSignInCopy.changeEmail,
                                   identifier: "hosted-sign-in-methods.link-email") { model.startEmailLink() }
                    } primary: {
                        if model.offersPasskey {
                            FormButton(HostedSignInCopy.addAnotherPasskey, identifier: "hosted-sign-in-methods.add-passkey") {
                                Task { await model.addPasskey() }
                            }
                        }
                    }
                } else if model.emailLink == nil {
                    FormActionRow {
                        FormButton(model.email == nil ? HostedSignInCopy.addEmail : HostedSignInCopy.changeEmail,
                                   identifier: "hosted-sign-in-methods.link-email") { model.startEmailLink() }
                    }
                }
            }
            .disabled(model.working)
        }
    }

    @ViewBuilder
    private var emailLink: some View {
        switch model.emailLink {
        case nil:
            EmptyView()
        case .address:
            FormTextField(HostedSignInCopy.emailPlaceholder, text: $model.emailAddress, kind: .email,
                          identifier: "hosted-sign-in-methods.email-address", onSubmit: { Task { await model.sendEmailLinkCode() } })
            FormActionRow {
                FormButton(HostedSignInCopy.cancel) { model.cancelEmailLink() }
            } primary: {
                FormButton(HostedSignInCopy.sendCode, role: .primary, identifier: "hosted-sign-in-methods.email-send") {
                    Task { await model.sendEmailLinkCode() }
                }
                .disabled(model.emailAddress.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        case .code:
            FormTextField(HostedSignInCopy.codePlaceholder, text: $model.emailCode, kind: .oneTimeCode,
                          identifier: "hosted-sign-in-methods.email-code", onSubmit: { Task { await model.verifyEmailLink() } })
            FormActionRow {
                FormButton(HostedSignInCopy.cancel) { model.cancelEmailLink() }
            } primary: {
                FormButton(HostedSignInCopy.verify, role: .primary, identifier: "hosted-sign-in-methods.email-verify") {
                    Task { await model.verifyEmailLink() }
                }
                .disabled(model.emailCode.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
    }

    /// One way in: its icon tile, the name over its details (and why it can't be removed, the last
    /// way in or the last strong one), then Remove (red; never on the last).
    private func row(title: String, detail: [String?], systemImage: String, blocker: String?, identifier: String, remove: @escaping @MainActor () async -> Void) -> some View {
        let subtitle = (detail.compactMap { $0 } + [blocker].compactMap { $0 }).joined(separator: "\n")
        return FormActionRow {
            FormRow(title, subtitle: subtitle, icon: systemImage)
                .accessibilityIdentifier("hosted-sign-in-methods.\(identifier)")
        } secondary: {
            EmptyView()
        } primary: {
            if blocker == nil {
                FormButton(HostedSignInCopy.remove, role: .destructive, identifier: "hosted-sign-in-methods.remove.\(identifier)") {
                    Task { await remove() }
                }
            }
        }
    }
}

private extension HostedSignInMethods.Passkey {
    var holdRowID: String { "hold-" + id }
}
