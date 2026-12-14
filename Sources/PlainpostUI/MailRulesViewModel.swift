import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostOperationRuntime

public struct MailRuleDraft: Equatable, Sendable {
    public let existingRuleID: String?
    public var name: String
    public var isEnabled: Bool
    public let scope: MailRuleScope
    public var conditions: [MailRuleCondition]
    public var actions: Set<MailRuleAction>
    public var selectedLabelIDs: Set<String>
    /// The saved rule's `updatedAt` when editing began; a newer one on save means another
    /// device changed it meanwhile.
    public let baseUpdatedAt: Date?

    public init(
        existingRuleID: String? = nil,
        name: String = "",
        isEnabled: Bool = true,
        scope: MailRuleScope,
        conditions: [MailRuleCondition] = [
            .init(field: .from, operator: .emailIs, value: ""),
        ],
        actions: Set<MailRuleAction> = [.skipInbox],
        selectedLabelIDs: Set<String> = [],
        baseUpdatedAt: Date? = nil
    ) {
        self.existingRuleID = existingRuleID
        self.name = name
        self.isEnabled = isEnabled
        self.scope = scope
        self.conditions = conditions
        self.actions = actions
        self.selectedLabelIDs = selectedLabelIDs
        self.baseUpdatedAt = baseUpdatedAt
    }

    /// How the editor shows a thread condition, which only Mute makes: read-only, named for
    /// the conversation ("Muted: Plans" shows "Conversation: Plans").
    public var conversationConditionText: String {
        let prefix = "Muted: "
        let subject = name.hasPrefix(prefix) ? String(name.dropFirst(prefix.count)) : name
        return "Conversation: \(subject)"
    }

    /// Three-way merge for "Keep Mine": each field the user changed from `base` keeps the
    /// user's value; every other field takes `theirs`, so nothing the user didn't touch is
    /// reverted to an older state.
    static func merging(mine: MailRuleDraft, base: MailRuleDraft, theirs: MailRuleDraft) -> MailRuleDraft {
        MailRuleDraft(
            existingRuleID: theirs.existingRuleID,
            name: mine.name != base.name ? mine.name : theirs.name,
            isEnabled: mine.isEnabled != base.isEnabled ? mine.isEnabled : theirs.isEnabled,
            scope: theirs.scope,
            conditions: mine.conditions != base.conditions ? mine.conditions : theirs.conditions,
            actions: mine.actions != base.actions ? mine.actions : theirs.actions,
            selectedLabelIDs: mine.selectedLabelIDs != base.selectedLabelIDs ? mine.selectedLabelIDs : theirs.selectedLabelIDs,
            baseUpdatedAt: theirs.baseUpdatedAt
        )
    }
}

@MainActor
public final class MailRulesViewModel: ObservableObject {
    @Published public private(set) var selection: MailRuleAccountSelection = .allAccounts
    @Published public private(set) var visibleRules: [MailRule] = []
    @Published public private(set) var visibleLabels: [MailLabelDefinition] = []
    @Published public var selectedRuleID: String?
    @Published public var draft: MailRuleDraft?
    @Published public private(set) var validationMessage: String?
    @Published public private(set) var existingPreview: MailRuleExistingPreview?
    @Published public private(set) var activeRun: MailRuleRun?
    @Published public private(set) var isWorking = false
    /// Saving found the rule changed on another device since editing began; the editor asks
    /// Reload or Keep Mine.
    @Published public private(set) var hasEditConflict = false

    public static let editConflictMessage = "This rule changed on another device."
    public static let readOnlyNote = "Made on a newer version of Plainpost. Update to edit."

    /// The accounts the picker and the notes name. They follow the device's accounts
    /// (`accountsSource`, read again at each reload), so an account removed or added in the
    /// session shows without a relaunch (#104).
    @Published public private(set) var accounts: [Account]
    private let accountsSource: (@MainActor () -> [Account])?
    private let selectedDirectAccountID: AccountID?
    private let directSourceGeneration: Int64?
    private let store: SQLiteMailStore?
    private let processor: MailRuleProcessor?
    private var previewRules: [MailRule]
    private var previewLabels: [MailLabelDefinition]

    /// `accountsSource`: the device's accounts now (the runtime's store); without it the list
    /// stays `accounts`.
    public init(
        store: SQLiteMailStore, processor: MailRuleProcessor, accounts: [Account],
        accountsSource: (@MainActor () -> [Account])? = nil,
        selectedDirectAccountID: AccountID? = nil
    ) {
        self.store = store
        self.processor = processor
        self.selectedDirectAccountID = selectedDirectAccountID
        self.directSourceGeneration = selectedDirectAccountID.flatMap {
            try? store.mailSource(accountID: $0).generation
        }
        self.accountsSource = accountsSource
        self.accounts = selectedDirectAccountID.map { id in accounts.filter { $0.id == id } } ?? accounts
        self.previewRules = []
        self.previewLabels = []
        if let selectedDirectAccountID { selection = .account(selectedDirectAccountID) }
        reload()
    }

    private init(
        accounts: [Account],
        rules: [MailRule],
        labels: [MailLabelDefinition] = []
    ) {
        self.store = nil
        self.processor = nil
        self.selectedDirectAccountID = nil
        self.directSourceGeneration = nil
        self.accountsSource = nil
        self.accounts = accounts
        self.previewRules = rules
        self.previewLabels = labels
        reload()
    }

    /// What the notes need from the store, read in `reload()` so a redraw never queries SQLite.
    /// Where each account's rules run, as the core decides it (`MailRuleRoutes`, CR-9).
    private var routes: [AccountID: MailRuleRoute] = [:]
    /// Where each scope's rules run, as the core answers it for the scope's accounts (`MailRuleRoutes`' `location`,
    /// #82): All Accounts, and each account.
    private var allAccountsLocation: MailRuleLocation = .device
    private var accountLocations: [AccountID: MailRuleLocation] = [:]
    /// The accounts whose rules aren't this device's: their Node runs them, or will once it can (an older Node, one
    /// not read yet). An account whose source couldn't be read is left out, as before.
    private var nodeBackedAccountIDs: Set<AccountID> = []
    private var accountIDsWithoutJunk: Set<AccountID> = []
    /// Synced rules' labels this device doesn't have, by rule.
    private var unresolvedLabelCounts: [String: Int] = [:]
    /// Rules made by a newer Plainpost: shown, not editable here.
    private var readOnlyRuleIDs: Set<String> = []
    /// What the Sync Node did with each rule, by rule ID.
    private var nodeStatuses: [String: MailRuleNodeStatusV1] = [:]
    /// The open rule as it was when editing began, for "Keep Mine".
    private var draftBase: MailRuleDraft?
    private var pendingStoreReload: Task<Void, Never>?
    /// Rules this device received but can't use yet (see `syncNotes`).
    public private(set) var syncNotes: [String] = []

    private func refreshAccountFacts() {
        guard let store else {
            routes = [:]
            allAccountsLocation = .device
            accountLocations = [:]
            nodeBackedAccountIDs = []
            accountIDsWithoutJunk = []
            unresolvedLabelCounts = [:]
            readOnlyRuleIDs = []
            nodeStatuses = [:]
            syncNotes = []
            return
        }
        routes = (try? store.mailRuleRoutes(accounts.map(\.id), pass: .existingMail)) ?? [:]
        // A location the core couldn't answer says nothing (no note), as a failed check does.
        allAccountsLocation = (try? store.mailRuleLocation(accounts.map(\.id), pass: .existingMail)) ?? .none(reason: "checkFailed")
        accountLocations = Dictionary(accounts.map { account in
            (account.id, (try? store.mailRuleLocation([account.id], pass: .existingMail)) ?? .none(reason: "checkFailed"))
        }, uniquingKeysWith: { first, _ in first })
        nodeBackedAccountIDs = Set(routes.compactMap { (accountID, route) -> AccountID? in
            switch route {
            case .device: nil
            case .none(let reason): reason == "checkFailed" ? nil : accountID
            default: accountID
            }
        })
        accountIDsWithoutJunk = Set(accounts.map(\.id).filter { store.junkMailboxPath(accountID: $0) == nil })
        unresolvedLabelCounts = ((try? store.unresolvedLabelIDsByRule()) ?? [:]).mapValues(\.count)
        readOnlyRuleIDs = (try? store.readOnlyMailRuleIDs()) ?? []
        nodeStatuses = (try? store.mailRuleNodeStatuses()) ?? [:]
        syncNotes = Self.syncNotes(parked: (try? store.parkedMailRuleCounts()) ?? (0, 0))
    }

    /// The rules list's footer about rules from other devices that this one can't use.
    /// Empty without a Sync Node: nothing is ever parked then.
    static func syncNotes(parked counts: (undecodable: Int, unknownAccount: Int)) -> [String] {
        var notes: [String] = []
        if counts.undecodable > 0 {
            notes.append(counts.undecodable == 1
                ? "1 rule from another device needs a newer version of Plainpost."
                : "\(counts.undecodable) rules from another device need a newer version of Plainpost.")
        }
        if counts.unknownAccount > 0 {
            notes.append(counts.unknownAccount == 1
                ? "1 rule is for an account that isn't on this device."
                : "\(counts.unknownAccount) rules are for accounts that aren't on this device.")
        }
        return notes
    }

    /// The note on a rule another device's newer Plainpost changed last; nil otherwise.
    public func readOnlyNote(for rule: MailRule) -> String? {
        readOnlyRuleIDs.contains(rule.id) ? Self.readOnlyNote : nil
    }

    /// The editor's note for the open rule when it is read-only here.
    public var draftReadOnlyNote: String? {
        draft?.existingRuleID.flatMap { readOnlyRuleIDs.contains($0) ? Self.readOnlyNote : nil }
    }

    private func accountsInScope(_ scope: MailRuleScope) -> [Account] {
        accounts.filter { scope.includes($0.id) }
    }

    /// Where the rule runs, when that isn't just this device.
    public func runLocationNote(for rule: MailRule) -> String? {
        runLocationNote(scope: rule.scope)
    }

    public func runLocationNote(scope: MailRuleScope) -> String? {
        guard store != nil else { return nil }
        switch scope {
        case .allAccounts: return Self.runLocationNote(allAccountsLocation)
        case .account(let accountID): return accountLocations[accountID].flatMap(Self.runLocationNote)
        }
    }

    /// The note for where the core says a scope's rules run (#82): nil on this device only; a Node not read yet is
    /// connecting, never "needs an update", which only an older Node gets. A failed check (or a newer core's reason)
    /// has no note, as before.
    public static func runLocationNote(_ location: MailRuleLocation) -> String? {
        switch location {
        case .device: nil
        case MailRuleLocation.node: "Runs on \(NodeWording.current.yourName)"
        case .nodeAndDevice: "Runs on \(NodeWording.current.yourName) and on this device"
        case .none(let reason) where reason == "nodeLacksFeature":
            NodeWording.current.isHosted ? "Plainpost Sync can’t run this rule yet" : "Your server needs an update to run this rule"
        case .none(let reason) where reason == "connecting": connectingNote
        case .none: nil
        }
    }

    /// A scope's Node hasn't been read yet: its rules run there once it is (#82).
    public static var connectingNote: String { "Connecting to \(NodeWording.current.yourName)…" }

    public static var nodeOnlyExistingMailNote: String { "\(NodeWording.current.yourNameCapitalized) applies this rule to new mail. To move existing mail, use Block." }
    public static var mixedExistingMailNote: String { "Apply to Existing covers only this device's accounts. \(NodeWording.current.yourNameCapitalized) applies this rule to new mail." }

    /// Apply to Existing runs here, on Direct accounts only: a Sync Node account's existing
    /// mail moves only through Block. Nil when every account in scope is Direct.
    public func existingMailNote(scope: MailRuleScope) -> String? {
        let inScope = accountsInScope(scope)
        let nodeCount = inScope.filter { nodeBackedAccountIDs.contains($0.id) }.count
        guard nodeCount > 0 else { return nil }
        return nodeCount == inScope.count ? Self.nodeOnlyExistingMailNote : Self.mixedExistingMailNote
    }

    /// False when every account in scope is on a Sync Node: there is nothing to run here.
    public func canApplyToExisting(scope: MailRuleScope) -> Bool {
        existingMailNote(scope: scope) != Self.nodeOnlyExistingMailNote
    }

    /// What the Sync Node did with the rule, for a rule that runs there: "Your Sync Node
    /// applied it to 12 messages · 1 failed". Nil before it did anything, and for a rule
    /// on Direct accounts only.
    public func nodeStatusNote(for rule: MailRule) -> String? {
        guard accountsInScope(rule.scope).contains(where: { nodeBackedAccountIDs.contains($0.id) }),
              let status = nodeStatuses[rule.id], status.applied > 0 || status.failed > 0 else { return nil }
        var note = status.applied == 1
            ? "\(NodeWording.current.yourNameCapitalized) applied it to 1 message"
            : "\(NodeWording.current.yourNameCapitalized) applied it to \(status.applied) messages"
        if status.failed > 0 { note += " · \(status.failed) failed" }
        return note
    }

    /// Accounts a Move to Junk rule can't act in, because they have no Junk folder: Direct
    /// accounts by this device's folders, Sync Node accounts by what their Node reported
    /// for the rule.
    public func junkWarning(for rule: MailRule) -> String? {
        junkWarning(scope: rule.scope, actions: rule.actions, ruleID: rule.id)
    }

    public func junkWarning(scope: MailRuleScope, actions: Set<MailRuleAction>, ruleID: String? = nil) -> String? {
        guard actions.contains(.moveToJunk), store != nil else { return nil }
        let nodeMissing = Set((ruleID.flatMap { nodeStatuses[$0] }?.noJunkFolderAccountIDs ?? []).map { AccountID($0) })
        let missing = accountsInScope(scope).filter {
            nodeBackedAccountIDs.contains($0.id) ? nodeMissing.contains($0.id) : accountIDsWithoutJunk.contains($0.id)
        }
        guard !missing.isEmpty else { return nil }
        if case .account = scope { return JunkMailbox.noJunkMessage }
        let names = AccountListNames.names(accounts)
        return "\(missing.map { names[$0.id] ?? $0.displayName }.joined(separator: ", ")) has no Junk folder"
    }

    /// Plainpost labels are device-local and the Node has none: on a Node account they apply
    /// nowhere (the device runs no rules for it, the Node ignores labels). A rule synced from
    /// another device may name labels this one doesn't have; those are skipped here.
    public func labelNote(for rule: MailRule) -> String? {
        let missing = unresolvedLabelCounts[rule.id] ?? 0
        if missing > 0 {
            return missing == 1
                ? "1 label on this rule isn't on this device, so it's skipped here."
                : "\(missing) labels on this rule aren't on this device, so they're skipped here."
        }
        return labelNote(scope: rule.scope, hasLabels: !rule.labelIDs.isEmpty)
    }

    public func labelNote(scope: MailRuleScope, hasLabels: Bool) -> String? {
        guard hasLabels else { return nil }
        let inScope = accountsInScope(scope)
        let nodeCount = inScope.filter { nodeBackedAccountIDs.contains($0.id) }.count
        guard nodeCount > 0 else { return nil }
        return nodeCount == inScope.count
            ? "\(NodeWording.current.yourNameCapitalized) doesn't apply labels"
            : "Labels apply only on this device"
    }

    /// Reads the device's accounts again; a picker choice whose account is gone goes back to
    /// All Accounts.
    private func refreshAccounts() {
        guard let accountsSource else { return }
        let current = accountsSource()
        let next = selectedDirectAccountID.map { id in current.filter { $0.id == id } } ?? current
        if next != accounts { accounts = next }
        let kept = MailAccountSelection.keeping(selection, in: accounts)
        if kept != selection, selectedDirectAccountID == nil {
            selection = kept
            existingPreview = nil
        }
    }

    public func reload() {
        refreshAccounts()
        refreshAccountFacts()
        do {
            guard directSourceIsCurrent else {
                visibleRules = []
                visibleLabels = []
                selectedRuleID = nil
                draft = nil
                existingPreview = nil
                activeRun = nil
                return
            }
            if let store {
                visibleRules = try store.mailRules(effectiveFor: selectedAccountID)
                visibleLabels = try store.mailLabels(effectiveFor: selectedAccountID)
                if let selectedDirectAccountID {
                    visibleRules.removeAll { $0.scope != .account(selectedDirectAccountID) }
                    visibleLabels.removeAll { $0.scope != .account(selectedDirectAccountID) }
                }
            } else {
                visibleRules = previewRules.filter { rule in
                    selectedAccountID.map(rule.scope.includes) ?? true
                }
                visibleLabels = previewLabels.filter { label in
                    selectedAccountID.map(label.scope.includes) ?? true
                }
            }
            if let selectedRuleID,
               let selectedRule = visibleRules.first(where: { $0.id == selectedRuleID }) {
                draft = Self.draft(for: selectedRule)
                draftBase = draft
                hasEditConflict = false
                validationMessage = Self.repairMessage(for: selectedRule)
            } else {
                if selectedRuleID != nil {
                    self.selectedRuleID = nil
                    draft = nil
                    draftBase = nil
                    hasEditConflict = false
                }
                // A new rule's draft keeps its message (say, a missing value) across reloads.
                if draft == nil { validationMessage = nil }
            }
        } catch {
            validationMessage = "Mail rules could not be loaded."
        }
    }

    /// A store change from elsewhere (a pull from the Sync Node, another process): reload,
    /// but keep an open rule's edits that aren't saved yet.
    public func reloadKeepingUnsavedEdits() {
        let base = draftBase
        let conflict = hasEditConflict
        let unsaved = draft.flatMap { draft -> MailRuleDraft? in
            guard draft.existingRuleID != nil else { return nil }
            return draft == base ? nil : draft
        }
        reload()
        if let unsaved, selectedRuleID == unsaved.existingRuleID {
            // The edits stay, on the version they started from: saving them then finds the
            // newer one and asks (`hasEditConflict`).
            draft = unsaved
            draftBase = base
            hasEditConflict = conflict
        }
    }

    /// A store change from elsewhere: reloads once things settle (changes within 300 ms
    /// coalesce into one reload).
    public func storeDidChange(after delay: Duration = .milliseconds(300)) {
        pendingStoreReload?.cancel()
        pendingStoreReload = Task { [weak self] in
            try? await Task.sleep(for: delay)
            guard !Task.isCancelled else { return }
            self?.reloadKeepingUnsavedEdits()
        }
    }

    public func selectAccount(_ selection: MailRuleAccountSelection) {
        self.selection = selectedDirectAccountID.map(MailRuleAccountSelection.account) ?? selection
        existingPreview = nil
        reload()
    }

    public func selectRule(id: String) {
        guard let rule = visibleRules.first(where: { $0.id == id }) else { return }
        selectedRuleID = id
        draft = Self.draft(for: rule)
        draftBase = draft
        hasEditConflict = false
        existingPreview = nil
        validationMessage = Self.repairMessage(for: rule)
    }

    public func beginAddingRule() {
        guard directSourceIsCurrent else { return }
        selectedRuleID = nil
        let scope: MailRuleScope = switch selection {
        case .allAccounts: .allAccounts
        case .account(let accountID): .account(accountID)
        }
        draft = MailRuleDraft(scope: scope)
        draftBase = nil
        hasEditConflict = false
        existingPreview = nil
        validationMessage = nil
    }

    public func saveDraft() {
        guard let draft, canMutate(draft.scope) else { return }
        if let note = draftReadOnlyNote {
            validationMessage = note
            return
        }
        if let id = draft.existingRuleID, let stored = storedRule(id: id), stored.updatedAt != draft.baseUpdatedAt {
            hasEditConflict = true
            return
        }
        do {
            let now = Date()
            let old = draft.existingRuleID.flatMap { id in visibleRules.first { $0.id == id } }
            let rule = try MailRule.validated(
                id: draft.existingRuleID ?? "rule_\(UUID().uuidString.lowercased())",
                name: draft.name,
                isEnabled: draft.isEnabled,
                scope: draft.scope,
                conditions: draft.conditions,
                actions: draft.actions,
                labelIDs: draft.selectedLabelIDs.sorted(),
                createdAt: old?.createdAt ?? now,
                updatedAt: now
            )
            if let store { try store.saveMailRule(rule) } else {
                previewRules.removeAll { $0.id == rule.id }
                previewRules.append(rule)
            }
            reload()
            selectRule(id: rule.id)
        } catch let error as MailRuleValidationError {
            validationMessage = Self.message(for: error)
        } catch MailRuleSyncError.madeOnNewerVersion {
            validationMessage = Self.readOnlyNote
        } catch {
            validationMessage = "The rule could not be saved."
        }
    }

    /// Reload: the other device's version replaces the unsaved edits.
    public func resolveEditConflictByReloading() {
        guard let id = draft?.existingRuleID, let stored = storedRule(id: id) else { return }
        draft = Self.draft(for: stored)
        draftBase = draft
        hasEditConflict = false
        validationMessage = Self.repairMessage(for: stored)
    }

    /// Keep Mine: the fields changed here win, every other field takes the other device's
    /// version, and the result is saved.
    public func resolveEditConflictKeepingMine() {
        guard let mine = draft, let id = mine.existingRuleID, let stored = storedRule(id: id) else { return }
        let theirs = Self.draft(for: stored)
        draft = MailRuleDraft.merging(mine: mine, base: draftBase ?? theirs, theirs: theirs)
        draftBase = theirs
        hasEditConflict = false
        saveDraft()
    }

    /// Closes the question and keeps editing; the next save asks again.
    public func dismissEditConflict() {
        hasEditConflict = false
    }

    /// The rule as saved now (the list may be a reload behind).
    private func storedRule(id: String) -> MailRule? {
        if let store { return (try? store.mailRule(id: id)) ?? nil }
        return previewRules.first { $0.id == id }
    }

    public func setEnabled(id: String, isEnabled: Bool) {
        guard let rule = visibleRules.first(where: { $0.id == id }),
              canMutate(rule.scope) else { return }
        if readOnlyRuleIDs.contains(id) {
            selectRule(id: id)
            validationMessage = Self.readOnlyNote
            return
        }
        if isEnabled,
           rule.actions.isEmpty,
           rule.labelIDs.isEmpty {
            selectRule(id: id)
            validationMessage = Self.message(for: .missingActions)
            return
        }
        do {
            if let store { try store.setMailRuleEnabled(id: id, isEnabled: isEnabled) }
            else if let index = previewRules.firstIndex(where: { $0.id == id }) {
                previewRules[index].isEnabled = isEnabled
            }
            reload()
        } catch MailRuleSyncError.madeOnNewerVersion {
            validationMessage = Self.readOnlyNote
        } catch { validationMessage = "The rule could not be updated." }
    }

    public func deleteSelectedRule() {
        guard let selectedRuleID,
              let rule = visibleRules.first(where: { $0.id == selectedRuleID }),
              canMutate(rule.scope) else { return }
        do {
            if let store { try store.deleteMailRule(id: selectedRuleID) }
            else { previewRules.removeAll { $0.id == selectedRuleID } }
            self.selectedRuleID = nil
            draft = nil
            reload()
        } catch { validationMessage = "The rule could not be deleted." }
    }

    public func previewExisting() async {
        guard let processor, let selectedRuleID,
              let rule = visibleRules.first(where: { $0.id == selectedRuleID }),
              canMutate(rule.scope) else { return }
        // A read-only copy is older than the Node's rule: running it would apply the wrong rule.
        if readOnlyRuleIDs.contains(rule.id) {
            validationMessage = Self.readOnlyNote
            return
        }
        guard canApplyToExisting(scope: rule.scope) else {
            validationMessage = Self.nodeOnlyExistingMailNote
            return
        }
        isWorking = true
        defer { isWorking = false }
        do { existingPreview = try processor.previewExisting(rule: rule) }
        catch { validationMessage = "Existing messages could not be previewed." }
    }

    public func confirmApplyExisting() async {
        guard let processor, let existingPreview,
              let rule = visibleRules.first(where: { $0.id == existingPreview.ruleID }),
              canMutate(rule.scope) else { return }
        isWorking = true
        defer { isWorking = false }
        do {
            // The core previews the rule again and runs what is still to do (#82).
            activeRun = try processor.applyExisting(rule: rule)
            self.existingPreview = nil
        } catch let refusal as MailRuleRunRefusal {
            // The stored rule is shown again before the line, which a reload would clear.
            if refusal == .ruleChanged { reload() }
            validationMessage = Self.message(for: refusal)
        } catch { validationMessage = "The existing-message run could not be started." }
    }

    /// What a refused existing-mail run says (`MailRuleRunRefusal`, #82), on Rules & Labels and Block alike.
    public static func message(for refusal: MailRuleRunRefusal) -> String {
        switch refusal {
        case .ruleChanged:
            editConflictMessage
        case .differentNodes:
            NodeWording.current.isHosted
                ? "These accounts sync through different Plainpost Sync accounts."
                : "These accounts are on different servers."
        case .nodeUnnamed:
            NodeWording.current.isHosted
                ? "This account doesn't say which Plainpost Sync it syncs through."
                : "This account doesn't name its server."
        case .other:
            "The existing-message run could not be started."
        }
    }

    public func refreshActiveRun() {
        guard let store, let id = activeRun?.id, directSourceIsCurrent else { return }
        activeRun = try? store.mailRuleRun(id: id)
    }

    public func dismissExistingPreview() { existingPreview = nil }

    private var selectedAccountID: AccountID? {
        if let selectedDirectAccountID { return selectedDirectAccountID }
        if case .account(let id) = selection { return id }
        return nil
    }

    private var directSourceIsCurrent: Bool {
        guard let selectedDirectAccountID else { return true }
        guard let store, let directSourceGeneration,
              (try? store.requireDirectMailSource(accountID: selectedDirectAccountID)) != nil,
              let source = try? store.mailSource(accountID: selectedDirectAccountID) else { return false }
        return source.generation == directSourceGeneration
    }

    private func canMutate(_ scope: MailRuleScope) -> Bool {
        guard directSourceIsCurrent else { return false }
        return selectedDirectAccountID.map { scope == .account($0) } ?? true
    }

    public var availableLabelActions: [MailLabelDefinition] {
        guard let scope = draft?.scope else { return [] }
        return visibleLabels.filter { label in
            switch scope {
            case .allAccounts:
                label.scope == .allAccounts
            case .account(let accountID):
                label.scope.includes(accountID)
            }
        }
    }

    private static func draft(for rule: MailRule) -> MailRuleDraft {
        MailRuleDraft(
            existingRuleID: rule.id,
            name: rule.name,
            isEnabled: rule.isEnabled,
            scope: rule.scope,
            conditions: rule.conditions,
            actions: rule.actions,
            selectedLabelIDs: Set(rule.labelIDs),
            baseUpdatedAt: rule.updatedAt
        )
    }

    private static func repairMessage(for rule: MailRule) -> String? {
        guard !rule.isEnabled, rule.actions.isEmpty, rule.labelIDs.isEmpty else { return nil }
        return message(for: .missingActions)
    }

    private static func message(for error: MailRuleValidationError) -> String {
        switch error {
        case .missingName: "Enter a rule name."
        case .missingConditions: "Add at least one condition."
        case .emptyConditionValue: "Complete every condition value."
        case .invalidConditionOperator: "Choose a valid condition."
        case .missingActions: "Choose at least one action before enabling this rule."
        }
    }

    public static func preview() -> MailRulesViewModel {
        let work = Account(
            id: AccountID("acc-preview-work"), displayName: "Work",
            email: EmailAddress("me@work.example"), imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        let rules = [
            try! MailRule.validated(
                id: "preview-global", name: "Newsletters", scope: .allAccounts,
                conditions: [.init(field: .from, operator: .domainIs, value: "news.example")],
                actions: [.skipInbox, .markAsRead]
            ),
            try! MailRule.validated(
                id: "preview-work", name: "Build notifications", scope: .account(work.id),
                conditions: [.init(field: .subject, operator: .contains, value: "Build")],
                actions: [.suppressNotification]
            ),
        ]
        return MailRulesViewModel(accounts: [work], rules: rules)
    }
}
