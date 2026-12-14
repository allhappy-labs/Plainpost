import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// The rule store as the block flow needs it. Closures, so tests and previews pass fakes.
public struct BlockRuleOperations {
    public var rules: @MainActor () throws -> [MailRule]
    public var save: @MainActor (MailRule) throws -> Void
    public var delete: @MainActor (_ ruleID: String) throws -> Void
    /// The existing mail the rule would move, as the core previews it: a Sync Node account counts when its Node
    /// runs rules (the Node moves its mail itself; CR-9, the core's routing).
    public var previewExisting: @MainActor (MailRule) throws -> MailRuleExistingPreview
    /// Runs the saved rule on existing mail in the core (#82), which previews it again; the moves and a Node's request
    /// wait until `availableAt` (Undo's window). A refusal throws `MailRuleRunRefusal`.
    public var applyExisting: @MainActor (MailRule, _ availableAt: Date) throws -> MailRuleRun
    /// Cancels the run's moves still inside their grace window; says how many messages came back
    /// and how many had already moved.
    public var cancelExisting: @MainActor (_ runID: String) throws -> MailRuleRunCancellation
    /// The core's mute and block policy (`RuleIndex`, `MakeMuteRule`, `MakeBlockRules`): the rules above are what
    /// each request carries.
    public var policy: CoreMailRulePolicy

    public init(
        rules: @escaping @MainActor () throws -> [MailRule],
        save: @escaping @MainActor (MailRule) throws -> Void,
        delete: @escaping @MainActor (String) throws -> Void,
        previewExisting: @escaping @MainActor (MailRule) throws -> MailRuleExistingPreview,
        applyExisting: @escaping @MainActor (MailRule, Date) throws -> MailRuleRun,
        cancelExisting: @escaping @MainActor (String) throws -> MailRuleRunCancellation,
        policy: CoreMailRulePolicy
    ) {
        self.rules = rules
        self.save = save
        self.delete = delete
        self.previewExisting = previewExisting
        self.applyExisting = applyExisting
        self.cancelExisting = cancelExisting
        self.policy = policy
    }

    /// The store's rules as Block and Unblock compare them: each with every label it names,
    /// other devices' included, so a rule with a label kept for another device is never
    /// taken for a plain block rule. A block rule a newer Plainpost changed last (read-only
    /// here) is included: the menu offers Unblock for it, which deletes it (deleting a
    /// read-only rule is allowed), instead of Block making a second rule.
    public static func blockableRules(in store: SQLiteMailStore) throws -> [MailRule] {
        try store.mailRulesNamingEveryLabel()
    }

    /// No rule store (previews, a read-only session): nothing is ever blocked.
    /// Computed, because a stored static of a non-Sendable type doesn't compile in Swift 6.
    public static var unavailable: BlockRuleOperations { BlockRuleOperations(
        rules: { [] },
        save: { _ in throw PlainpostError.validationFailed("Rules aren't available.") },
        delete: { _ in },
        previewExisting: { rule in MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:]) },
        applyExisting: { rule, _ in
            MailRuleRun(id: "", ruleID: rule.id, messageIDs: [], totalItemCount: 0, enqueuedItemCount: 0,
                        completedItemCount: 0, failedItemCount: 0)
        },
        cancelExisting: { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 0) },
        policy: .unavailable
    ) }
}

/// "Block sender@x.com?" as the sheet shows it.
public struct BlockSenderSheetModel: Identifiable, Equatable {
    public let id = UUID()
    public let target: BlockTarget
    let rule: MailRule
    let preview: MailRuleExistingPreview
    public var moveExisting = true

    /// The address or domain as the rule stores it (the core's factory normalised it).
    var value: String { rule.conditions.first?.value ?? "" }

    public var title: String {
        switch target {
        case .sender: "Block \(value)?"
        case .domain: "Block everyone at \(value)?"
        }
    }

    public var footnote: String { "Future mail from them goes to Junk." }
    public var existingCount: Int { preview.junkCount }
    public var showsExistingToggle: Bool { existingCount > 0 }
    /// Existing messages on Sync Node accounts: their Node moves them, and may leave some
    /// where they are (mail a rule already acted on), so their count is an estimate.
    var nodeExistingCount: Int {
        preview.matches.filter { preview.nodeAccountIDs.contains($0.accountID) && $0.actions.contains(.moveToJunk) }.count
    }
    public var existingToggleTitle: String {
        let upTo = nodeExistingCount > 0 ? "up to " : ""
        return existingCount == 1
            ? "Also move \(upTo)1 existing message to Junk"
            : "Also move \(upTo)\(existingCount) existing messages to Junk"
    }
    /// Under the toggle when a Sync Node moves some of them.
    public var existingNote: String? {
        guard nodeExistingCount > 0 else { return nil }
        return nodeExistingCount == existingCount
            ? "\(NodeWording.current.yourNameCapitalized) moves them, except mail a rule already acted on."
            : "\(NodeWording.current.yourNameCapitalized) moves the ones on its accounts, except mail a rule already acted on."
    }

    public static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.id == rhs.id && lhs.moveExisting == rhs.moveExisting
    }
}

/// "Blocked sender@x.com · Undo".
public struct BlockToast: Identifiable, Equatable {
    public let id = UUID()
    public var title: String { "Blocked \(value)" }
    /// The address or domain that was blocked.
    let value: String
    /// The instant the queued moves stop being cancellable; the toast never outlives it.
    public let expiresAt: Date
    let ruleID: String
    /// The existing-mail run Undo cancels; nil when none was queued or it is already cancelled.
    var runID: String?
    /// How many queued moves had already started or finished when Undo cancelled the run. Kept on
    /// the toast so a retried Undo (after the rule failed to delete) still reports them.
    var alreadyMoved = 0
    /// Sync Node messages Undo couldn't be sure about: the request may already have reached
    /// the Node, which may move them before the delete arrives.
    var mayHaveMoved = 0
    /// Its entry on the undo ledger, so ⌘Z finds it; nil without a ledger.
    var undoEntryID: String?
}

/// Block and Unblock from the message menu, on iPhone and Mac alike: builds the rule
/// (spec D1), offers the existing-mail move (D6), and keeps Undo possible for
/// `undoWindow` seconds (`voiceOverUndoWindow` while VoiceOver runs) by deferring the moves
/// until then.
@MainActor
public final class BlockSenderController: ObservableObject {
    public static let undoWindow: TimeInterval = 8
    /// The window while VoiceOver runs, so there's time to reach Undo on the toast.
    public static let voiceOverUndoWindow: TimeInterval = 30

    @Published public var sheet: BlockSenderSheetModel?
    @Published public private(set) var toast: BlockToast?
    @Published public var failure: String?
    /// The session's undo ledger: a block is a host kind on it while its toast shows (its window). The session sets it.
    weak var undoLedger: UndoLedger?
    /// Runs after every rule change, so Rules & Labels reloads.
    public var onRulesChanged: @MainActor () -> Void = {}
    /// The user's own addresses, lowercased. Their messages are never blocked.
    public var ownAddresses: @MainActor () -> Set<String> = { [] }
    /// Whether VoiceOver runs as a block is confirmed. Tests replace it.
    var isVoiceOverRunning: @MainActor () -> Bool = { MailAnnouncement.isVoiceOverRunning }

    private let operations: BlockRuleOperations
    private let now: () -> Date
    private let sleep: @Sendable (Duration) async throws -> Void
    private var toastExpiry: Task<Void, Never>?

    /// The core's answers about the rules. The message menu asks `blockRuleID` for every message
    /// each time its entries are built, so the rules store is read again only after a rule change
    /// (this controller's own, or a store change signal), and each question goes to the core once
    /// per rules list.
    private let lookups: MailRuleLookups
    private var indexIsStale = true
    private var storeChanges: AnyCancellable?

    public init(
        operations: BlockRuleOperations,
        now: @escaping () -> Date = Date.init,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) },
        storeChanges: AnyPublisher<MailStoreChangeScope, Never> = MailStoreChangeSignal.mainThreadPublisher()
    ) {
        self.operations = operations
        self.lookups = MailRuleLookups(policy: operations.policy)
        self.now = now
        self.sleep = sleep
        // Rule writes post `.all`; an account removal posts `.accounts` (and drops its rules).
        // Mailbox and operation traffic leaves the rules alone.
        self.storeChanges = storeChanges.sink { [weak self] scope in
            guard scope == .all || scope == .accounts else { return }
            MainActor.assumeIsolated { self?.indexIsStale = true }
        }
    }

    /// The block rule catching `sender` in `accountID`; non-nil turns Block into Unblock.
    /// Case-insensitive. nil for the user's own addresses, without touching the rules.
    public func blockRuleID(sender: String, accountID: AccountID) -> String? {
        if ownAddresses().contains(EmailAddress.normalized(sender)) { return nil }
        refreshIndexIfNeeded()
        return lookups.answer(.block(sender: sender, accountID: accountID)).ruleID
    }

    private func refreshIndexIfNeeded() {
        guard indexIsStale else { return }
        // A failed read keeps the last answers and tries again on the next question.
        guard let rules = try? operations.rules() else { return }
        lookups.update(rules: rules)
        indexIsStale = false
    }

    public func begin(target: BlockTarget, messageID: String) {
        _ = messageID // The rule is All Accounts (Open question 1), so the message only names the target.
        let rule: MailRule
        do {
            rule = try operations.policy.blockRule(for: target, scope: .allAccounts, now: now())
        } catch {
            failure = "Couldn't block \(Self.label(of: target))."
            return
        }
        if let refusal = refusal(for: target, value: rule.conditions.first?.value ?? "") {
            failure = refusal
            return
        }
        // A Sync Node account's existing mail moves only when its Node runs rules (it
        // advertises rules.v1); one that is briefly unreachable still takes the request. The
        // core decides (CR-9).
        let preview = (try? operations.previewExisting(rule))
            ?? MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:])
        sheet = BlockSenderSheetModel(target: target, rule: rule, preview: preview)
    }

    private static func label(of target: BlockTarget) -> String {
        switch target {
        case .sender(let address): address
        case .domain(let domain): domain
        }
    }

    /// Blocking yourself would send your own mail, and every reply to it, to Junk. `value` is the
    /// address or domain as the rule stores it.
    private func refusal(for target: BlockTarget, value: String) -> String? {
        let own = ownAddresses()
        switch target {
        case .sender:
            return own.contains(value) ? "You can't block your own address." : nil
        case .domain:
            let includesOwn = own.contains { address in
                guard let at = address.lastIndex(of: "@") else { return false }
                let domain = address[address.index(after: at)...]
                return domain == value || domain.hasSuffix("." + value)
            }
            return includesOwn ? "You can't block \(value), because it includes your own address." : nil
        }
    }

    public func setMoveExisting(_ on: Bool) {
        sheet?.moveExisting = on
    }

    public func cancel() {
        sheet = nil
    }

    public func confirm() {
        guard let sheet else { return }
        self.sheet = nil
        indexIsStale = true
        // One instant for both: the moves become available at `deadline`, and so does the end
        // of the toast, however long saving and queueing take.
        let deadline = now().addingTimeInterval(isVoiceOverRunning() ? Self.voiceOverUndoWindow : Self.undoWindow)
        do {
            try operations.save(sheet.rule)
        } catch {
            failure = "Couldn't block \(sheet.value)."
            return
        }
        var runID: String?
        if sheet.moveExisting, sheet.showsExistingToggle {
            do {
                let run = try operations.applyExisting(sheet.rule, deadline)
                runID = run.id.isEmpty ? nil : run.id
                if run.failedItemCount > 0 {
                    failure = "Blocked \(sheet.value), but \(run.failedItemCount) existing "
                        + (run.failedItemCount == 1 ? "message" : "messages") + " couldn't be moved to Junk."
                }
            } catch let refusal as MailRuleRunRefusal {
                // The rule is saved and catches future mail; the core wrote nothing for its existing mail.
                failure = "Blocked \(sheet.value), but its existing messages couldn't be moved to Junk. "
                    + MailRulesViewModel.message(for: refusal)
            } catch {
                // The rule is saved and catches future mail; the core runs what it wrote, so nothing moves unseen.
                failure = "Blocked \(sheet.value), but its existing messages couldn't be moved to Junk."
            }
        }
        onRulesChanged()
        show(BlockToast(
            value: sheet.value, expiresAt: deadline,
            ruleID: sheet.rule.id, runID: runID
        ))
    }

    /// Takes the block back: cancels the queued moves, then deletes the rule. Nothing is
    /// claimed undone that wasn't: a failed cancel leaves the rule and the toast (so Undo can
    /// be tried again), and a rule that won't delete leaves the toast too.
    public func undo() {
        _ = undoShown()
    }

    /// `undo()`, saying whether the block was taken back (false leaves the toast to try again).
    @discardableResult
    private func undoShown() -> Bool {
        guard let toast else { return false }
        if let runID = toast.runID {
            do {
                let cancellation = try operations.cancelExisting(runID)
                self.toast?.alreadyMoved = cancellation.alreadyMoved
                self.toast?.mayHaveMoved = cancellation.mayHaveMoved
            } catch {
                failure = "Couldn't undo blocking \(toast.value). It is still blocked."
                return false
            }
            self.toast?.runID = nil
        }
        indexIsStale = true
        do {
            try operations.delete(toast.ruleID)
        } catch {
            failure = "Couldn't remove the rule that blocks \(toast.value)."
            return false
        }
        let late = self.toast?.alreadyMoved ?? 0
        let uncertain = self.toast?.mayHaveMoved ?? 0
        dismissToast()
        onRulesChanged()
        if uncertain > 0 {
            // The Sync Node may already have the request: its delete is on the way.
            let most = late + uncertain
            failure = "Unblocked, but up to \(most) " + (most == 1 ? "message" : "messages")
                + " may already have moved to Junk."
        } else if late > 0 {
            failure = "Unblocked, but \(late) " + (late == 1 ? "message" : "messages")
                + " had already moved to Junk."
        }
        return true
    }

    public func dismissToast() {
        toastExpiry?.cancel()
        toastExpiry = nil
        undoLedger?.endHost(toast?.undoEntryID)
        toast = nil
    }

    /// Unblock deletes the rule (spec D7). Mail already in Junk stays there.
    /// Deletes the block rule and every copy of it (the same target and scope, as two devices
    /// that each blocked the sender before syncing leave), so the sender is really unblocked.
    public func unblock(ruleID: String) {
        indexIsStale = true
        do {
            let rules = try operations.rules()
            let same = try operations.policy.index(rules: rules, lookups: [.sameBlock(ruleID: ruleID)]).answers.first?.ruleIDs
            for id in same.flatMap({ $0.isEmpty ? nil : $0 }) ?? [ruleID] {
                try operations.delete(id)
            }
            onRulesChanged()
        } catch {
            failure = "Couldn't unblock."
        }
    }

    private func show(_ toast: BlockToast) {
        toastExpiry?.cancel()
        undoLedger?.endHost(self.toast?.undoEntryID)
        var toast = toast
        // Undoable from the toast or ⌘Z until its moves start: the same instant the toast goes.
        toast.undoEntryID = undoLedger?.registerHost(
            UndoLedger.HostAction(kind: .block, expiresAt: toast.expiresAt) { [weak self] in
                guard let self, self.toast?.id == toast.id else { return false }
                return self.undoShown()
            },
            title: toast.title
        )
        self.toast = toast
        let sleep = self.sleep
        let remaining = max(0, toast.expiresAt.timeIntervalSince(now()))
        toastExpiry = Task { [weak self] in
            try? await sleep(.seconds(remaining))
            guard !Task.isCancelled, let self, self.toast?.id == toast.id else { return }
            self.undoLedger?.endHost(toast.undoEntryID)
            self.toast = nil
        }
    }
}
