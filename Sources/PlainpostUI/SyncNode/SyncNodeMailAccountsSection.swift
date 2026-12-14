import PlainpostCore
import PlainpostAccountRuntime
import PlainpostNodeTransport
import SwiftUI
import Combine

/// How one of the Sync Node's mail accounts is doing, in the words Settings uses on every
/// device. A state a newer Sync Node reports that this app doesn't know is a problem, never
/// ready.
public enum SyncNodeAccountHealth: Equatable, Sendable {
    case ready
    case stillSyncing
    /// Degraded with a reason: the mail provider is failing the Node, not catching up.
    case cantSync
    case needsSignIn
    case problem

    /// - Parameter reason: why the Node says the account is failing; a degraded account with
    ///   one isn't catching up, it can't sync.
    public init(_ state: NodeSyncMailAccountState, reason: NodeSyncProblemReason? = nil) {
        switch state {
        case .ready: self = .ready
        case .degraded: self = reason == nil ? .stillSyncing : .cantSync
        case .authenticationRequired: self = .needsSignIn
        case .unknown: self = .problem
        }
    }

    public var title: String { title(.current) }

    public func title(_ wording: NodeWording) -> String {
        switch self {
        case .ready: "On \(wording.yourName)"
        case .stillSyncing: "Still syncing"
        case .cantSync: "Can’t sync"
        case .needsSignIn: "Needs sign-in"
        case .problem: "Problem"
        }
    }

    /// What it means and what to do.
    public var detail: String { detail(.current) }

    public func detail(_ wording: NodeWording) -> String {
        let node = wording.yourNameCapitalized
        return switch self {
        case .ready:
            "\(node) signs in to this account and keeps it synced."
        case .stillSyncing:
            "\(node) is still catching up with this account. New mail may arrive late until it’s done."
        case .cantSync:
            "\(node) can’t sync this account right now, so new mail may arrive late."
        case .needsSignIn:
            "\(node) can’t sign in to this account, so it isn’t syncing. Check that the account still works with your mail provider."
        case .problem:
            "\(node) reports a problem with this account that this version of Plainpost doesn’t recognize. Update Plainpost to see what it is."
        }
    }

    public var needsAttention: Bool { self != .ready }

    /// As a status: a check when ready, a spinner while catching up, a warning otherwise (the
    /// sidebar's triangle says the same).
    var statusKind: FormStatusKind {
        switch self {
        case .ready: .ok
        case .stillSyncing: .working
        case .cantSync, .needsSignIn, .problem: .attention
        }
    }
}

/// The Sync Node's mail accounts and how each is doing, read from the Node's account list.
/// Keeps the last list it read when a read fails.
@MainActor
public final class SyncNodeAccountsModel: ObservableObject {
    public struct Row: Equatable, Identifiable, Sendable {
        public var id: String { identity }
        public let identity: String
        public let health: SyncNodeAccountHealth
        /// What the Node says went wrong with the mail provider, for an account that needs
        /// attention; nil when it didn't say or this app doesn't know the reason.
        public let cause: String?
        /// `gmail` or `generic`; nil when not known.
        public let providerKind: String?
        /// This device's own account says this address is Outlook. The Node's list doesn't.
        public let isOutlook: Bool

        public init(identity: String, health: SyncNodeAccountHealth, cause: String? = nil, providerKind: String? = nil, isOutlook: Bool = false) {
            self.identity = identity
            self.health = health
            self.cause = health.needsAttention ? cause : nil
            self.providerKind = providerKind
            self.isOutlook = isOutlook
        }

        /// The Node can't sign in to this Gmail or Outlook account, and a sign-in on this device
        /// gives it a new one (`SyncNodeSignInAgainModel`).
        public var offersSignInAgain: Bool { health == .needsSignIn && (isGmail || isOutlook) }
        /// The Node lists it as Gmail: it signs in with an app password.
        public var isGmail: Bool { providerKind == "gmail" }
    }

    /// The Node's row for `email`, matched as the Sync Node page matches addresses.
    public func row(for email: String) -> Row? {
        let key = SyncNodeSignInAgainModel.key(email)
        return rows?.first { SyncNodeSignInAgainModel.key($0.identity) == key }
    }

    /// Nil until the Node has answered once.
    @Published public private(set) var rows: [Row]?
    /// Called when a read changes the rows, so a view built from them elsewhere (the
    /// Mailboxes sections) reloads.
    var rowsDidChange: @MainActor () -> Void = {}
    /// The addresses this device knows as Outlook accounts, as `SyncNodeSignInAgainModel.key`
    /// spells them; the host sets it.
    public var outlookAddresses: @MainActor () -> Set<String> = { [] }
    private let read: @Sendable () async -> [NodeMailAccount]?
    private var lastRead: ContinuousClock.Instant?

    /// - Parameter read: the Node's accounts; nil when they couldn't be read.
    public init(rows: [Row]? = nil, read: @escaping @Sendable () async -> [NodeMailAccount]?) {
        self.rows = rows
        self.read = read
    }

    public func refresh() async {
        lastRead = .now
        guard let accounts = await read() else { return }
        let updated = Self.rows(accounts, outlook: outlookAddresses())
        guard updated != rows else { return }
        rows = updated
        rowsDidChange()
    }

    /// Reads the list again unless a read began within `maxAge`.
    func refresh(ifOlderThan maxAge: Duration) async {
        if let lastRead, lastRead.duration(to: .now) < maxAge { return }
        await refresh()
    }

    nonisolated static func rows(_ accounts: [NodeMailAccount], outlook: Set<String> = []) -> [Row] {
        accounts.map {
            Row(identity: $0.providerIdentity, health: SyncNodeAccountHealth($0.state, reason: $0.reason), cause: $0.reason?.plainMessage,
                providerKind: $0.providerKind, isOutlook: outlook.contains(SyncNodeSignInAgainModel.key($0.providerIdentity)))
        }
    }
}

/// One row per mail account on the Sync Node page: the Node's accounts and the ones still
/// synced from this device, each once, with its state.
public struct SyncNodeMailAccountListing: Equatable, Sendable {
    public enum Status: Equatable, Sendable {
        /// On the Node, as the Node reports it.
        case onNode(SyncNodeAccountHealth, cause: String?)
        /// Synced from this device; not moved.
        case direct
        /// Moving now.
        case moving
        /// The Node has it and is catching up; this device switches when it's ready. The
        /// Node's own state when it needs something (sign-in, or a problem).
        case waitingForNode(SyncNodeAccountHealth?)
        /// Switching to the Node now.
        case switching
        /// The move or the switch failed: why, and a code to report.
        case problem(String, code: String?)
    }

    public struct Row: Equatable, Identifiable, Sendable {
        public var id: String { email.lowercased() }
        public let email: String
        public let status: Status
    }

    public let rows: [Row]

    /// Merges the Node's accounts with the device's Direct ones by address: a Direct account
    /// the Node also has shows once, as the device sees it.
    public init(
        nodeRows: [SyncNodeAccountsModel.Row],
        directAccounts: [SyncNodeAccountMoveModel.Account] = [],
        pendingSwitches: [AccountID: SyncNodeAccountMoveModel.PendingSwitch] = [:],
        results: [SyncNodeAccountMoveModel.Result] = [],
        movingEmail: String? = nil
    ) {
        func key(_ address: String) -> String { address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
        let nodeByAddress = Dictionary(nodeRows.map { (key($0.identity), $0) }, uniquingKeysWith: { first, _ in first })
        let direct = Dictionary(directAccounts.map { (key($0.email), $0) }, uniquingKeysWith: { first, _ in first })
        func directStatus(_ account: SyncNodeAccountMoveModel.Account) -> Status {
            if let movingEmail, key(movingEmail) == key(account.email) { return .moving }
            switch pendingSwitches[account.id] {
            case .switching?: return .switching
            case let .problem(message, code)?: return .problem(message, code: code)
            case .waiting?:
                let health = nodeByAddress[key(account.email)]?.health
                return .waitingForNode(health == .needsSignIn || health == .cantSync || health == .problem ? health : nil)
            case nil:
                if case let .failed(message, code)? = results.last(where: { $0.account.id == account.id })?.outcome {
                    return .problem(message, code: code)
                }
                return .direct
            }
        }
        var rows: [Row] = []
        var seen: Set<String> = []
        for node in nodeRows where seen.insert(key(node.identity)).inserted {
            if let account = direct[key(node.identity)] {
                rows.append(Row(email: account.email, status: directStatus(account)))
            } else {
                rows.append(Row(email: node.identity, status: .onNode(node.health, cause: node.cause)))
            }
        }
        for account in directAccounts where seen.insert(key(account.email)).inserted {
            rows.append(Row(email: account.email, status: directStatus(account)))
        }
        self.rows = rows
    }
}

extension SyncNodeMailAccountListing.Status {
    /// The state in a few words.
    var title: String {
        switch self {
        case .onNode(let health, _): health.title
        case .direct: "Synced from this \(ThisDevice.name)"
        case .moving: "Moving…"
        case .waitingForNode(let health?): health.title
        case .waitingForNode(nil): "Will switch when \(NodeWording.current.yourName) has caught up"
        case .switching: "Switching to \(NodeWording.current.yourName)…"
        case .problem: "Problem"
        }
    }

    /// What it means and what to do, when the title isn't enough.
    var detail: String? {
        switch self {
        case .onNode(let health, _): health.needsAttention ? health.detail : nil
        case .waitingForNode(let health?): health.detail
        case .waitingForNode(nil): "This \(ThisDevice.name) keeps showing its mail until then."
        case .problem(let message, _): message
        case .direct, .moving, .switching: nil
        }
    }

    var cause: String? {
        if case .onNode(_, let cause) = self { return cause }
        return nil
    }

    var code: String? {
        if case .problem(_, let code) = self { return code }
        return nil
    }

    var needsAttention: Bool {
        switch self {
        case .onNode(let health, _): health.needsAttention && health != .stillSyncing
        case .waitingForNode(let health): health != nil
        case .problem: true
        case .direct, .moving, .switching: false
        }
    }

    var isReady: Bool { self == .onNode(.ready, cause: nil) }

    /// The state's status kind: a warning colour and glyph when it needs something, a spinner
    /// while it moves, a check once it's on the Node.
    var statusKind: FormStatusKind {
        switch self {
        case .moving, .switching, .onNode(.stillSyncing, _): .working
        case .onNode(.ready, _): .ok
        case .direct, .waitingForNode(nil): .note
        case .onNode, .problem, .waitingForNode(.some): .attention
        }
    }
}

/// The page's one "Mail Accounts" section: every account once with its state, and the offer
/// to move the ones still synced from this device. Hidden while there's nothing to list, so
/// the page refreshes the models from a section that is always there
/// (`syncNodeRefreshesAccounts`).
struct SyncNodeMailAccountsSection: View {
    @ObservedObject var nodeAccounts: SyncNodeAccountsModel
    @ObservedObject var move: SyncNodeAccountMoveModel
    @State private var confirms = false

    init(nodeAccounts: SyncNodeAccountsModel?, move: SyncNodeAccountMoveModel?) {
        self.nodeAccounts = nodeAccounts ?? .unavailable
        self.move = move ?? .unavailable
    }

    private var listing: SyncNodeMailAccountListing {
        var moving: String?
        if case let .moving(_, _, email) = move.phase { moving = email }
        return SyncNodeMailAccountListing(
            nodeRows: nodeAccounts.rows ?? [], directAccounts: move.directAccounts,
            pendingSwitches: move.pendingSwitches, results: move.results, movingEmail: moving
        )
    }

    var body: some View {
        let rows = listing.rows
        Group {
            if !rows.isEmpty || move.offersMove {
                FormSection("Mail accounts", footer: footer(rows)) {
                    ForEach(rows) { row in
                        SyncNodeMailAccountRow(row: row, nodeAccounts: nodeAccounts)
                    }
                    if move.offersMove {
                        // The list's action, its last row.
                        FormActionRow {
                            FormButton(move.offerTitle, role: .primary, identifier: "sync-node.move-all") { confirms = true }
                                .confirmationDialog(confirmationTitle, isPresented: $confirms, titleVisibility: .visible) {
                                    Button(move.offerTitle) { Task { await move.moveAll() } }
                                        .accessibilityIdentifier("sync-node.move-all.confirm")
                                    Button("Cancel", role: .cancel) {}
                                } message: {
                                    Text(Self.moveExplanation(includesGmail: move.movableAccounts.contains { $0.kind == .gmail }))
                                }
                        }
                    }
                }
                .syncNodeSettingsGroup("settings.sync-node.accounts")
            }
        }
        // A move or a switch changes what the Node lists.
        .onChange(of: move.revision) { _, _ in
            Task { await nodeAccounts.refresh() }
        }
    }

    private func footer(_ rows: [SyncNodeMailAccountListing.Row]) -> String? {
        if move.offersMove { return "Send Later and Remind Me work once an account is on \(NodeWording.current.yourName)." }
        if rows.allSatisfy(\.status.isReady) { return SyncNodeAccountHealth.ready.detail }
        return nil
    }

    private var confirmationTitle: String { Self.confirmationTitle(count: move.movableAccounts.count) }

    static func confirmationTitle(count: Int, wording: NodeWording = .current) -> String {
        count == 1 ? "Move this account to \(wording.yourName)?" : "Move \(count) accounts to \(wording.yourName)?"
    }

    static func moveExplanation(_ wording: NodeWording = .current, includesGmail: Bool) -> String {
        wording.isHosted
            ? PlainpostSyncCopy.moveExplanation(includesGmail: includesGmail)
            : "Your server gets each account’s saved password and syncs its mail from now on."
                + (includesGmail ? " Gmail accounts use an app password." : "")
    }
}

extension SyncNodeAccountsModel {
    /// A placeholder for pages without the Node's list.
    static let unavailable = SyncNodeAccountsModel(rows: [], read: { nil })
}

extension View {
    /// Reads the Node's account list, and switches any account whose Node copy is ready, each
    /// time this view appears. Apply it to a section that always shows on the enrolled page;
    /// the account list itself is hidden until it has rows.
    func syncNodeRefreshesAccounts(_ model: SyncNodeAccountsModel?, move: SyncNodeAccountMoveModel? = nil) -> some View {
        task {
            await model?.refresh()
            await move?.checkPendingSwitches?()
        }
    }
}

/// One mail account: an envelope tile, the address over its state (a status: a warning when it
/// needs something), what that means and a code to report, then Sign In Again where that fixes
/// it (trailing on the Mac, a row of its own on the iPhone), as one row anatomy with the page's
/// devices.
private struct SyncNodeMailAccountRow: View {
    let row: SyncNodeMailAccountListing.Row
    let nodeAccounts: SyncNodeAccountsModel
    @Environment(\.plainpostSettingsHost) private var host

    var body: some View {
        if case .onNode(.needsSignIn, _) = row.status, let signInAgain = host.syncNodeSignInAgain {
            SyncNodeSignInAgainControl(email: row.email, nodeAccounts: nodeAccounts, model: signInAgain) { label }
        } else {
            label
        }
    }

    private var label: some View {
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.m) {
            IconTile(symbol: "envelope", size: FormPlatform.current == .mac ? .small : .regular)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(identifier: row.email)
                    .identifierWrapping()
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .accessibilityIdentifier("sync-node.account.\(row.email)")
                FormStatus(row.status.statusKind, row.status.title)
                if let detail = row.status.detail {
                    caption(detail)
                }
                if let cause = row.status.cause {
                    caption(cause)
                        .accessibilityIdentifier("sync-node.account.\(row.email).cause")
                }
                if let code = row.status.code {
                    SyncNodeProblemCode(code: code)
                        .accessibilityIdentifier("sync-node.account.\(row.email).code")
                }
            }
            .fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 0)
        }
    }

    private func caption(_ text: String) -> some View {
        Text(text)
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .fixedSize(horizontal: false, vertical: true)
    }
}
