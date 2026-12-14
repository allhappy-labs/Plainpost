import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// A mail action made store first (client-runtime design §2.2, A5): the core's router journals it under
/// `operationID` and shows it in the same write (the row leaves its list at once), and it leaves the device once
/// `undoWindow` is over. With `undoTitle` it also goes on the core's undo stack (`UndoLedger`), where Undo cancels it
/// inside the window and inverts it after.
public struct MailIntentRequest: Equatable, Sendable {
    public let operationID: String
    public let undoWindow: Duration
    public let undoTitle: String?

    public init(operationID: String = MailIntentRequest.newOperationID(), undoWindow: Duration, undoTitle: String?) {
        self.operationID = operationID
        self.undoWindow = undoWindow
        self.undoTitle = undoTitle
    }

    /// The window in whole milliseconds, within core-api's 0…600,000.
    public var undoWindowMs: Int {
        let (seconds, attoseconds) = undoWindow.components
        let ms = seconds * 1_000 + attoseconds / 1_000_000_000_000_000
        return Int(min(max(ms, 0), 600_000))
    }

    /// A canonical lowercase UUID, as core-api requires of an operation ID.
    public static func newOperationID() -> String { UUID().uuidString.lowercased() }
}

/// The core's refusal of a mail request over either transport (the in-process core, the Mac's service channel), as
/// both apps read it: its core-api error code and the core's text.
public struct MailCoreRefusal: Error, Equatable, Sendable, MailActionFailureDescribing {
    public let code: CoreAPIV1.CoreErrorCode
    public let message: String

    public init(code: CoreAPIV1.CoreErrorCode, message: String) {
        self.code = code
        self.message = message
    }

    public var mailActionFailureKind: MailActionFailureKind? {
        switch code {
        case .storeRefused, .wrongAccount: .accountSourceChanged
        case .nodeUnavailable: .nodeUnreachable
        case .nodeFailure: .nodeFailed
        case .providerFailure: .serverFailed
        case .hostTimeout: .timedOut
        case .credentialUnavailable: .signInNeeded
        case .storeUnavailable: .storageUnavailable
        default: nil
        }
    }

    public var mailActionDiagnosticCode: String { "failed(\(code.rawValue))" }

    /// What an action's failure shows: a refusal with words for the person (`mail_refused`, a missing folder) as
    /// itself, a known kind as its copy.
    var actionError: Error {
        switch code {
        case .mailRefused, .notFound, .invalidRequest: PlainpostError.validationFailed(message)
        default: self
        }
    }
}

/// The two halves of the core a store-first mail action needs: the writer (where intents, Undo and cancel go) and a
/// reader (the undo stack and the journal's rows). The iPhone's are its in-process writer core; the Mac app's are its
/// service's writer core over the core channel (O4: the service stays the only writer) and its own reader core.
public protocol MailIntentTransport: Sendable {
    /// A submit on the writer core. A core refusal throws `MailCoreRefusal`.
    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    /// A bounded read (`UndoStack`, `MailIntents`), on the reader.
    func read(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result
}

/// The typed requests, written once over `MailIntentTransport` for both apps.
public extension MailIntentTransport {
    /// `action` on `messageID` store first. Read and unread aren't sent this way (they keep their own route, which
    /// records the seen intent first), and neither is an erase (D8: provider first).
    func mailboxAction(
        _ action: InboxMailAction, messageID: MessageID, accountID: AccountID, intent: MailIntentRequest,
        expectedSourceGeneration: Int? = nil
    ) async throws -> InboxMailActionResult {
        guard let coreAction = Self.storeFirstAction(action) else {
            throw PlainpostError.validationFailed(MailActionFailure.genericMessage)
        }
        let request = CoreAPIV1.MailboxAction(
            accountID: accountID.rawValue, messageID: messageID.rawValue, action: coreAction,
            destination: action.moveDestination, expectedSourceGeneration: expectedSourceGeneration,
            operationID: intent.operationID, undoWindowMs: intent.undoWindowMs, undoTitle: intent.undoTitle
        )
        let dispatch: CoreAPIV1.MailIntentDispatch
        do {
            guard case .mailIntentDispatch(let answer) = try await submit(.mailboxAction(request)) else {
                throw PlainpostError.validationFailed(MailActionFailure.genericMessage)
            }
            dispatch = answer
        } catch let refusal as MailCoreRefusal {
            throw refusal.actionError
        }
        switch dispatch.outcome {
        case .failed, .withdrawn:
            throw PlainpostError.validationFailed(dispatch.failure ?? MailActionFailure.genericMessage)
        case .cancelled:
            throw PlainpostError.validationFailed(MessageActionController.cancelledMessage)
        case .confirmed, .waitingForNode, .uncertain, .waitingForApproval:
            break
        }
        return InboxMailActionResult(
            messageID: messageID, action: action,
            // Where it went once the provider or the Node confirmed it (a move's folder before); a Trash is a move,
            // never an erase.
            mailboxPath: dispatch.mailboxPath ?? action.moveDestination,
            deleted: false,
            intent: .init(
                operationID: dispatch.operationID, undoEntryID: dispatch.undoEntryID,
                leavesAt: dispatch.notBefore.map { Date(timeIntervalSince1970: $0) },
                settled: dispatch.state == .confirmed
            )
        )
    }

    /// Undoes an entry of the core's stack as `actor`, whoever pressed Undo (agent-actions design 3.1: the core decides
    /// each inverse as that actor, never the entry's): each change still in its window is cancelled, each that left
    /// inverted.
    func undo(entryID: String, actor: CoreMailActions.Actor) async throws -> CoreAPIV1.UndoResult {
        guard case .undoResult(let result) = try await submit(.undo(.init(entryID: entryID, actor: actor.wire))) else {
            throw PlainpostError.validationFailed(MailActionFailure.genericMessage)
        }
        return result
    }

    /// Cancels a change that hasn't begun leaving. False when it can't be any more (`not_cancellable`): it left, or
    /// ended.
    @discardableResult
    func cancel(operationID: String) async throws -> Bool {
        do {
            guard case .mailIntentDispatch = try await submit(.cancelMailIntent(.init(operationID: operationID))) else {
                return false
            }
            return true
        } catch let refusal as MailCoreRefusal where refusal.code == .notCancellable {
            return false
        }
    }

    /// The device user's undo stack, newest first.
    func undoStack() throws -> [CoreAPIV1.UndoEntry] {
        guard case .undoStackResult(let stack) = try read(.undoStack(.init())) else { return [] }
        return stack.entries
    }

    /// The journal rows of these changes; one the journal doesn't have is left out.
    func intents(_ operationIDs: [String]) throws -> [CoreAPIV1.MailIntentRecord] {
        guard !operationIDs.isEmpty else { return [] }
        guard case .mailIntentsResult(let rows) = try read(.mailIntents(.init(operationIDs: operationIDs))) else { return [] }
        return rows.intents
    }

    /// The core action a store-first `action` is; nil for read state and erase.
    static func storeFirstAction(_ action: InboxMailAction) -> CoreAPIV1.MailboxActionAction? {
        switch action {
        case .archive: .archive
        case .delete: .delete
        case .flag: .flag
        case .unflag: .unflag
        case .move: .move
        case .markAsJunk: .markAsJunk
        case .markNotJunk: .markNotJunk
        case .markRead, .markUnread, .deletePermanently: nil
        }
    }
}

extension InboxMailAction {
    /// Whether the action goes store first when the backend can (`MailIntentTransport.storeFirstAction`).
    public var goesStoreFirst: Bool {
        switch self {
        case .archive, .delete, .flag, .unflag, .move, .markAsJunk, .markNotJunk: true
        case .markRead, .markUnread, .deletePermanently: false
        }
    }
}

/// What a store-first action's journal row said as it was made.
public struct MailIntentReceipt: Equatable, Sendable {
    public let operationID: String
    /// Its entry on the core's undo stack, when the action asked for one (`undoTitle`).
    public let undoEntryID: String?
    /// When it may leave, while its undo window is open.
    public let leavesAt: Date?
    /// Already confirmed by the provider or the Node (a change with no window).
    public let settled: Bool

    public init(operationID: String, undoEntryID: String?, leavesAt: Date?, settled: Bool) {
        self.operationID = operationID
        self.undoEntryID = undoEntryID
        self.leavesAt = leavesAt
        self.settled = settled
    }
}

public extension MailIntentTransport {
    /// The action contract over this transport (agent-actions slice 5): `PerformAction` on the writer (the iPhone's
    /// own core; the Mac service's, admitted as a person or Ask Mail), `ActionCatalog` on the reader. Both apps get the
    /// same client; slices 6-9 move the callers onto it.
    var mailActions: CoreMailActions {
        CoreMailActions(submit: { try await submit($0) }, read: { try read($0) })
    }

    /// The approval queue for held changes (agent-actions #71): its list on the reader, a person's answer on the
    /// writer, over this transport on both apps.
    var actionApprovals: CoreActionApprovals {
        CoreActionApprovals(submit: { try await submit($0) }, read: { try read($0) })
    }
}

/// The Mac app's transport: the writer is its service's core over the core channel (`performCoreRequest`, admitted
/// by `PlainpostCoreRequestPolicy`'s generated list), the reader is the app's own reader core (`read`).
public struct ServiceMailIntentTransport: MailIntentTransport {
    let channel: any PlainpostCoreRequestChannel
    let reader: @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result

    public init(
        channel: any PlainpostCoreRequestChannel, reader: @escaping @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result
    ) {
        self.channel = channel
        self.reader = reader
    }

    public func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        let raw = try await channel.performCoreRequest(envelope, submit: true)
        return try Self.result(of: raw)
    }

    public func read(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        try reader(request)
    }

    /// A response envelope's result, or its refusal as `MailCoreRefusal`.
    static func result(of raw: Data) throws -> CoreAPIV1.Result {
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        if response.ok, let result = response.result { return result }
        guard let error = response.error else { throw PlainpostError.validationFailed(MailActionFailure.genericMessage) }
        throw MailCoreRefusal(code: error.code, message: error.message)
    }
}
