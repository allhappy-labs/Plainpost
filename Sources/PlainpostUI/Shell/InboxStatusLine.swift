import Foundation

/// The sync status the apps put into words (spec §4.3; docs/plans/2026-11-20-sync-priority-and-health.md).
///
/// `text` is what a running sync does, by mailbox ("Downloading Sent Mail · 200 of 808", "Checking Inbox…"), else one
/// sync's counted progress ("Updating 1,240 of 8,300"), "Updating…" while a sync runs without either, and nothing
/// while none runs. Unrelated mailboxes or accounts are never summed into one number: the first sync that says what
/// it does speaks. It is the header indicator's label (`MailSyncIndicator`).
///
/// The status line (the iPhone's capsule above the pill, the Mac's hint strip) speaks only for a long sync
/// (`MailActivity.isLong`): a routine check or a small catch-up is the header indicator alone, never a line.
enum InboxStatusLine {
    static func text(activities: [MailActivity], locale: Locale = .current) -> String? {
        let syncs = activities.filter { $0.kind == .sync }
        guard !syncs.isEmpty else { return nil }
        if let line = syncs.lazy.compactMap(\.statusLine).first { return line }
        guard let counted = syncs.lazy.compactMap(\.progress).first(where: { $0.total > 0 }) else { return "Updating…" }
        return "Updating \(counted.completed.formatted(.number.locale(locale))) of \(counted.total.formatted(.number.locale(locale)))"
    }

    /// A long sync that says what it does or counts its progress; nil while only routine syncs run.
    static func longSyncText(activities: [MailActivity], locale: Locale = .current) -> String? {
        let long = activities.filter { $0.kind == .sync && $0.isLong && ($0.statusLine != nil || ($0.progress?.total ?? 0) > 0) }
        return long.isEmpty ? nil : text(activities: long, locale: locale)
    }

    /// The iPhone's line above the pill: a large Done committing, else a long sync, else the quiet line after the
    /// user's refresh while the core retries a transient failure ("Offline · Plainpost will retry";
    /// `MailActivityCoordinator.retryNote`), else `fallback`, Auto Done's line, as on the Mac.
    static func phoneText(
        bulkCommit: String?, activities: [MailActivity], retryNote: String? = nil, fallback: String? = nil,
        locale: Locale = .current
    ) -> String? {
        bulkCommit ?? longSyncText(activities: activities, locale: locale) ?? retryNote ?? fallback
    }

    /// The Mac's hint-strip line: the same as the iPhone's.
    static func macText(
        bulkCommit: String?, activities: [MailActivity], fallback: String?, retryNote: String? = nil,
        locale: Locale = .current
    ) -> String? {
        phoneText(bulkCommit: bulkCommit, activities: activities, retryNote: retryNote, fallback: fallback, locale: locale)
    }
}

extension MailActivity {
    /// A sync this many messages long or more is worth a status line.
    static let longSyncThreshold = 200

    /// Worth a status line: an account's first sync, a history backfill, or a download of `longSyncThreshold`
    /// messages or more.
    var isLong: Bool {
        kind == .sync && (isFirstSync || isHistory || (progress?.total ?? 0) >= Self.longSyncThreshold)
    }
}
