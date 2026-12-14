import Combine
import Foundation
import PlainpostDB

/// A person a recipient field can offer as the user types.
struct RecipientSuggestion: Equatable, Identifiable, Sendable {
    enum Source: Equatable, Sendable { case contact, recent }

    /// The normalized address.
    let id: String
    let name: String?
    let address: String
    let source: Source
    /// When the newest message with them was sent; nil when the account hasn't mailed them.
    var lastSeen: Date? = nil
    /// How many recent messages were with them; 0 for a contact never mailed.
    var messageCount: Int = 0

    /// "emailed 2d ago", from the newest message with them; nil when there's none.
    func hint(now: Date) -> String? {
        guard let lastSeen else { return nil }
        let seconds = max(0, now.timeIntervalSince(lastSeen))
        let days = Int(seconds / 86_400)
        let age = switch days {
        case 0: seconds < 3_600 ? "just now" : "today"
        case 1: "yesterday"
        case 2..<7: "\(days)d ago"
        case 7..<60: "\(days / 7)w ago"
        case 60..<730: "\(days / 30)mo ago"
        default: "\(days / 365)y ago"
        }
        return "emailed \(age)"
    }
}

/// Recipient suggestions for a composer: Contacts and the people the session's accounts have
/// mailed with, one row per address, ranked by how lately times how often they were mailed.
///
/// Nothing loads until a host asks. A host calls `refreshCorrespondents()` when it opens a
/// composer, so people mailed since the last open appear, and `prepareContactsIfNeeded()` when
/// a recipient field first gets focus: that loads recent correspondents if nothing has, and is
/// the only place the provider asks for Contacts access. The root's composer (the macOS app's)
/// reads Contacts from the environment and never calls either, so there it costs nothing.
@MainActor
final class RecipientSuggestionProvider: ObservableObject {
    /// The cached recent correspondents, newest first.
    @Published private(set) var correspondents: [Correspondent] = []

    /// The groups of people the same recent mail went between, from the same load. Nothing
    /// on screen shows them, so they aren't published.
    private(set) var participantSets: [ParticipantSet] = [] {
        didSet { participantIndex = ParticipantIndex(participantSets) }
    }
    private var participantIndex = ParticipantIndex([])
    /// The last load's `knowsParticipantSets`: false leaves every group unknown.
    private var knowsParticipantSets = false
    /// Whether a history load has finished, so `haveCorresponded` can answer. Published so a
    /// composer that asked too early checks again once it lands.
    @Published private(set) var hasLoadedHistory = false

    private(set) var contacts: ContactDirectoryModel
    /// Made without a Contacts directory (`.unavailable()`), waiting for the host's.
    private(set) var awaitsContacts: Bool

    private let loadHistory: () async -> CorrespondentHistory
    /// A load has succeeded (its groups are known). A failed or partial one leaves it false,
    /// so the next focus or open loads again.
    private(set) var hasLoadedCorrespondents = false
    /// When the last successful load finished, for `refreshIfStale`.
    private(set) var lastLoadedAt: Date?
    var now: () -> Date = Date.init
    private var scheduledRefresh: Task<Void, Never>?
    private var latestRefresh = 0
    private var contactChanges: AnyCancellable?

    convenience init(contacts: ContactDirectoryModel?, correspondents: @escaping () async -> [Correspondent]) {
        self.init(contacts: contacts, history: { CorrespondentHistory(correspondents: await correspondents()) })
    }

    /// `contacts` nil: none yet; `useContacts` gives it the host's (the Mac's comes from the
    /// environment, which isn't there when the provider is made).
    init(contacts: ContactDirectoryModel?, history: @escaping () async -> CorrespondentHistory) {
        self.contacts = contacts ?? .unavailable()
        self.awaitsContacts = contacts == nil
        self.loadHistory = history
        observeContacts()
    }

    /// Takes the host's Contacts directory when this provider was made without one.
    func useContacts(_ model: ContactDirectoryModel?) {
        guard awaitsContacts, let model else { return }
        awaitsContacts = false
        contacts = model
        observeContacts()
        objectWillChange.send()
    }

    private func observeContacts() {
        // Suggestions read the Contacts snapshot, so its changes are this provider's changes.
        contactChanges = contacts.objectWillChange.sink { [weak self] _ in
            self?.objectWillChange.send()
        }
    }

    /// Call when a recipient field first gets focus. Loads recent correspondents if nothing has
    /// yet, then asks for Contacts access if the user hasn't decided; once they have, it never
    /// asks again.
    func prepareContactsIfNeeded() async {
        if !hasLoadedCorrespondents {
            await refreshCorrespondents()
        }
        guard contacts.snapshot.authorization == .notDetermined else { return }
        await contacts.requestAccessAndRefresh()
    }

    /// Reloads recent correspondents. When refreshes overlap, the newest one's result wins.
    func refreshCorrespondents() async {
        latestRefresh += 1
        let refresh = latestRefresh
        let loaded = await loadHistory()
        guard refresh == latestRefresh else { return }
        if loaded.knowsParticipantSets {
            hasLoadedCorrespondents = true
            lastLoadedAt = now()
        }
        if loaded.participantSets != participantSets { participantSets = loaded.participantSets }
        knowsParticipantSets = loaded.knowsParticipantSets
        if !hasLoadedHistory { hasLoadedHistory = true }
        guard loaded.correspondents != correspondents else { return }
        correspondents = loaded.correspondents
    }

    /// Reloads when nothing has loaded successfully yet, or the last load is older than
    /// `maxAge` seconds (an inline reply opening, the app coming back).
    func refreshIfStale(maxAge: TimeInterval = 180) async {
        if hasLoadedCorrespondents, let lastLoadedAt, now().timeIntervalSince(lastLoadedAt) < maxAge { return }
        await refreshCorrespondents()
    }

    /// Mail changed: reloads once things settle, so a burst of changes is one load.
    func scheduleRefresh(after delay: Duration = .seconds(5)) {
        guard hasLoadedCorrespondents || lastLoadedAt != nil || latestRefresh > 0 else { return }
        scheduledRefresh?.cancel()
        scheduledRefresh = Task { [weak self] in
            try? await Task.sleep(for: delay)
            guard !Task.isCancelled else { return }
            await self?.refreshCorrespondents()
        }
    }

    /// Loads recent correspondents and their groups once, without asking for Contacts access:
    /// a composer opened with recipients already in it (a reply all) needs the groups before
    /// any field is focused.
    func loadHistoryIfNeeded() async {
        guard !hasLoadedCorrespondents else { return }
        await refreshCorrespondents()
    }

    /// Whether some recent message went between all of `addresses` (and maybe others too),
    /// compared ignoring case. The composer asks when a recipient chip is committed, so it
    /// reads an index built once per load rather than walking every group.
    /// Nil until the first history load finishes, and when it couldn't read enough mail to
    /// know: not known, so nothing is flagged.
    func haveCorresponded(together addresses: Set<String>) -> Bool? {
        guard hasLoadedHistory, knowsParticipantSets else { return nil }
        return participantIndex.contains(addresses)
    }

    /// Each address's groups, so a lookup only reads the groups its rarest address is in.
    struct ParticipantIndex {
        private let sets: [Set<String>]
        private let byAddress: [String: [Int]]

        init(_ participantSets: [ParticipantSet]) {
            sets = participantSets.map(\.addresses)
            var byAddress: [String: [Int]] = [:]
            for (index, set) in sets.enumerated() {
                for address in set { byAddress[address, default: []].append(index) }
            }
            self.byAddress = byAddress
        }

        /// True when one group holds every address. An empty request is trivially held.
        func contains(_ addresses: Set<String>) -> Bool {
            let wanted = Set(addresses.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() })
            guard !wanted.isEmpty else { return true }
            var candidates: [Int]?
            for address in wanted {
                guard let groups = byAddress[address] else { return false }
                if groups.count < candidates?.count ?? .max { candidates = groups }
            }
            return candidates?.contains { wanted.isSubset(of: sets[$0]) } ?? false
        }
    }

    /// Up to `limit` suggestions for `query` from the current Contacts snapshot and the cached
    /// correspondents, leaving out `excluding` (addresses already in the field).
    func suggestions(matching query: String, excluding: Set<String>, limit: Int = 8, now: Date = Date()) -> [RecipientSuggestion] {
        Self.merge(
            contactMatches: contacts.snapshot.suggestions(matching: query, excluding: excluding, limit: limit),
            recent: correspondents,
            query: query,
            excluding: excluding,
            limit: limit,
            now: now
        )
    }

    /// Names known for `address`, best first, for template variables.
    func knownNames(for address: String) -> [String] {
        Self.knownNames(for: address, correspondents: correspondents, contact: contacts.snapshot.contact(for: address))
    }

    /// The newest name a recent correspondent gave `address`, then its Contacts name. Blank
    /// names are left out.
    nonisolated static func knownNames(for address: String, correspondents: [Correspondent], contact: MailContact?) -> [String] {
        let key = MailContact.normalizedEmail(address)
        let recent = correspondents.first { MailContact.normalizedEmail($0.address) == key }?.displayName
        return [recent, contact?.displayName]
            .compactMap { $0 }
            .filter { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    }

    /// Contacts matching `query` and recent correspondents whose name has a word, or whose
    /// address, starting with it, ranked by `rank`. Ties keep Contacts first (in the snapshot's
    /// order), then correspondents in their stored order. Addresses compare normalized; an
    /// excluded or already taken address is skipped, and an empty query suggests no one.
    nonisolated static func merge(
        contacts: [MailContact],
        recent: [Correspondent],
        query: String,
        excluding: Set<String>,
        limit: Int,
        now: Date = Date()
    ) -> [RecipientSuggestion] {
        merge(
            contactMatches: ContactDirectorySnapshot(authorization: .authorized, contacts: contacts)
                .suggestions(matching: query, excluding: excluding, limit: limit),
            recent: recent,
            query: query,
            excluding: excluding,
            limit: limit,
            now: now
        )
    }

    /// What a matching contact scores at least: as much as one message a week ago. A contact
    /// stays above mail seen once and long ago (newsletters, one-off senders), while someone
    /// mailed often or lately still ranks above it.
    nonisolated static let contactFloor = 0.5

    /// A suggestion's rank: `score`, raised to `contactFloor` for a contact.
    nonisolated static func rank(_ suggestion: RecipientSuggestion, now: Date) -> Double {
        let mailed = score(lastSeen: suggestion.lastSeen, messageCount: suggestion.messageCount, now: now)
        return suggestion.source == .contact ? max(mailed, contactFloor) : mailed
    }

    /// How strongly to suggest someone: how often (log-damped, so a newsletter's hundred
    /// messages don't bury a colleague) times how lately (halving after a week). Someone never
    /// mailed scores 0; a message without a date counts as old.
    nonisolated static func score(lastSeen: Date?, messageCount: Int, now: Date) -> Double {
        guard messageCount > 0 else { return 0 }
        let frequency = log2(1 + Double(messageCount))
        guard let lastSeen else { return frequency * 0.05 }
        let ageDays = max(0, now.timeIntervalSince(lastSeen)) / 86_400
        return frequency / (1 + ageDays / 7)
    }

    private nonisolated static func merge(
        contactMatches: [MailContact],
        recent: [Correspondent],
        query rawQuery: String,
        excluding: Set<String>,
        limit: Int,
        now: Date
    ) -> [RecipientSuggestion] {
        let query = searchValue(rawQuery)
        guard !query.isEmpty, limit > 0 else { return [] }
        var history: [String: Correspondent] = [:]
        for correspondent in recent {
            let key = MailContact.normalizedEmail(correspondent.address)
            if history[key] == nil { history[key] = correspondent }
        }
        var taken = Set(excluding.map(MailContact.normalizedEmail))
        var candidates: [RecipientSuggestion] = []
        for contact in contactMatches {
            let address = MailContact.normalizedEmail(contact.emailAddress)
            guard taken.insert(address).inserted else { continue }
            // A contact without a name is listed under its address.
            let name = searchValue(contact.displayName) == address ? nil : contact.displayName
            let mailed = history[address]
            candidates.append(RecipientSuggestion(
                id: address, name: name, address: contact.emailAddress, source: .contact,
                lastSeen: mailed?.lastSeen, messageCount: mailed?.messageCount ?? 0
            ))
        }
        for correspondent in recent {
            let address = MailContact.normalizedEmail(correspondent.address)
            guard MailContact.isPlausibleEmailAddress(address),
                  matches(correspondent, query: query),
                  taken.insert(address).inserted else { continue }
            candidates.append(RecipientSuggestion(
                id: address,
                name: correspondent.displayName,
                address: correspondent.address,
                source: .recent,
                lastSeen: correspondent.lastSeen,
                messageCount: correspondent.messageCount
            ))
        }
        let ranked = candidates.enumerated().sorted { lhs, rhs in
            let left = rank(lhs.element, now: now)
            let right = rank(rhs.element, now: now)
            return left != right ? left > right : lhs.offset < rhs.offset
        }
        return ranked.prefix(limit).map(\.element)
    }

    private nonisolated static func matches(_ correspondent: Correspondent, query: String) -> Bool {
        if searchValue(correspondent.address).hasPrefix(query) { return true }
        guard let name = correspondent.displayName else { return false }
        let fullName = searchValue(name)
        if fullName.hasPrefix(query) { return true }
        return fullName
            .split(whereSeparator: { !$0.isLetter && !$0.isNumber })
            .contains { $0.hasPrefix(query) }
    }

    /// Lowercased and folded as the Contacts search folds, so "elo" finds "Élodie".
    private nonisolated static func searchValue(_ value: String) -> String {
        value
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .folding(
                options: [.caseInsensitive, .diacriticInsensitive, .widthInsensitive],
                locale: Locale(identifier: "en_US_POSIX")
            )
            .lowercased()
    }
}
