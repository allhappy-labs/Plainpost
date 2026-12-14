import SwiftUI

/// The Rules & Labels settings page, one page on both apps: the account menu that picks whose
/// rules and labels show, then a Rules group and a Labels group, each ending in its Add row. A
/// rule or label opens its editor as a page pushed in the settings stack. The rules' paused
/// status line sits at the top of the Rules group.
struct RulesLabelsSettingsPage: View {
    @ObservedObject var rules: MailRulesViewModel
    @ObservedObject var labels: MailLabelsViewModel

    var body: some View {
        SettingsPage(.rulesLabels) {
            AccountScopedFilterSection(
                selection: Binding(
                    get: { rules.selection },
                    set: { selection in
                        rules.selectAccount(selection)
                        labels.selectAccount(selection)
                    }
                ),
                accounts: rules.accounts,
                footer: "Rules and labels for this account and for all accounts.",
                identifier: "rulesLabels.account"
            )
            MailRulesSettingsPanel(viewModel: rules)
            MailLabelsSettingsPanel(viewModel: labels)
        }
        .mailRulesEditing(rules)
        .mailLabelsEditing(labels)
        // One menu for both lists: they start on the same account.
        .onAppear {
            if labels.selection != rules.selection { labels.selectAccount(rules.selection) }
        }
    }
}
