import SwiftUI

/// The collapsed "Server settings" fallback: username, incoming and outgoing
/// host, port and password. The only place the setup names IMAP or SMTP.
struct ServerSettingsDisclosure: View {
    @ObservedObject var model: EmailFirstSetupModel
    @ObservedObject var setup: AccountSetupViewModel
    @Environment(\.dynamicTypeSize) private var typeSize

    init(model: EmailFirstSetupModel) {
        self.model = model
        self.setup = model.setup
    }

    var body: some View {
        DisclosureGroup(EmailFirstSetupCopy.serverSettings, isExpanded: $model.isServerSettingsExpanded) {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                field(EmailFirstSetupCopy.username, text: $setup.username, id: "setup.server.username")
                section(EmailFirstSetupCopy.incoming) {
                    endpoint(host: $setup.imapHost, port: $setup.imapPort, kind: .incoming)
                    PlainpostTextField(
                        EmailFirstSetupCopy.passwordLabel, text: $setup.imapPassword, prompt: EmailFirstSetupCopy.passwordLabel,
                        kind: .password, showsTitle: true, identifier: "setup.server.imapPassword")
                }
                section(EmailFirstSetupCopy.outgoing) {
                    endpoint(host: $setup.smtpHost, port: $setup.smtpPort, kind: .outgoing)
                    FormToggle(EmailFirstSetupCopy.sameAsIncoming, isOn: $model.isSameAsIncoming,
                               identifier: "setup.server.sameAsIncoming")
                        #if os(iOS)
                        // The switch's glass grows past its frame when on: keep it off the column's edge.
                        .padding(.trailing, PlainpostTokens.Spacing.xs)
                        #endif
                    if !model.isSameAsIncoming {
                        PlainpostTextField(
                            EmailFirstSetupCopy.passwordLabel, text: $setup.smtpPassword, prompt: EmailFirstSetupCopy.passwordLabel,
                            kind: .password, identifier: "setup.server.smtpPassword")
                    }
                }
            }
            .padding(.top, PlainpostTokens.Spacing.s)
        }
        .disabled(model.isBusy)
        // A container, so that its fields keep their own identifiers.
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("setup.serverSettings")
    }

    private func section<Content: View>(_ title: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Text(title).font(PlainpostTokens.Typography.callout.weight(.semibold))
            content()
        }
    }

    private func field(_ title: String, text: Binding<String>, id: String) -> some View {
        PlainpostTextField(title, text: text, kind: .username, showsTitle: true, identifier: id)
    }

    private func endpoint(host: Binding<String>, port: Binding<String>, kind: MailServerDirection) -> some View {
        let id = kind == .incoming ? "imap" : "smtp"
        let spacing = PlainpostTokens.Spacing.s
        let layout = typeSize.isAccessibilitySize ? AnyLayout(VStackLayout(alignment: .leading, spacing: spacing)) : AnyLayout(HStackLayout(spacing: spacing))
        let hostField = PlainpostTextField(
            kind == .incoming ? EmailFirstSetupCopy.incomingServer : EmailFirstSetupCopy.outgoingServer,
            text: host, prompt: EmailFirstSetupCopy.host, kind: .host, identifier: "setup.server.\(id)Host")
        #if os(iOS)
        // The phone's column is too narrow for a host beside its port: the host gets its own line.
        return VStack(alignment: .leading, spacing: spacing) {
            hostField
            layout { portAndSecurity(host: host, port: port, kind: kind, id: id) }
        }
        #else
        return layout {
            hostField
            portAndSecurity(host: host, port: port, kind: kind, id: id)
        }
        #endif
    }

    @ViewBuilder
    private func portAndSecurity(host: Binding<String>, port: Binding<String>, kind: MailServerDirection, id: String) -> some View {
        Group {
            PlainpostTextField(
                kind == .incoming ? EmailFirstSetupCopy.incomingPort : EmailFirstSetupCopy.outgoingPort,
                text: port, prompt: EmailFirstSetupCopy.port, kind: .number, identifier: "setup.server.\(id)Port")
                // A port's width; the full width at accessibility sizes.
                .frame(width: typeSize.isAccessibilitySize ? nil : 64)
            Text(EmailFirstSetupCopy.securityCaption(host: host.wrappedValue, port: port.wrappedValue, kind: kind))
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(.secondary)
                .frame(width: typeSize.isAccessibilitySize ? nil : 96, alignment: .leading)
        }
    }
}
