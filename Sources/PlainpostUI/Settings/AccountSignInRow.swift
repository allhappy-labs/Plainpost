import PlainpostAccounts
import SwiftUI

/// An account page's Sign-in row, one view for the Mac and the iPhone (`AccountSignInPresenter` decides what it
/// says): a kit action row, "Sign-in" with the method trailing, and the actions (Mac: trailing glass buttons, the
/// prominent one last; iPhone: an accent text row each). The state, where there is one, is a status row under it
/// (a warning while the sign-in doesn't work).
struct AccountSignInRow: View {
    let presentation: AccountSignInPresentation
    var isDisabled = false
    let perform: (AccountSignInPresentation.Action) -> Void

    private var primary: AccountSignInPresentation.Button? {
        presentation.buttons.first(where: \.isProminent) ?? presentation.buttons.first
    }

    var body: some View {
        FormActionRow {
            HStack(spacing: FormMetrics.rowSpacing) {
                FormRowLabel(AccountSignInPresenter.rowTitle)
                Spacer(minLength: 0)
                Text(presentation.method)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .multilineTextAlignment(.trailing)
                    .accessibilityIdentifier("settings.account.sign-in.method")
            }
        } secondary: {
            ForEach(presentation.buttons.filter { $0.id != primary?.id }) { button($0, role: .secondary) }
        } primary: {
            if let primary { button(primary, role: primary.isProminent ? .primary : .secondary) }
        }
        if let detail = presentation.detail {
            FormStatus(FormStatusKind(presentation.detailKind), detail)
                .accessibilityIdentifier("settings.account.sign-in.detail")
        }
    }

    private func button(_ button: AccountSignInPresentation.Button, role: FormButtonRole) -> some View {
        FormButton(button.title, role: role, isWorking: button.isWorking, identifier: button.identifier) {
            perform(button.action)
        }
        .disabled(isDisabled)
    }
}

/// "Use an App Password": Google's app-password steps, the field, Cancel and Switch. Switch checks the app password
/// with Gmail and closes the sheet once the account switched; a problem stays in the sheet.
struct GoogleAppPasswordSwitchSheet: View {
    @ObservedObject var viewModel: AccountSetupViewModel
    let close: () -> Void

    var body: some View {
        FormSheet(
            AccountSignInPresenter.switchSheetTitle,
            cancel: .cancel(isEnabled: !viewModel.isSavingAccountCredentials, action: close),
            confirm: FormSheetAction(
                viewModel.isSavingAccountCredentials
                    ? AccountSignInPresenter.switchingButtonTitle : AccountSignInPresenter.switchButtonTitle,
                isEnabled: !viewModel.isAppPasswordSwitchDisabled, isWorking: viewModel.isSavingAccountCredentials,
                identifier: "settings.account.app-password.switch"
            ) {
                Task { if await viewModel.switchSelectedAccountToAppPassword() { close() } }
            },
            macWidth: 520, macHeight: 600
        ) {
            FormSection(footer: AccountSignInPresenter.switchLead) {}
            AppPasswordGuideFormSections(
                guide: MailProviderCatalog.googleGuide, password: $viewModel.imapPassword,
                signInAddress: .constant(""), isBusy: viewModel.isSavingAccountCredentials,
                identifier: "settings.account.app-password")
            if viewModel.credentialSettingsMessageKind != .success,
               let message = viewModel.credentialSettingsMessage {
                FormSection {
                    FormStatus(FormStatusKind(viewModel.credentialSettingsMessageKind), message)
                        .accessibilityIdentifier("credential-replacement-status")
                }
            }
        }
        .interactiveDismissDisabled(viewModel.isSavingAccountCredentials)
    }
}
