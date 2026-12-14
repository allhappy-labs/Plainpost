import Foundation
import PlainpostCore
import PlainpostDB

/// How both apps word a sync's work and its health (docs/plans/2026-11-20-sync-priority-and-health.md).
/// The decisions are the core's (which pass runs first, whether a failure is retried quietly or shown);
/// this only words them, once, for the Mac's hint strip and Activity list and the iPhone's status line
/// and rows.
public enum SyncStatusPresentation {
    /// A mailbox as people know it: "Inbox" for INBOX, else the core's display name, else the
    /// path's last component ("[Gmail]/Sent Mail" is "Sent Mail").
    public static func mailboxName(path: String, name: String?) -> String {
        if path.caseInsensitiveCompare("INBOX") == .orderedSame { return "Inbox" }
        if let name, !name.isEmpty { return name }
        let parts = path.split(whereSeparator: { $0 == "/" || $0 == "." }).filter { !$0.isEmpty }
        return parts.last.map(String.init) ?? path
    }

    /// What a running sync does, by mailbox: "Downloading Sent Mail · 200 of 808",
    /// "Downloading Archive history · 1,200 of 9,000", "Checking Inbox…". Nil when the sync names
    /// no mailbox.
    static func activityLine(_ progress: AccountSyncProgress, locale: Locale = .current) -> String? {
        guard let path = progress.mailboxPath else { return nil }
        let mailbox = mailboxName(path: path, name: progress.mailboxName)
        let counts = zip(progress.completed, progress.total).map { completed, total in
            " · \(completed.formatted(.number.locale(locale))) of \(total.formatted(.number.locale(locale)))"
        }
        switch progress.activity ?? .downloading {
        case .checking:
            return "Checking \(mailbox)…"
        case .downloading:
            return "Downloading \(mailbox)" + (counts ?? "…")
        case .history:
            return "Downloading \(mailbox) history" + (counts ?? "…")
        }
    }

    private static func zip(_ a: Int?, _ b: Int?) -> (Int, Int)? {
        guard let a, let b, b > 0 else { return nil }
        return (a, b)
    }

    /// A sync failure worth showing: the core's health says failing. A transient failure the core
    /// still retries (`retrying`) and a healthy account show nothing.
    struct Problem: Equatable, Sendable {
        let accountID: AccountID
        /// "Couldn't sync me@example.com".
        let title: String
        /// What's wrong and what to do: "Gmail refused the app password for me@example.com.
        /// Update it in Settings."
        let message: String
        /// The fix is in the account's Settings (a password, a sign-in), not a retry.
        let opensSettings: Bool
        /// The failure needs the user (not a connection that's down): it may raise one local
        /// notification per episode (`SyncFailureAlerts`).
        let alerts: Bool
        /// The episode: the same problem since the same moment is the same failure.
        let episode: String
    }

    /// The quiet line after the user's own refresh while the core retries a transient failure:
    /// no failure row, no alert. Nil when no account is retrying.
    static func retryNote(_ healths: [AccountSyncHealth]) -> String? {
        let retrying = healths.filter { $0.state == .retrying }
        guard !retrying.isEmpty else { return nil }
        return retrying.contains { $0.problem == "offline" }
            ? "Offline · Plainpost will retry" : "Not updated yet · Plainpost will retry"
    }

    static func problem(_ health: AccountSyncHealth, accountTitle: String?) -> Problem? {
        guard health.state == .failing else { return nil }
        let account = accountTitle ?? "mail"
        let reason = health.reason?.trimmingCharacters(in: .whitespacesAndNewlines).nilIfEmpty
            ?? "Plainpost couldn't update \(account)."
        let instruction: String?
        switch health.action {
        case "updatePassword": instruction = "Update it in Settings."
        case "signInAgain": instruction = "Sign in again in Settings."
        case "checkServerSettings": instruction = "Check the account's server settings in Settings."
        case "checkAccount": instruction = "Check the account with your provider, then try again."
        case "retry": instruction = "Plainpost keeps trying."
        default: instruction = nil
        }
        let opensSettings = ["updatePassword", "signInAgain", "checkServerSettings"].contains(health.action ?? "")
        return Problem(
            accountID: health.accountID,
            title: "Couldn't sync \(account)",
            message: [reason, instruction].compactMap { $0 }.joined(separator: " "),
            opensSettings: opensSettings,
            alerts: !["retry", "none", ""].contains(health.action ?? ""),
            episode: "\(health.problem ?? "other")@\(Int(health.since?.timeIntervalSince1970 ?? 0))"
        )
    }
}

extension SyncStatusPresentation {
    /// What a failed host sync of `accountID` says (the iPhone's Direct sync): the core's health
    /// when it names the failure, else `fallback`.
    public static func failureMessage(
        store: SQLiteMailStore, accountID: AccountID, accountTitle: String?, fallback: String
    ) -> String {
        guard let health = (try? store.accountSyncHealth())?.first(where: { $0.accountID == accountID }),
              let problem = problem(health, accountTitle: accountTitle) else { return fallback }
        return problem.message
    }
}

private extension String {
    var nilIfEmpty: String? { isEmpty ? nil : self }
}
