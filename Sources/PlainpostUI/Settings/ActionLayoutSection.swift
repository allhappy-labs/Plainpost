import SwiftUI

/// One of Customize Actions' ordered lists (the conversation's bar, a side's swipes), edited the
/// same way on both apps. Pure, so one test covers both.
struct ActionListEditing: Equatable {
    var list: [MailTriageAction]
    let limit: Int

    var isFull: Bool { list.count >= limit }
    /// What Add offers: the catalogue less the list, in catalogue order; nothing once it's full.
    var addable: [MailTriageAction] { isFull ? [] : MailTriageAction.allCases.filter { !list.contains($0) } }

    mutating func add(_ action: MailTriageAction) {
        guard !isFull, !list.contains(action) else { return }
        list.append(action)
    }

    mutating func remove(_ action: MailTriageAction) { list.removeAll { $0 == action } }

    /// One place earlier (`by: -1`) or later (`by: 1`); nothing past either end.
    mutating func move(_ action: MailTriageAction, by offset: Int) {
        guard let index = list.firstIndex(of: action), list.indices.contains(index + offset) else { return }
        list.swapAt(index, index + offset)
    }

    func canMove(_ action: MailTriageAction, by offset: Int) -> Bool {
        list.firstIndex(of: action).map { list.indices.contains($0 + offset) } ?? false
    }
}

/// Customize Actions' copy, the same on both apps.
enum CustomizeActionsCopy {
    static let title = "Customize Actions"
    static let barTitle = "Conversation bar"

    static var barFooter: String {
        #if os(macOS)
        "Up to \(MailActionLayout.maxBar) in the conversation's header, Done in the accent wherever it sits. The rest are in ⋯."
        #else
        "Up to \(MailActionLayout.maxBar), beside ⌃⌄. The rest are in ⌃⌄."
        #endif
    }

    static func fullFooter() -> String { "This list is full: remove one to add another." }
    static let reset = "Reset to Defaults"
    static let add = "Add Action…"
    static let addDialogTitle = "Add an action"
    static let addHelp = "Add an action"
    static func fullHelp(_ limit: Int) -> String { "Remove one first: this list holds \(limit)." }
}

/// A Customize Actions list as a settings section, on the kit: each action a row with its glyph
/// (and on the Mac its key and its ⋯: Move Up, Move Down, Remove; on the iPhone its remove
/// button, reordered by dragging), then the list's own Add Action… (and Reset to Defaults when
/// `reset` is given) as its last row.
struct ActionLayoutSection: View {
    let title: String
    /// "bar", "swipeRight", "swipeLeft": the accessibility identifiers' middle.
    let id: String
    @Binding var list: [MailTriageAction]
    let limit: Int
    /// The first row's subtitle ("Full swipe"); nil for none.
    var firstNote: String?
    let footer: String
    /// Reset to Defaults, in this list's card; nil for none.
    var reset: (() -> Void)?
    /// False holds Reset off (the list is already the default).
    var canReset = true

    private var editing: ActionListEditing { ActionListEditing(list: list, limit: limit) }

    private func edit(_ change: (inout ActionListEditing) -> Void) {
        var editing = editing
        change(&editing)
        list = editing.list
    }

    var body: some View {
        FormSection(title) {
            ForEach(list, id: \.self) { action in row(action) }
                .onMove { list.move(fromOffsets: $0, toOffset: $1) }
            FormActionRow {
                if let reset {
                    FormButton(CustomizeActionsCopy.reset, identifier: "customize.reset", action: reset)
                        .disabled(!canReset)
                }
            } primary: {
                FormMenuButton(
                    CustomizeActionsCopy.add, dialogTitle: CustomizeActionsCopy.addDialogTitle,
                    choices: editing.addable.map { action in
                        FormMenuChoice(id: action.rawValue, action.catalogueTitle, systemImage: action.catalogueImage) {
                            edit { $0.add(action) }
                        }
                    },
                    identifier: "customize.\(id).add"
                )
                .disabled(editing.isFull)
                .help(editing.isFull ? CustomizeActionsCopy.fullHelp(limit) : CustomizeActionsCopy.addHelp)
            }
            .moveDisabled(true)
            .deleteDisabled(true)
        } footer: {
            Text(editing.isFull ? CustomizeActionsCopy.fullFooter() : footer)
        }
    }

    private func row(_ action: MailTriageAction) -> some View {
        FormRow(action.catalogueTitle, subtitle: action == list.first ? firstNote : nil, icon: action.catalogueImage) {
            ActionLayoutRowControls(
                action: action, id: id, editing: editing,
                move: { offset in edit { $0.move(action, by: offset) } },
                remove: { edit { $0.remove(action) } }
            )
        }
        #if os(macOS)
        .contextMenu {
            Button("Move Up") { edit { $0.move(action, by: -1) } }.disabled(!editing.canMove(action, by: -1))
            Button("Move Down") { edit { $0.move(action, by: 1) } }.disabled(!editing.canMove(action, by: 1))
        }
        #endif
        // No identifier on the row: it would hide its own controls' from UI tests.
    }
}

/// An action row's trailing controls. Mac: its key, then its ⋯ (Move Up, Move Down, Remove).
/// iPhone: the list's red remove button (the list is in edit mode, so a drag reorders it).
private struct ActionLayoutRowControls: View {
    let action: MailTriageAction
    let id: String
    let editing: ActionListEditing
    let move: (Int) -> Void
    let remove: () -> Void

    var body: some View {
        #if os(macOS)
        HStack(spacing: PlainpostTokens.Spacing.m) {
            if let keys = action.keys() { Keycap(keys, on: .card) }
            FormMoreMenu(
                "\(action.catalogueTitle) Options", help: "Move or Remove \(action.catalogueTitle)",
                identifier: "customize.\(id).options.\(action.rawValue)"
            ) {
                Button("Move Up") { move(-1) }
                    .disabled(!editing.canMove(action, by: -1))
                Button("Move Down") { move(1) }
                    .disabled(!editing.canMove(action, by: 1))
                Divider()
                Button("Remove", role: .destructive, action: remove)
                    .accessibilityIdentifier("customize.\(id).remove.\(action.rawValue)")
            }
        }
        #else
        // form-kit-lint: allow (the editing list's red remove glyph, as the system's own delete control)
        Button(action: remove) {
            Image(systemName: "minus.circle.fill")
                .symbolRenderingMode(.palette)
                .foregroundStyle(.white, PlainpostTokens.Palette.statusError)
                .imageScale(.large)
                .frame(minWidth: 44, minHeight: 44)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Remove \(action.catalogueTitle)")
        .accessibilityIdentifier("customize.\(id).remove.\(action.rawValue)")
        #endif
    }
}
