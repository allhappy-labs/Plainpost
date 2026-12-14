import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// "Muted · Undo" for a mute that didn't go through Done's toast: a sender (its existing mail
/// stays where it is), or a conversation that was already Done.
public struct MuteToast: Identifiable, Equatable {
    public let id = UUID()
    public let title: String
    /// The instant Undo stops being offered.
    public let expiresAt: Date
    let ruleID: String
    /// Its entry on the undo ledger, so ⌘Z finds it; nil without a ledger.
    var undoEntryID: String?
}

/// Mute and Mute sender (spec §5.4), on the Mac: saves the mute rule (Skip Inbox and Suppress
/// Notification). Muting a conversation also marks it Done, through Done's own grace period
/// and toast ("Muted · Undo"), so Undo brings the conversation back and deletes the rule.
/// Muting a sender leaves their existing mail alone. No rule is ever run on existing mail.
@MainActor
public final class MuteController: ObservableObject {
    /// The core's index of the mute rules (`RuleIndex`): the Muted view's senders. Mute or Unmute in menus and
    /// ⌘K ask `rule(for:)` and `threadRule(…)`, whose answers the core gives once per rules list.
    @Published public private(set) var index = MailRuleIndex.empty
    /// Bumps each time the rules change, so a cache of what they answered (`MessageFactsCache`) reads again.
    public var revision: Int { lookups.revision }
    /// The core's mute policy, for what Mute would mute (`threadMuteTarget`).
    public var policy: CoreMailRulePolicy { operations.policy }
    @Published public private(set) var toast: MuteToast?
    @Published public var failure: String?
    /// The session's undo ledger: a mute with its own toast is a host kind on it while the toast shows. A mute that
    /// went with a Done is undone by Done's entry instead (`markDone`'s `onUndo`). The session sets it.
    weak var undoLedger: UndoLedger?
    /// Runs after every rule change, so Rules & Labels reloads.
    public var onRulesChanged: @MainActor () -> Void = {}
    /// The user's own addresses, lowercased. They are never muted.
    public var ownAddresses: @MainActor () -> Set<String> = { [] }
    /// Marks the conversation Done with Mute's toast; true when a Done started. `onUndo` runs
    /// when that Done is undone (Z or the toast's Undo). The root view sets it.
    public var markDone: @MainActor (_ messageID: String, _ onUndo: @escaping @MainActor () -> Void) -> Bool = { _, _ in false }
    /// Moves a conversation back to its account's Inbox (Unmute). The root view sets it.
    public var moveToInbox: @MainActor (_ messageID: String) -> Void = { _ in }
    /// Whether VoiceOver runs as a mute toast shows. Tests replace it.
    var isVoiceOverRunning: @MainActor () -> Bool = { MailAnnouncement.isVoiceOverRunning }

    private let operations: BlockRuleOperations
    private let lookups: MailRuleLookups
    private let now: () -> Date
    private var storeChanges: AnyCancellable?

    public init(
        operations: BlockRuleOperations,
        now: @escaping () -> Date = Date.init,
        storeChanges: AnyPublisher<MailStoreChangeScope, Never> = MailStoreChangeSignal.mainThreadPublisher()
    ) {
        self.operations = operations
        self.lookups = MailRuleLookups(policy: operations.policy)
        self.now = now
        // Rule writes post `.all`; an account removal posts `.accounts` (and drops its rules).
        self.storeChanges = storeChanges.sink { [weak self] scope in
            guard scope == .all || scope == .accounts else { return }
            MainActor.assumeIsolated { self?.reload() }
        }
        reload()
    }

    /// Reads the rules again. A failed read (or a core that can't index them) keeps the last index.
    public func reload() {
        guard let rules = try? operations.rules(), lookups.update(rules: rules) else { return }
        if lookups.index != index { index = lookups.index }
    }

    public func isMuted(_ target: MuteTarget) -> Bool {
        rule(for: target) != nil
    }

    /// The mute rule for `target`, if it is muted.
    public func rule(for target: MuteTarget) -> MailRule? {
        lookups.rule(Self.lookup(target))
    }

    /// The mute of the conversation rooted at `rootMessageID` in `accountID`; with no account, the lowest-id one in
    /// any account.
    public func threadRule(rootMessageID: String, accountID: AccountID?) -> MailRule? {
        lookups.rule(.muteThread(rootMessageID: rootMessageID, accountID: accountID))
    }

    /// The thread mute a conversation falls under: one of whose messages carries a muted root in its Message-ID,
    /// In-Reply-To or References, in `accountID`'s mail when it is given.
    public func threadRule(matching messages: [MessageSummary], accountID: AccountID?) -> MailRule? {
        lookups.rule(.muteThreadMatching(messages: messages, accountID: accountID))
    }

    /// Saves the mute rule. A conversation (`conversationMessageID`) is also marked Done, with
    /// Done's toast; a sender's existing mail is left alone.
    public func mute(_ target: MuteTarget, conversationMessageID: String?) async {
        if case .sender(let address) = target, ownAddresses().contains(EmailAddress.normalized(address)) {
            failure = "You can't mute your own address."
            return
        }
        guard !isMuted(target) else { return }
        let rule: MailRule
        do {
            rule = try operations.policy.muteRule(for: target, now: now())
            try operations.save(rule)
        } catch {
            failure = "Couldn't mute \(Self.label(of: target))."
            return
        }
        reload()
        onRulesChanged()
        var viaDone = false
        if case .thread = target, let conversationMessageID {
            viaDone = markDone(conversationMessageID) { [weak self] in self?.doneWasUndone(ruleID: rule.id) }
        }
        if viaDone {
            // Done's toast takes over; an older mute's toast goes, so its Undo can't be
            // mistaken for this one's.
            dismissToast()
        } else {
            let window = isVoiceOverRunning() ? BlockSenderController.voiceOverUndoWindow : BlockSenderController.undoWindow
            show(MuteToast(title: Self.toastTitle(for: rule), expiresAt: now().addingTimeInterval(window), ruleID: rule.id))
        }
    }

    /// The Mute toast's Undo: deletes exactly the rule that toast made (here and, through the
    /// sync tombstone, on the Node). A mute that went with a Done is undone by Done's toast or
    /// Z instead, whose hook deletes its rule.
    public func undoMute(ruleID: String) async {
        await undoMuteRule(ruleID)
    }

    /// `undoMute`, saying whether the rule went.
    @discardableResult
    private func undoMuteRule(_ ruleID: String) async -> Bool {
        if toast?.ruleID == ruleID { dismissToast() }
        return deleteRules([ruleID], failure: "Couldn't remove the rule that mutes this.")
    }

    /// Unmute deletes the rule and its copies (two devices that muted the same thing). For a
    /// conversation, `restoreToInboxMessageID` moves it back to the Inbox.
    public func unmute(ruleID: String, restoreToInboxMessageID: String?) async {
        if toast?.ruleID == ruleID { dismissToast() }
        let ids = (try? copies(of: ruleID)) ?? [ruleID]
        guard deleteRules(ids, failure: "Couldn't unmute.") else { return }
        if let restoreToInboxMessageID { moveToInbox(restoreToInboxMessageID) }
    }

    /// `ruleID` and every other mute of the same target (the root in one account, or the address), as the core
    /// finds them: each round asks for the target's mute among the rules not yet taken.
    private func copies(of ruleID: String) throws -> [String] {
        var rules = try operations.rules()
        guard let rule = rules.first(where: { $0.id == ruleID }),
              let target = try operations.policy.index(rules: [rule]).mutes.first?.target else { return [ruleID] }
        var ids = [ruleID]
        rules.removeAll { $0.id == ruleID }
        while let next = try operations.policy.index(rules: rules, lookups: [Self.lookup(target)]).answers.first?.ruleID {
            ids.append(next)
            rules.removeAll { $0.id == next }
        }
        return ids.sorted()
    }

    /// The toast went: its time was up, it was dismissed, or (`keepingUndo`) a newer toast took its place, which
    /// leaves the mute on the undo stack (⌘Z) until its window ends.
    public func dismissToast(keepingUndo: Bool = false) {
        if !keepingUndo { undoLedger?.endHost(toast?.undoEntryID) }
        toast = nil
    }

    /// The Done that went with a mute was undone (Z or its toast): the rule goes too.
    private func doneWasUndone(ruleID: String) {
        deleteRules([ruleID], failure: "Couldn't remove the rule that mutes this.")
    }

    @discardableResult
    private func deleteRules(_ ids: [String], failure message: String) -> Bool {
        defer {
            reload()
            onRulesChanged()
        }
        do {
            for id in ids { try operations.delete(id) }
            return true
        } catch {
            failure = message
            return false
        }
    }

    /// The lookup that finds `target`'s mute.
    private static func lookup(_ target: MuteTarget) -> MailRuleLookup {
        switch target {
        case .thread(let root, _, let accountID): .muteThread(rootMessageID: root, accountID: accountID)
        case .sender(let address): .muteSender(address: address)
        }
    }

    private static func label(of target: MuteTarget) -> String {
        switch target {
        case .thread: "this conversation"
        case .sender(let address): EmailAddress.normalized(address)
        }
    }

    /// "Muted", or "Muted <address>" with the address as the rule stores it.
    static func toastTitle(for rule: MailRule) -> String {
        guard let condition = rule.conditions.first, condition.field == .from else { return "Muted" }
        return "Muted \(condition.value)"
    }

    /// Shows `toast` until the window's toast slot lets it go (`dismissToast`); its ⌘Z entry closes at `expiresAt`.
    private func show(_ toast: MuteToast) {
        undoLedger?.endHost(self.toast?.undoEntryID)
        var toast = toast
        let ruleID = toast.ruleID
        toast.undoEntryID = undoLedger?.registerHost(
            UndoLedger.HostAction(kind: .mute, expiresAt: toast.expiresAt) { [weak self] in
                guard let self else { return false }
                return await self.undoMuteRule(ruleID)
            },
            title: toast.title
        )
        self.toast = toast
    }
}
