import Foundation
import PlainpostAccountProtocol
import os

/// The one writer of the notification filter the iPhone keeps for its extension. Writes run
/// one at a time and always write the newest record; a write that fails is tried again until
/// it lands, and counts as published only then. Each runtime publishes its own accounts' filters:
/// they are merged by account with those already saved, so a Node account's runtime and the
/// device's don't overwrite each other, and accounts no longer on the device are dropped.
actor NotificationMailFilterWriter {
    struct Storage: Sendable {
        let load: @Sendable () throws -> NotificationMailFilterRecord?
        let save: @Sendable (NotificationMailFilterRecord) throws -> Void
    }

    private let storage: Storage
    private let retryDelay: Duration
    private var pending: NotificationMailFilterRecord?
    /// The device's accounts as the newest record was handed in; nil keeps every saved account.
    private var liveAddresses: Set<String>?
    /// The newest sequence handed to `publish`: tasks can reach the actor out of order.
    private var newestSequence = Int.min
    private var isDraining = false
    /// The last record saved.
    private(set) var written: NotificationMailFilterRecord?

    init(storage: Storage, retryDelay: Duration = .seconds(5)) {
        self.storage = storage
        self.retryDelay = retryDelay
    }

    /// Writes `record` after any write under way, replacing one still waiting. A record with an
    /// older `sequence` than one already handed in is dropped.
    func publish(_ record: NotificationMailFilterRecord, sequence: Int? = nil, liveAddresses: Set<String>? = nil) {
        if let sequence {
            guard sequence > newestSequence else { return }
            newestSequence = sequence
        }
        pending = record
        self.liveAddresses = liveAddresses
        guard !isDraining else { return }
        isDraining = true
        Task { await drain() }
    }

    /// Returns once nothing is waiting to be written.
    func settled() async {
        while isDraining { try? await Task.sleep(for: .milliseconds(10)) }
    }

    private func drain() async {
        while let record = pending {
            pending = nil
            do {
                let stored = try storage.load()
                let merged = Self.merge(record, into: stored, liveAddresses: liveAddresses)
                if merged != stored { try storage.save(merged) }
                written = merged
            } catch {
                // A newer record waiting replaces this one; otherwise it goes again.
                if pending == nil { pending = record }
                try? await Task.sleep(for: retryDelay)
            }
        }
        isDraining = false
    }

    /// The newest record's accounts, with the accounts it doesn't name kept from `stored`, less
    /// any no longer among `liveAddresses` (canonical).
    static func merge(
        _ record: NotificationMailFilterRecord, into stored: NotificationMailFilterRecord?, liveAddresses: Set<String>? = nil
    ) -> NotificationMailFilterRecord {
        var accounts = (stored?.accounts ?? [:]).merging(record.accounts) { _, newest in newest }
        if let liveAddresses { accounts = accounts.filter { liveAddresses.contains($0.key) } }
        return NotificationMailFilterRecord(accounts: accounts)
    }
}

extension NotificationMailFilterWriter {
    /// The device's accounts, canonical, for `publish(liveAddresses:)`: `addresses` reads their addresses. Nil, which
    /// keeps every saved account, when they don't read: an empty set would take every account out of the saved
    /// filter, the newest record's too, and the extension would alert every new mail.
    static func liveAddresses(_ addresses: () throws -> [String]) -> Set<String>? {
        do {
            return Set(try addresses().map(NotificationMailFilter.canonical))
        } catch {
            notificationMailFilterLogger.error("notification_filter_accounts_unreadable error=\(String(reflecting: error), privacy: .public)")
            return nil
        }
    }
}

private let notificationMailFilterLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "notification-filter")

/// Orders the records the main actor hands the writer.
@MainActor
enum NotificationMailFilterSequence {
    private static var last = 0
    static func next() -> Int {
        last += 1
        return last
    }
}

#if os(iOS)
extension NotificationMailFilterWriter {
    /// The keychain group the app and its notification extension share.
    static let keychain = NotificationMailFilterWriter(storage: Storage(
        load: { try sharedStore().loadMailFilterThrowing() },
        save: { try sharedStore().saveMailFilter($0) }
    ))

    private static func sharedStore() -> NotificationSharedKeychainStore {
        let group = Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String
        return NotificationSharedKeychainStore(accessGroup: group)
    }
}
#endif

#if os(iOS)
extension NotificationFilterRecordConsumer {
    /// The device ID this iPhone's Sync Node pushes to: its first Node push context's (#76: one per membership), which
    /// the Node handed back when it registered the device's push route. Nil while no Node pushes to this device.
    static func nodePushRecipientDeviceID() -> String? {
        let group = Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String
        guard let data = try? NotificationSharedKeychainStore(accessGroup: group).load(account: NotificationServicePresentation.nodeAccountContextAccount),
              let context = try? NotificationMailboxContextRecord.decodeNodeContexts(data).first,
              context.logicalMailboxID == NotificationMailboxContextRecord.anyMailbox else { return nil }
        return context.recipientDeviceID
    }
}
#endif
