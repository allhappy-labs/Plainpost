import Combine
import PlainpostCore
import SwiftUI

/// Moving the mail accounts still synced from this device to the Sync Node: Move All on the
/// Sync Node page and Use Sync Node on an account's page. The host moves one account at a
/// time; once the Node has an account the move is done, and the account switches over on
/// its own when the Node has caught up (a pending switch, which the host drives).
@MainActor
public final class SyncNodeAccountMoveModel: ObservableObject {
    public struct Account: Equatable, Sendable, Identifiable {
        public let id: AccountID
        public let email: String
        public let kind: PlainpostSyncAccountKind

        public init(id: AccountID, email: String, kind: PlainpostSyncAccountKind = .password) {
            self.id = id
            self.email = email
            self.kind = kind
        }
    }

    public enum Outcome: Equatable, Sendable {
        /// The account is on the Node and this device switched to it.
        case moved
        /// The Node has the account and is catching up with it; this device keeps showing its
        /// mail until then, then switches automatically.
        case switchPending
        /// A Gmail account on a hosted Sync Node: it moves with a Google app password, which
        /// the account checklist (Finish connecting accounts) asks for. Not moved.
        case appPasswordRequired
        /// An Outlook account whose organization has to approve the Node's Microsoft app first:
        /// the person sends their IT admin a link. Not moved.
        case adminConsentRequired(tenant: String, clientID: String)
        /// An Outlook account on a Node without its own Microsoft client. Not moved.
        case outlookNotSetUp
        /// What happened and what to do, in plain words, and a code to report when the words
        /// alone don't say enough.
        case failed(String, code: String? = nil)
        /// Moved (`switchPending`: the Node is catching up, as `.switchPending`; else as `.moved`),
        /// but this device couldn't keep the Gmail app password the Node took, so it can't sync the
        /// account while the Node is away: what happened, and a code to report (#102).
        case notKeptHere(switchPending: Bool, String, code: String? = nil)

        /// The move as it landed: `.notKeptHere` reads as `.moved` or `.switchPending`; any other
        /// outcome as it is.
        public var landed: Outcome {
            if case let .notKeptHere(switchPending, _, _) = self { return switchPending ? .switchPending : .moved }
            return self
        }

        /// What this device couldn't keep, for `.notKeptHere`.
        public var notKeptHereMessage: String? {
            if case let .notKeptHere(_, message, _) = self { return message }
            return nil
        }
    }

    public struct Result: Equatable, Sendable, Identifiable {
        public let account: Account
        public let outcome: Outcome
        public var id: AccountID { account.id }

        /// What an account that needs its IT admin says.
        public var adminConsentLine: String? {
            if case .adminConsentRequired = outcome {
                NodeWording.current.isHosted ? PlainpostSyncCopy.askAdminMessage : PlainpostSyncCopy.askAdminMessageOwnServer
            } else { nil }
        }

        /// The link to send the IT admin.
        public var adminConsentLink: URL? {
            if case let .adminConsentRequired(tenant, clientID) = outcome {
                PlainpostSyncCopy.adminConsentURL(tenant: tenant, clientID: clientID)
            } else { nil }
        }

        /// What a result that isn't a plain success or failure says.
        public var appPasswordLine: String? {
            outcome == .appPasswordRequired ? "\(account.email) needs a Gmail app password. Use Finish connecting accounts." : nil
        }

        public init(account: Account, outcome: Outcome) {
            self.account = account
            self.outcome = outcome
        }
    }

    public enum Phase: Equatable, Sendable {
        case idle
        case moving(current: Int, total: Int, email: String)
        case finished
    }

    /// An account the Node took that this device hasn't switched to yet.
    public enum PendingSwitch: Equatable, Sendable {
        /// The Node is catching up; it switches when the Node is ready.
        case waiting
        /// Switching now.
        case switching
        /// Automatic switching stopped: why, and a code to report.
        case problem(String, code: String?)
    }

    /// Accounts still synced from this device.
    @Published public private(set) var directAccounts: [Account] = []
    @Published public private(set) var phase: Phase = .idle
    /// The last move's results, kept after the card closes so a failed account says why.
    @Published public private(set) var results: [Result] = []
    @Published public private(set) var pendingSwitches: [AccountID: PendingSwitch] = [:]
    /// The centered progress card is up: from the first account until the user closes it.
    @Published public private(set) var presentsProgress = false
    /// A Sync Node is connected, so an account page offers Use Sync Node. The iPhone's host
    /// offers the model only then; the Mac's follows the service's answer.
    @Published public var isAvailable = true
    /// Bumped whenever an account moves or a pending switch changes, so the page reads the
    /// Node's account list again.
    @Published private(set) var revision = 0

    /// The membership a move gives the account to (#76): the one the Sync Node page shows (its
    /// `selectedMembershipID`, nil: the active one). The hosts' moves read it.
    public var targetMembershipID: String?
    /// Moves one account; the host sets it, since it owns the Node session and the mail store.
    public var move: @MainActor (AccountID) async -> Outcome
    /// Moves one Gmail account with its Google app password; the host sets it.
    public var moveWithAppPassword: (@MainActor (AccountID, String) async -> Outcome)?
    /// Switches any pending account whose Node copy is ready; the host sets it. The Sync Node
    /// page calls it when it appears.
    public var checkPendingSwitches: (@MainActor () async -> Void)?

    public init(move: @escaping @MainActor (AccountID) async -> Outcome) {
        self.move = move
    }

    public func refresh(directAccounts: [Account]) {
        guard self.directAccounts != directAccounts else { return }
        self.directAccounts = directAccounts
        revision += 1
    }

    public func refresh(pendingSwitches: [AccountID: PendingSwitch]) {
        guard self.pendingSwitches != pendingSwitches else { return }
        self.pendingSwitches = pendingSwitches
        revision += 1
    }

    public var isMoving: Bool {
        if case .moving = phase { return true }
        return false
    }

    /// The accounts Move All moves: still synced from here and not waiting for the Node. One
    /// whose automatic switch stopped is offered again.
    public var movableAccounts: [Account] {
        directAccounts.filter { account in
            switch pendingSwitches[account.id] {
            case nil, .problem?: true
            case .waiting?, .switching?: false
            }
        }
    }

    public var offersMove: Bool { !movableAccounts.isEmpty && !isMoving }

    public var offerTitle: String {
        let name = NodeWording.current.productName
        return movableAccounts.count == 1 ? "Move 1 Account to \(name)" : "Move \(movableAccounts.count) Accounts to \(name)"
    }

    /// Moves every movable account in turn; one that fails doesn't stop the rest.
    public func moveAll() async {
        guard offersMove else { return }
        await move(movableAccounts)
    }

    /// Use Sync Node for one account.
    public func moveOne(_ accountID: AccountID) async {
        guard !isMoving, let account = directAccounts.first(where: { $0.id == accountID }) else { return }
        await move([account])
    }

    private func move(_ accounts: [Account]) async {
        results = []
        presentsProgress = true
        for (index, account) in accounts.enumerated() {
            phase = .moving(current: index + 1, total: accounts.count, email: account.email)
            let outcome = await move(account.id)
            results.append(Result(account: account, outcome: outcome))
            switch outcome.landed {
            // A moved account is no longer offered, even before the host refreshes the list.
            case .moved: directAccounts.removeAll { $0.id == account.id }
            case .switchPending: pendingSwitches[account.id] = .waiting
            case .failed, .appPasswordRequired, .adminConsentRequired, .outlookNotSetUp, .notKeptHere: break
            }
            revision += 1
        }
        phase = .finished
    }

    /// Closes the card; only once nothing is in flight.
    public func dismissProgress() {
        guard !isMoving else { return }
        presentsProgress = false
        phase = .idle
    }

    /// The card's title once the move is done.
    public var summaryTitle: String {
        let succeeded = results.filter { switch $0.outcome { case .failed, .appPasswordRequired, .adminConsentRequired, .outlookNotSetUp: false; default: true } }.count
        switch (succeeded, results.count) {
        case (_, 0): return "Nothing to move"
        case (0, 1): return "Couldn’t move \(results[0].account.email)"
        case (0, _): return "Couldn’t move these accounts"
        case (1, 1): return "Moved \(results[0].account.email)"
        case let (done, total) where done == total: return "Moved \(total) accounts"
        case let (done, total): return "Moved \(done) of \(total) accounts"
        }
    }

    public static var switchPendingDetail: String {
        "Moved. \(NodeWording.current.yourNameCapitalized) is catching up; this \(ThisDevice.name) keeps showing your mail until it’s ready, then switches automatically."
    }


    /// A placeholder for pages without a move.
    static let unavailable = SyncNodeAccountMoveModel { _ in .failed("\(NodeWording.current.productName) isn’t ready yet.") }
}

/// The centered card that shows a move while it runs, then what happened. It can't be
/// dismissed while an account is moving; once done, Done closes it.
struct SyncNodeMoveProgressCard: View {
    @ObservedObject var model: SyncNodeAccountMoveModel

    var body: some View {
        VStack(spacing: PlainpostTokens.Spacing.l) {
            switch model.phase {
            case let .moving(current, total, email):
                ProgressView()
                    .controlSize(.large)
                    .accessibilityHidden(true)
                Text("Moving \(email) to \(NodeWording.current.yourName)…")
                    .font(PlainpostTokens.Typography.headline)
                    .multilineTextAlignment(.center)
                    .accessibilityIdentifier("sync-node.move.card.title")
                if total > 1 {
                    Text("\(current) of \(total)")
                        .font(PlainpostTokens.Typography.callout.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .accessibilityIdentifier("sync-node.move.card.progress")
                }
                Text("Your mail stays on this \(ThisDevice.name) while it moves.")
                    .font(PlainpostTokens.Typography.footnote)
                    .foregroundStyle(.secondary)
                    .multilineTextAlignment(.center)
            case .finished, .idle:
                summary
            }
        }
        .padding(PlainpostTokens.Spacing.xxl)
        .frame(maxWidth: 380)
        .plainpostSurface(.glass)
        .shadow(color: .black.opacity(0.18), radius: 24, y: 8)
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityIdentifier("sync-node.move.card")
    }

    @ViewBuilder private var summary: some View {
        let failed = model.results.contains { if case .failed = $0.outcome { true } else { false } }
        Image(systemName: failed ? "exclamationmark.triangle.fill" : "checkmark.circle.fill")
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.hero))
            .foregroundStyle(failed ? PlainpostTokens.Palette.statusWarning : PlainpostTokens.Palette.statusSuccess)
            .accessibilityHidden(true)
        Text(model.summaryTitle)
            .font(PlainpostTokens.Typography.headline)
            .multilineTextAlignment(.center)
            .accessibilityIdentifier("sync-node.move.card.title")
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            ForEach(model.results) { result in
                resultLine(result)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        Button("Done") { model.dismissProgress() }
        .buttonStyle(.plainpost(.primary, size: .large, shape: .capsule, fillsWidth: true))
        .keyboardShortcut(.defaultAction)
        .padding(.top, PlainpostTokens.Spacing.xs)
        .accessibilityIdentifier("sync-node.move.card.done")
    }

    private func resultLine(_ result: SyncNodeAccountMoveModel.Result) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            Text(identifier: result.account.email)
                .font(PlainpostTokens.Typography.callout.weight(.semibold))
                .identifierWrapping()
            switch result.outcome {
            case .appPasswordRequired:
                Text(result.appPasswordLine ?? "").font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
            case .adminConsentRequired:
                Text(result.adminConsentLine ?? "").font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
                if let link = result.adminConsentLink {
                    ShareLink(PlainpostSyncCopy.shareAdminLink, item: link)
                        .font(PlainpostTokens.Typography.footnote)
                        .accessibilityIdentifier("sync-node.move.card.admin-link")
                }
            case .outlookNotSetUp:
                Text(PlainpostSyncCopy.outlookNotSetUpDetail(email: result.account.email))
                    .font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
            case .moved:
                Text("On \(NodeWording.current.yourName)").font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
            case .switchPending:
                Text(SyncNodeAccountMoveModel.switchPendingDetail).font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
            case let .notKeptHere(switchPending, message, code):
                Text(switchPending ? SyncNodeAccountMoveModel.switchPendingDetail : "On \(NodeWording.current.yourName)")
                    .font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
                StatusMessage(.warning, message, size: .compact)
                    .accessibilityIdentifier("sync-node.move.card.not-kept.\(result.account.id.rawValue)")
                if let code {
                    Text("Details: \(code)").font(PlainpostTokens.Typography.caption.monospaced()).foregroundStyle(.secondary)
                }
            case let .failed(reason, code):
                Text(reason).font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
                if let code {
                    Text("Details: \(code)").font(PlainpostTokens.Typography.caption.monospaced()).foregroundStyle(.secondary)
                }
            }
        }
        .fixedSize(horizontal: false, vertical: true)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("sync-node.move.card.result.\(result.account.id.rawValue)")
    }
}

/// Puts the move's progress card over `content`, dimming and blocking what's behind it.
struct SyncNodeMoveProgressPresenter: ViewModifier {
    @ObservedObject var model: SyncNodeAccountMoveModel

    func body(content: Content) -> some View {
        content
            .overlay {
                if model.presentsProgress {
                    ZStack {
                        Color.black.opacity(0.28)
                            .ignoresSafeArea()
                            .contentShape(Rectangle())
                            .onTapGesture {}
                            .accessibilityHidden(true)
                        SyncNodeMoveProgressCard(model: model)
                            .padding(PlainpostTokens.Spacing.xxl)
                    }
                    .transition(.opacity)
                }
            }
            .animation(.easeInOut(duration: 0.2), value: model.presentsProgress)
    }
}

public extension View {
    /// Shows the Sync Node move's centered progress card over this view while a move runs
    /// and until its summary is closed.
    @ViewBuilder
    func syncNodeMoveProgress(_ model: SyncNodeAccountMoveModel?) -> some View {
        if let model {
            modifier(SyncNodeMoveProgressPresenter(model: model))
        } else {
            self
        }
    }
}

#if DEBUG
/// The Sync Node page's Mail Accounts section and the move's card over fixture accounts, for
/// UI acceptance and screenshots on the simulator (`PLAINPOST_SYNC_NODE_MOVE_PREVIEW`). The
/// move takes `stepDelay` per account: the first one waits for the Node to catch up, the
/// second fails a check.
public struct SyncNodeMovePreview: View {
    @StateObject private var move: SyncNodeAccountMoveModel
    @StateObject private var nodeAccounts: SyncNodeAccountsModel

    public init(stepDelay: Duration = .seconds(3)) {
        let olhapi = SyncNodeAccountMoveModel.Account(id: AccountID("preview-olhapi"), email: "o@olhapi.example")
        let gmail = SyncNodeAccountMoveModel.Account(id: AccountID("preview-gmail"), email: "oleg@gmail.example")
        let model = SyncNodeAccountMoveModel { id in
            try? await Task.sleep(for: stepDelay)
            return id == olhapi.id
                ? .switchPending
                : .failed("This \(ThisDevice.name)’s connection to \(NodeWording.current.yourName) needs to be renewed. In Settings ▸ \(NodeWording.current.productName), check that it’s connected, then try again.",
                          code: "lease_not_verified")
        }
        model.refresh(directAccounts: [olhapi, gmail])
        _move = StateObject(wrappedValue: model)
        _nodeAccounts = StateObject(wrappedValue: SyncNodeAccountsModel(rows: [
            .init(identity: "ada@example.test", health: .ready),
            .init(identity: "oleg@gmail.example", health: .stillSyncing),
        ], read: { nil }))
    }

    public var body: some View {
        NavigationStack {
            Form {
                Section {
                    LabeledContent("Status", value: "Connected")
                } header: {
                    Text(NodeWording.current.productName)
                }
                SyncNodeMailAccountsSection(nodeAccounts: nodeAccounts, move: move)
                SyncNodeFeaturesSection(list: SyncNodeFeatureList(mode: .advertise))
            }
            .formStyle(.grouped)
            .navigationTitle(NodeWording.current.productName)
        }
        .syncNodeMoveProgress(move)
    }
}
#endif
