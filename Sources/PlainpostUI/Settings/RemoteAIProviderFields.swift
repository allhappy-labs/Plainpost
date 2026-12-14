import PlainpostAI
import PlainpostCore
import SwiftUI

/// A bring-your-own-key vendor's fields, on both apps: Settings › AI (form kit rows in the AI
/// model section, with Ask Mail's model and Check Connection / Save) and onboarding's AI step
/// (boxed fields inside the Your own API key card). The rows are siblings, so a `Form`
/// section lays each out as its own row.
struct RemoteAIProviderFields: View {
    enum Context {
        case settings, onboarding

        var identifierPrefix: String { self == .settings ? "settings.ai" : "onboarding.ai" }
    }

    @ObservedObject var provider: RemoteAIProviderSettingsModel
    let context: Context

    private func identifier(_ part: String) -> String { "\(context.identifierPrefix).\(provider.id).\(part)" }

    var body: some View {
        switch context {
        case .settings: settingsRows
        case .onboarding: onboardingFields
        }
    }

    // MARK: Settings

    /// The vendor's suggested models, for Model's and Ask Mail model's menus.
    private var suggestions: [FormSuggestion] {
        provider.suggestedModels.map { FormSuggestion(id: $0.id, title: $0.displayName, note: $0.note) }
    }

    /// Settings › AI › AI model: the key and both models as kit fields (with the suggestions
    /// menu on both models), Check Connection and Save, the check's result, the key's page.
    @ViewBuilder private var settingsRows: some View {
        FormTextField(
            provider.apiKeyTitle, text: $provider.apiKey, prompt: provider.apiKeyPrompt, kind: .password,
            identifier: identifier("key"), onSubmit: { provider.save() })
        FormTextField(
            provider.modelTitle, text: $provider.modelID, prompt: provider.modelPrompt, kind: .host,
            suggestions: suggestions, identifier: identifier("model"), onSubmit: { provider.save() })
        FormTextField(
            provider.askMailModelTitle, text: $provider.askMailModelID, prompt: provider.askMailModelPrompt, kind: .host,
            suggestions: suggestions, identifier: identifier("askmail-model"), onSubmit: { provider.save() })
        FormActionRow {
            if let message = provider.message {
                FormStatus(FormStatusKind(provider.messageKind), message)
                    .accessibilityIdentifier(identifier("message"))
            } else if provider.isChecking {
                FormStatus(.working, "Checking…")
            }
        } secondary: {
            FormButton("Check Connection", isWorking: provider.isChecking, identifier: identifier("check")) {
                Task { await provider.check() }
            }
        } primary: {
            FormButton("Save", role: .primary, identifier: identifier("save")) { provider.save() }
        }
        FormLink(provider.getKeyTitle, url: provider.apiKeyURL)
            .accessibilityIdentifier(identifier("get-key"))
    }

    // MARK: Onboarding

    @ViewBuilder private var onboardingFields: some View {
        PlainpostTextField(
            provider.apiKeyTitle, text: $provider.apiKey, prompt: provider.apiKeyPrompt, kind: .password, style: .boxed,
            identifier: identifier("key"), onSubmit: { provider.save() })
        modelField
        Link(provider.getKeyTitle, destination: provider.apiKeyURL)
            .font(PlainpostTokens.Typography.callout)
            .accessibilityIdentifier(identifier("get-key"))
        if let message = provider.message {
            Text(message)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
                .accessibilityIdentifier(identifier("message"))
        }
    }

    @ViewBuilder private var modelField: some View {
        let field = PlainpostTextField(
            provider.modelTitle, text: $provider.modelID, prompt: provider.modelPrompt, kind: .host, style: .boxed,
            identifier: identifier("model"), onSubmit: { provider.save() })
        if provider.suggestedModels.isEmpty {
            field
        } else {
            field.trailing(suggestionsMenu)
        }
    }

    /// Onboarding's suggested models; picking one fills Model and saves.
    private var suggestionsMenu: some View {
        Menu {
            ForEach(provider.suggestedModels) { suggestion in
                Button {
                    provider.useSuggestedModel(suggestion.id)
                } label: {
                    if suggestion.id == provider.effectiveModelID {
                        Label(suggestion.displayName, systemImage: "checkmark")
                    } else {
                        Text(suggestion.displayName)
                    }
                    Text(suggestion.note)
                }
            }
        } label: {
            Image(systemName: "chevron.up.chevron.down")
                .font(PlainpostTokens.Typography.footnote)
        }
        .menuStyle(.button)
        // form-kit-lint: allow (the menu's own chrome: a bare chevron inside onboarding's boxed field, as FormTextField's)
        .buttonStyle(.borderless)
        .menuIndicator(.hidden)
        .fixedSize()
        .help("Suggested models")
        .accessibilityLabel("Suggested models")
        .accessibilityIdentifier(identifier("model-suggestions"))
    }
}
