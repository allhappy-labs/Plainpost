import Foundation

/// Where the turn-on flow stands on this device. It holds no secret.
public struct PlainpostSyncJournal: Codable, Equatable, Sendable {
    public var clientRequestID: UUID?
    public var started: Bool
    public var searchAnswered: Bool
    public var accountsOffered: Bool
    /// The warning email was asked: answered or skipped, it isn't asked again in this turn-on.
    public var warningEmailAsked = false
    /// A recovery key was offered: saved or skipped, it isn't offered again in this turn-on.
    public var recoveryKeyAsked = false
    public var erasingTenantID: String?
    /// The Node this device was a member of when the erase began (nil when none): only that
    /// Node is ever left for the erase, never one joined or created since.
    public var erasingNodeID: String?
    public var appPasswordAccounts: [String]
    /// Outlook accounts this device connected: the erase confirmation links to Microsoft's app
    /// permissions pages for them.
    public var outlookAccounts: [String] = []
    public var addAgainAccounts: [String]
    /// The erase finished and its confirmation (revoke link, accounts to add again) hasn't been
    /// closed yet. Optional so journals written before it still decode.
    public var eraseFinished: Bool?
    /// The person closed the flow before Ready (Not now, a swipe down): a launch or a foreground
    /// never opens it again; only an entry point they choose does (Settings, the banner, a
    /// feature that needs Plainpost Sync).
    public var dismissed: Bool
    /// The last status Central answered carried billing (review N5): only then does a launch read
    /// status again, so with billing off a launch asks Central nothing it didn't before.
    public var billingKnown = false

    public init(
        clientRequestID: UUID? = nil, started: Bool = false, searchAnswered: Bool = false, accountsOffered: Bool = false,
        erasingTenantID: String? = nil, erasingNodeID: String? = nil, appPasswordAccounts: [String] = [], addAgainAccounts: [String] = [],
        eraseFinished: Bool? = nil, dismissed: Bool = false
    ) {
        self.clientRequestID = clientRequestID
        self.started = started
        self.searchAnswered = searchAnswered
        self.accountsOffered = accountsOffered
        self.erasingTenantID = erasingTenantID
        self.erasingNodeID = erasingNodeID
        self.appPasswordAccounts = appPasswordAccounts
        self.addAgainAccounts = addAgainAccounts
        self.eraseFinished = eraseFinished
        self.dismissed = dismissed
    }

    /// A new request is a new tenant: its questions come again.
    public mutating func resetForNewRequest(id: UUID) {
        clientRequestID = id
        searchAnswered = false
        warningEmailAsked = false
        recoveryKeyAsked = false
        accountsOffered = false
    }

    /// An erase ends the turn-on of the tenant it erases: nothing reopens it at a launch, and
    /// only a turn-on started after this (a new tenant) is kept when the erase finishes.
    public mutating func endTurnOnForErase() {
        started = false
        dismissed = false
    }

    /// The fields added after the first P1-6 build (`eraseFinished`, `erasingNodeID`,
    /// `dismissed`) may be missing from a journal an earlier build saved: it still decodes, so an
    /// erase underway or an unread confirmation is never forgotten.
    public init(from decoder: any Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        clientRequestID = try container.decodeIfPresent(UUID.self, forKey: .clientRequestID)
        started = try container.decode(Bool.self, forKey: .started)
        searchAnswered = try container.decode(Bool.self, forKey: .searchAnswered)
        accountsOffered = try container.decode(Bool.self, forKey: .accountsOffered)
        warningEmailAsked = try container.decodeIfPresent(Bool.self, forKey: .warningEmailAsked) ?? false
        erasingTenantID = try container.decodeIfPresent(String.self, forKey: .erasingTenantID)
        erasingNodeID = try container.decodeIfPresent(String.self, forKey: .erasingNodeID)
        appPasswordAccounts = try container.decode([String].self, forKey: .appPasswordAccounts)
        outlookAccounts = try container.decodeIfPresent([String].self, forKey: .outlookAccounts) ?? []
        addAgainAccounts = try container.decode([String].self, forKey: .addAgainAccounts)
        eraseFinished = try container.decodeIfPresent(Bool.self, forKey: .eraseFinished)
        dismissed = try container.decodeIfPresent(Bool.self, forKey: .dismissed) ?? false
        billingKnown = try container.decodeIfPresent(Bool.self, forKey: .billingKnown) ?? false
    }
}

public protocol PlainpostSyncJournalStoring: Sendable {
    func load() -> PlainpostSyncJournal
    func save(_ journal: PlainpostSyncJournal)
}

public final class UserDefaultsPlainpostSyncJournalStore: PlainpostSyncJournalStoring, @unchecked Sendable {
    public static let key = "plainpost.hostedSync.journal.v1"
    private let defaults: UserDefaults

    public init(defaults: UserDefaults = .standard) { self.defaults = defaults }

    public func load() -> PlainpostSyncJournal {
        guard let data = defaults.data(forKey: Self.key),
              let journal = try? JSONDecoder().decode(PlainpostSyncJournal.self, from: data) else { return PlainpostSyncJournal() }
        return journal
    }

    public func save(_ journal: PlainpostSyncJournal) {
        guard let data = try? JSONEncoder().encode(journal) else { return }
        defaults.set(data, forKey: Self.key)
    }
}
