import SwiftUI
import PlainpostCore

public enum AccountManagementSelection: Equatable, Sendable {
    case allAccounts
    case account(AccountID)
}

public typealias MailRuleAccountSelection = AccountManagementSelection

/// The account a page of account-scoped lists shows (Rules & Labels): one menu over every list
/// on the page, in a group of its own, so it reads as the page's filter, not as a row of the
/// first list. "All Accounts" first, then each account (two with one name show their
/// addresses, #104).
struct AccountScopedFilterSection: View {
    @Binding var selection: AccountManagementSelection
    let accounts: [Account]
    var footer: String?
    var identifier: String?

    var body: some View {
        let names = AccountListNames.names(accounts)
        FormSection(footer: footer) {
            FormPicker(
                "Account", selection: rawSelection,
                options: [FormPickerOption("all", "All Accounts")]
                    + accounts.map { FormPickerOption($0.id.rawValue, names[$0.id] ?? $0.email.rawValue) },
                identifier: identifier
            )
        }
    }

    private var rawSelection: Binding<String> {
        Binding(
            get: {
                switch selection {
                case .allAccounts: "all"
                case .account(let id): id.rawValue
                }
            },
            set: { raw in
                selection = raw == "all" ? .allAccounts : .account(AccountID(raw))
            }
        )
    }
}

/// A list of account-scoped items in a settings form (Rules, Labels), the same on the Mac and
/// the iPhone: a titled group of the items (`AccountScopedItemRow`) whose last row is Add, and
/// the list's notes in the footer (an empty list says so there). Choosing an item (or Add)
/// opens its editor as a page pushed in the settings stack, through `accountScopedEditing` on
/// the page.
///
/// The Mac drew it as a two-pane box (a 240 pt list beside an editor) inside the 640 pt column:
/// the box was a fixed 470 pt tall, its list pane centred its picker and header in the middle of
/// it, and the editor squeezed a grouped form into 400 pt (2026-11-09).
struct AccountScopedManagementPanel<ListContent: View, Footer: View>: View {
    /// The group's title: "Rules", "Labels".
    let title: String
    /// The Add button: "Add Rule…", "Add Label…".
    let addTitle: String
    let addAccessibilityLabel: String
    let add: () -> Void
    @ViewBuilder let listContent: () -> ListContent
    @ViewBuilder let footer: () -> Footer

    var body: some View {
        FormSection(title) {
            listContent()
            FormActionRow {
                FormButton(addTitle, systemImage: "plus", identifier: "\(title.lowercased()).add", action: add)
                    .accessibilityLabel(addAccessibilityLabel)
            }
        } footer: {
            footer()
        }
    }
}

/// An item row in `AccountScopedManagementPanel`: the item's name, its scope and notes under
/// it, its state trailing ("Off"), and a chevron; a tap opens the item's editor. Both apps.
struct AccountScopedItemRow: View {
    let title: String
    let subtitle: String
    var value: String?
    let open: () -> Void
    let openAccessibilityName: String
    let identifier: String
    /// What VoiceOver reads for the row (the item and its notes), a button that opens it.
    let accessibilityLabel: String

    var body: some View {
        FormLink(title, subtitle: subtitle, value: value, action: open)
            .accessibilityLabel(accessibilityLabel)
            .accessibilityAction(named: openAccessibilityName, open)
            .accessibilityIdentifier(identifier)
    }
}

extension View {
    /// The editor of an `AccountScopedManagementPanel`, pushed while `isEditorPresented`, and
    /// its confirmation sheet. On the page, outside its form. Setting `isEditorPresented` to
    /// `false` (Back, a swipe) must clear the caller's selection, or the next state change that
    /// re-derives `true` would push the editor again.
    func accountScopedEditing<Editor: View, Confirmation: View>(
        isEditorPresented: Binding<Bool>,
        isConfirmationPresented: Binding<Bool>,
        @ViewBuilder editor: @escaping () -> Editor,
        @ViewBuilder confirmation: @escaping () -> Confirmation
    ) -> some View {
        navigationDestination(isPresented: isEditorPresented) {
            editor().settingsPageChrome()
        }
        .sheet(isPresented: isConfirmationPresented) {
            confirmation()
        }
    }
}
