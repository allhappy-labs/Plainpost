import Combine
import Foundation
import PlainpostCore

/// A Google app password as the person pastes it. Google shows it as four groups of four letters
/// ("abcd efgh ijkl mnop"); copies carry spaces, non-breaking spaces, a newline or capitals.
public enum PlainpostSyncAppPassword {
    /// The 16 lower-case letters, or nil when the paste isn't an app password. Every kind of white
    /// space (U+00A0 and newlines included) is dropped; anything else but the letters a–z refuses it.
    public static func normalize(_ pasted: String) -> String? {
        let letters = pasted.unicodeScalars
            .filter { !CharacterSet.whitespacesAndNewlines.contains($0) }
            .map { String($0).lowercased() }
            .joined()
        guard letters.unicodeScalars.count == 16,
              letters.unicodeScalars.allSatisfy({ ("a" ... "z").contains($0) }) else { return nil }
        return letters
    }
}

/// The checklist of "Connecting your accounts" (spec §6.1, §8.1): every account still synced from
/// this device, ticked; password accounts move with their saved password, a Gmail account takes a
/// Google app password, an Outlook account signs in to Microsoft. A Calendar row runs the existing
/// Google consent (both apps). Rows that don't finish stay listed for Settings' "Finish connecting accounts".
@MainActor
public final class PlainpostSyncChecklistModel: ObservableObject {
    public struct Row: Identifiable, Equatable {
        public enum State: Equatable {
            case waiting
            /// The Gmail step; `message` is why the last password wasn't taken.
            case needsAppPassword(message: String?)
            /// The organization has to approve Plainpost Sync: the row offers the link to send.
            case needsAdminConsent(URL)
            case connecting
            case connected
            /// On the Node, which is catching up; this device switches over by itself.
            case switchPending
            /// Not now, or this account can't use Plainpost Sync (yet): it stays on this device.
            case leftOnDevice
            case failed(String)
        }

        public let id: AccountID
        public let email: String
        public let kind: PlainpostSyncAccountKind
        public var isSelected: Bool
        /// False once your own server turned out not to take Outlook accounts.
        public var isEnabled: Bool
        public var state: State
        /// Connected, but this device couldn't keep the Gmail app password the Node took, so it can't sync the
        /// account while the Node is away (#102).
        public var notKeptHere: String?

        /// What the row says under the address: an Outlook account your own server can't take.
        public var note: String? { kind == .outlook && !isEnabled ? PlainpostSyncCopy.outlookNotSetUp : nil }

        /// Done for this flow: connected, switching over, or left on this device.
        var isSettled: Bool {
            switch state {
            case .connected, .switchPending, .leftOnDevice: true
            case .waiting, .needsAppPassword, .needsAdminConsent, .connecting, .failed: false
            }
        }
    }

    /// Google Calendar, on both apps (the iPhone consents in its in-app browser).
    public struct CalendarRow: Equatable {
        public enum State: Equatable { case idle, connecting, connected, failed(String) }
        public var state: State
        public static let note = PlainpostSyncCopy.calendarNote
    }

    /// What the Gmail step shows (spec §8.1, Rulings: copy and links).
    public struct GmailStep: Equatable {
        public let message: String
        public let openAppPasswords: String
        public let appPasswords: URL
        public let turnItOnFirst: String
        public let twoStepVerification: URL
        public let prompt: String
        public let signInAlertNote: String
        public let notNow: String
        public let organizationBlocks: String
    }

    public static let gmailStep = GmailStep(
        message: PlainpostSyncCopy.gmailStep,
        openAppPasswords: PlainpostSyncCopy.openAppPasswords, appPasswords: PlainpostSyncCopy.appPasswordsURL,
        turnItOnFirst: PlainpostSyncCopy.turnItOnFirst, twoStepVerification: PlainpostSyncCopy.twoStepVerificationURL,
        prompt: PlainpostSyncCopy.appPasswordPrompt, signInAlertNote: PlainpostSyncCopy.signInAlertNote,
        notNow: PlainpostSyncCopy.notNow, organizationBlocks: PlainpostSyncCopy.organizationBlocks
    )

    @Published public private(set) var rows: [Row] = []
    /// nil when the host has no Google Calendar consent to offer.
    @Published public private(set) var calendar: CalendarRow?

    /// Called when an action leaves every ticked row settled and the Calendar row connected;
    /// the flow moves on to Ready. An untouched or failed Calendar row waits for Continue.
    public var onSettled: (@MainActor () -> Void)?

    let moves: SyncNodeAccountMoveModel
    private var connectCalendarAction: PlainpostSyncCalendarConsent?
    private let journal: any PlainpostSyncJournalStoring
    private var connecting = false

    public init(moves: SyncNodeAccountMoveModel, connectCalendar: PlainpostSyncCalendarConsent?, journal: any PlainpostSyncJournalStoring) {
        self.moves = moves
        self.connectCalendarAction = connectCalendar
        self.journal = journal
        calendar = connectCalendar == nil ? nil : CalendarRow(state: .idle)
        reload()
    }

    // STABLE API (Global Constraints): `unfinished`, Row.id/email/kind/state and State.leftOnDevice are
    // the checklist result the redesign's Phase 3 reads to say which accounts stayed on the device;
    // names and meaning don't change in P1.
    /// Ticked rows that aren't connected or switching over, those left on this device included.
    public var unfinished: [Row] {
        rows.filter { row in
            guard row.isSelected else { return false }
            switch row.state {
            case .connected, .switchPending: return false
            default: return true
            }
        }
    }

    /// Every ticked row is done for this flow and the Calendar row isn't working: Continue may pass.
    public var isSettled: Bool {
        rows.allSatisfy { !$0.isSelected || $0.isSettled } && calendar?.state != .connecting
    }

    /// Settled, and nothing left to see: no Calendar row, or a connected one.
    var movesOnByItself: Bool {
        isSettled && (calendar == nil || calendar?.state == .connected)
    }

    /// The host's Calendar consent, replaced when the host attaches again with the same moves.
    func replaceConnectCalendar(_ connect: PlainpostSyncCalendarConsent?) {
        connectCalendarAction = connect
        if connect == nil {
            calendar = nil
        } else if calendar == nil {
            calendar = CalendarRow(state: .idle)
        }
    }

    /// Reads the accounts still on this device again. A row keeps its tick and state; an account
    /// that has moved (no longer listed) keeps its row.
    public func reload() {
        let existing = Dictionary(rows.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let listed = Set(moves.directAccounts.map(\.id))
        var next = moves.directAccounts.map { account in
            existing[account.id] ?? Row(
                id: account.id, email: account.email, kind: account.kind, isSelected: true, isEnabled: true, state: .waiting
            )
        }
        next += rows.filter { !listed.contains($0.id) && ($0.state == .connected || $0.state == .switchPending) }
        rows = next
    }

    public func toggle(_ id: AccountID) {
        guard let index = rows.firstIndex(where: { $0.id == id }), rows[index].isEnabled else { return }
        switch rows[index].state {
        case .connecting, .connected, .switchPending: return
        default: rows[index].isSelected.toggle()
        }
    }

    /// Moves every ticked account that hasn't moved, one at a time. A Gmail account the Node takes
    /// only with an app password goes to the Gmail step. A row unticked meanwhile is left alone.
    public func connectSelected() async {
        guard !connecting else { return }
        connecting = true
        defer { connecting = false }
        for id in rows.filter(Self.isMovable).map(\.id) {
            guard let row = rows.first(where: { $0.id == id }), Self.isMovable(row) else { continue }
            set(id, .connecting)
            apply(await moves.move(id), to: id, withAppPassword: false)
        }
        reportIfSettled()
    }

    /// The Gmail step's field. A paste that isn't 16 letters is refused here and nothing is sent.
    public func submitAppPassword(_ pasted: String, for id: AccountID) async {
        guard let row = rows.first(where: { $0.id == id }), case .needsAppPassword = row.state else { return }
        guard let password = PlainpostSyncAppPassword.normalize(pasted) else {
            set(id, .needsAppPassword(message: PlainpostSyncCopy.appPasswordLocalCheck))
            return
        }
        guard let moveWithAppPassword = moves.moveWithAppPassword else {
            set(id, .leftOnDevice)
            reportIfSettled()
            return
        }
        set(id, .connecting)
        apply(await moveWithAppPassword(id, password), to: id, withAppPassword: true)
        reportIfSettled()
    }

    /// "Not now" or "My organization blocks app passwords": the account stays on this device.
    public func leaveOnDevice(_ id: AccountID) {
        guard let row = rows.first(where: { $0.id == id }) else { return }
        switch row.state {
        case .connecting, .connected, .switchPending: return
        default: break
        }
        set(id, .leftOnDevice)
        reportIfSettled()
    }

    /// The Calendar row: the existing Google consent against Plainpost Sync's Calendar client.
    public func connectCalendar() async {
        guard let connectCalendarAction, calendar != nil, calendar?.state != .connecting else { return }
        calendar?.state = .connecting
        switch await connectCalendarAction() {
        case .connected: calendar?.state = .connected
        // Closing Google's page is a choice, not a failure: the row is offered as before.
        case .cancelled: calendar?.state = .idle
        case let .failed(message): calendar?.state = .failed(message)
        }
        reportIfSettled()
    }

    // MARK: Private

    private static func isMovable(_ row: Row) -> Bool {
        guard row.isSelected, row.isEnabled else { return false }
        switch row.state {
        case .waiting, .failed, .needsAdminConsent: return true
        default: return false
        }
    }

    private func set(_ id: AccountID, _ state: Row.State) {
        guard let index = rows.firstIndex(where: { $0.id == id }) else { return }
        rows[index].state = state
    }

    private func apply(_ result: SyncNodeAccountMoveModel.Outcome, to id: AccountID, withAppPassword: Bool) {
        if let index = rows.firstIndex(where: { $0.id == id }) { rows[index].notKeptHere = result.notKeptHereMessage }
        let outcome = result.landed
        switch outcome {
        case .moved:
            set(id, .connected)
        case .switchPending:
            set(id, .switchPending)
        case .appPasswordRequired:
            set(id, .needsAppPassword(message: nil))
        case let .adminConsentRequired(tenant, clientID):
            if let link = PlainpostSyncCopy.adminConsentURL(tenant: tenant, clientID: clientID) {
                set(id, .needsAdminConsent(link))
            } else {
                set(id, .failed(PlainpostSyncCopy.couldntConnectAccount))
            }
        case .outlookNotSetUp:
            if let index = rows.firstIndex(where: { $0.id == id }) { rows[index].isEnabled = false }
            set(id, .leftOnDevice)
        case .failed(let message, _) where message == PlainpostSyncCopy.appPasswordRejected:
            set(id, .needsAppPassword(message: message))
        case .failed(let message, _) where message == PlainpostSyncCopy.cantUseYet:
            set(id, .leftOnDevice)
        case .failed:
            // The move's words speak of a Sync Node; a hosted row says Plainpost Sync (Rulings).
            let message = PlainpostSyncCopy.couldntConnectAccount
            set(id, withAppPassword ? .needsAppPassword(message: message) : .failed(message))
        case .notKeptHere:
            break // `landed` reads it as moved or pending.
        }
        if outcome == .moved || outcome == .switchPending, let row = rows.first(where: { $0.id == id }), row.kind == .outlook {
            var value = journal.load()
            if !value.outlookAccounts.contains(row.email) {
                value.outlookAccounts.append(row.email)
                journal.save(value)
            }
        }
        if withAppPassword, outcome == .moved || outcome == .switchPending,
           let email = rows.first(where: { $0.id == id })?.email {
            var value = journal.load()
            if !value.appPasswordAccounts.contains(email) {
                value.appPasswordAccounts.append(email)
                journal.save(value)
            }
        }
    }

    private func reportIfSettled() {
        if movesOnByItself { onSettled?() }
    }
}
