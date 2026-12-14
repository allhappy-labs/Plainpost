import Foundation
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport

/// An account the Sync Node has accepted but that this device hasn't switched to it yet: the
/// Node is still catching up with it. The account stays Direct, its mail on screen, until the
/// Node's copy is ready; then the app switches it over on its own.
public struct NodePendingSwitch: Codable, Equatable, Sendable {
    /// Why automatic switching stopped for this account; nil while it waits or retries.
    public struct Problem: Codable, Equatable, Sendable {
        /// Plain words for the user.
        public let message: String
        /// A short code to report, when the message alone isn't enough.
        public let code: String?

        public init(message: String, code: String?) {
            self.message = message
            self.code = code
        }
    }

    public let accountID: AccountID
    public let recordedAt: Date
    public var problem: Problem?
    /// When the switch first failed with the Node's copy ready, since it last succeeded or
    /// waited for the Node; nil while it hasn't.
    public var failingSince: Date?

    public init(accountID: AccountID, recordedAt: Date, problem: Problem? = nil, failingSince: Date? = nil) {
        self.accountID = accountID
        self.recordedAt = recordedAt
        self.problem = problem
        self.failingSince = failingSince
    }
}

/// The pending switches of this device's Node account, kept in the app's defaults
/// so they survive a relaunch. Holds local account IDs only, never an address.
public struct NodePendingSwitchStore: @unchecked Sendable {
    private let defaults: UserDefaults
    private let key: String

    public init(defaults: UserDefaults = .standard, plainpostAccountID: String) {
        self.defaults = defaults
        key = "plainpost.sync-node.pending-switch.v1.\(plainpostAccountID)"
    }

    public func load() -> [NodePendingSwitch] {
        guard let data = defaults.data(forKey: key),
              let entries = try? JSONDecoder().decode([NodePendingSwitch].self, from: data) else { return [] }
        return entries
    }

    /// Records (or re-records, clearing any problem) a pending switch for the account.
    public func record(_ accountID: AccountID, at now: Date = Date()) {
        var entries = load().filter { $0.accountID != accountID }
        entries.append(NodePendingSwitch(accountID: accountID, recordedAt: now))
        save(entries)
    }

    /// Records a pending switch for each account that has none: one already waiting keeps
    /// its time, and one stopped with a problem keeps it until the user moves it again.
    public func recordIfAbsent(_ accountIDs: [AccountID], at now: Date = Date()) {
        var entries = load()
        let known = Set(entries.map(\.accountID))
        let added = accountIDs.filter { !known.contains($0) }
        guard !added.isEmpty else { return }
        entries += added.map { NodePendingSwitch(accountID: $0, recordedAt: now) }
        save(entries)
    }

    public func setProblem(_ problem: NodePendingSwitch.Problem?, for accountID: AccountID) {
        save(load().map { entry in
            guard entry.accountID == accountID else { return entry }
            var updated = entry
            updated.problem = problem
            return updated
        })
    }

    public func setFailingSince(_ date: Date?, for accountID: AccountID) {
        save(load().map { entry in
            guard entry.accountID == accountID, entry.failingSince != date else { return entry }
            var updated = entry
            updated.failingSince = date
            return updated
        })
    }

    public func clear(_ accountID: AccountID) {
        save(load().filter { $0.accountID != accountID })
    }

    /// Removes every entry, unless the stored entries are no longer `loaded` (something recorded meanwhile):
    /// the cut-over import's last step (`NodePendingSwitchImport`). True when the key is gone.
    @discardableResult
    public func removeAll(ifStill loaded: [NodePendingSwitch]) -> Bool {
        guard load() == loaded else { return false }
        defaults.removeObject(forKey: key)
        return true
    }

    private func save(_ entries: [NodePendingSwitch]) {
        if entries.isEmpty {
            defaults.removeObject(forKey: key)
        } else if let data = try? JSONEncoder().encode(entries) {
            defaults.set(data, forKey: key)
        }
    }
}

/// The pending switch's failure codes. The core's switcher (P6-sw) decides and records them; Swift keeps the codes
/// and the words.
public enum NodePendingSwitchPlanner {
    public enum Failure: String, Equatable, Sendable {
        case missingOnNode = "pending.missing_on_node"
        case ambiguousOnNode = "pending.ambiguous_on_node"
        /// The Node's copy is ready, but switching to it kept failing.
        case keepsFailing = "pending.keeps_failing"
    }
}

/// The pending switch's timing and words. The runner itself is the core's switcher (P6-sw); the apps follow its
/// diagnosis (`NodePendingSwitchFollower`, client-runtime B4f).
public enum NodePendingSwitchRunner {
    /// How long a switch to a ready copy may keep failing before it stops with a problem (the core's rule).
    public static let failingLimit: TimeInterval = 300

    public static func message(for failure: NodePendingSwitchPlanner.Failure) -> String {
        let w = PlainpostNodeWording.process
        switch failure {
        case .missingOnNode:
            return "\(w.yourNameCapitalized) no longer lists this account, so it stays on this \(ThisDevice.name). Move it again to try once more."
        case .ambiguousOnNode:
            return "\(w.yourNameCapitalized) has more than one copy of this account. Remove the extra one from \(w.yourName), then move it again."
        case .keepsFailing:
            return "\(w.yourNameCapitalized) is ready, but this account kept failing to switch to it, so it stays on this \(ThisDevice.name). Move it again to try once more."
        }
    }
}
