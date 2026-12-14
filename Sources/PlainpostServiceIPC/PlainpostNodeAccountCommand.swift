import Foundation

/// What the Mac app asks the service about its accounts on the Sync Node. The service owns
/// the Node session, the saved sign-ins and the Node source writes, so a move and a switch
/// run there; the app shows progress.
public enum PlainpostNodeAccountCommand: Equatable, Sendable, Codable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    /// Gives the Node its own copy of a Direct account; it switches once the Node's copy is
    /// ready. A Gmail account needs `google`: the app runs the browser sign-in with the
    /// Node's client and passes the one-time code, which only the Node can redeem.
    case move(accountID: String, google: GoogleCode?)
    /// The same move for a Gmail account with a Google app password the user entered (one still
    /// signed in with Google on this Mac; an app-password account sends its saved one). `move`
    /// answers `appPasswordRequired` first.
    case moveWithAppPassword(accountID: String, appPassword: AppPassword)
    /// The same move for an Outlook account, with the app's Microsoft code for the Node's client.
    /// `move` answers `microsoftSignInRequired` first.
    case moveWithMicrosoft(accountID: String, microsoft: MicrosoftCode)
    /// Gives the Node a new Microsoft sign-in for an Outlook account it can no longer sign in to.
    /// `signInAgain` answers `microsoftSignInRequired` first.
    case signInAgainWithMicrosoft(accountID: String, microsoft: MicrosoftCode)
    /// Gives the Node a new Google sign-in for a Gmail account it serves but can no longer
    /// sign in to, on an older Node without Gmail app passwords. Like `move`, it first answers
    /// `googleSignInRequired` with the Node's client, then takes the code; `moved` means the
    /// Node took it. A Node that takes app passwords answers `appPasswordRequired`.
    case signInAgain(accountID: String, google: GoogleCode?)
    /// Gives the Node a new Gmail app password for a Gmail account it serves but can no longer
    /// sign in to; the service keeps it as the account's sign-in on this Mac once the Node took it.
    case signInAgainWithAppPassword(accountID: String, appPassword: AppPassword)
    /// The pending switches and which Node accounts have a sign-in on this Mac.
    case state
    /// Runs the catalog pass and the pending switches now.
    case checkNow
    /// Releases every former Node's accounts (#76: the Nodes no live membership trusts): one signed
    /// in on this Mac goes back to Direct with its mail, any other is removed.
    case releaseAll
    /// Sync now: the service's Node mirror passes now, ahead of other Node requests. The reply
    /// carries `mirror` as it stood when asked.
    case wakeMirror
    /// The service's Node mirror: its passes and each Node account's state (`mirror`).
    case mirrorStatus
    /// `command` for the membership whose account ID is `nodeAccountID` (#76): a move gives the account to that
    /// membership's Node, the one the person chose on the Sync Node page. One nested in another is refused. An
    /// older service can't read it and refuses it, never moving to its active membership instead.
    indirect case forMembership(nodeAccountID: String, command: PlainpostNodeAccountCommand)

    /// A Gmail authorization code for the Node's client: single use, bound to its PKCE
    /// verifier. Never logged.
    public struct GoogleCode: Equatable, Sendable, Codable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
        public let code: String
        public let verifier: String
        public let redirectURI: String

        public init(code: String, verifier: String, redirectURI: String) {
            self.code = code
            self.verifier = verifier
            self.redirectURI = redirectURI
        }

        public var description: String { "GoogleCode(redacted)" }
        public var debugDescription: String { description }
        public var customMirror: Mirror { Mirror(self, children: [], displayStyle: .struct) }
    }

    /// A Microsoft authorization code for the Node's client: single use, bound to its PKCE
    /// verifier. Never logged.
    public struct MicrosoftCode: Equatable, Sendable, Codable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
        public let code: String
        public let verifier: String
        public let redirectURI: String

        public init(code: String, verifier: String, redirectURI: String) {
            self.code = code
            self.verifier = verifier
            self.redirectURI = redirectURI
        }

        public var description: String { "MicrosoftCode(redacted)" }
        public var debugDescription: String { description }
        public var customMirror: Mirror { Mirror(self, children: [], displayStyle: .struct) }
    }

    /// A Google app password for the Node. Never logged.
    public struct AppPassword: Equatable, Sendable, Codable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
        public let value: String

        public init(value: String) {
            self.value = value
        }

        public var description: String { "AppPassword(redacted)" }
        public var debugDescription: String { description }
        public var customMirror: Mirror { Mirror(self, children: [], displayStyle: .struct) }
    }

    public var description: String {
        switch self {
        case let .moveWithAppPassword(accountID, _): "moveWithAppPassword(\(accountID), appPassword: redacted)"
        case let .moveWithMicrosoft(accountID, _): "moveWithMicrosoft(\(accountID), microsoft: redacted)"
        case let .signInAgainWithMicrosoft(accountID, _): "signInAgainWithMicrosoft(\(accountID), microsoft: redacted)"
        case let .signInAgainWithAppPassword(accountID, _): "signInAgainWithAppPassword(\(accountID), appPassword: redacted)"
        case let .move(accountID, google): "move(\(accountID), google: \(google == nil ? "none" : "redacted"))"
        case let .signInAgain(accountID, google): "signInAgain(\(accountID), google: \(google == nil ? "none" : "redacted"))"
        case .state: "state"
        case .checkNow: "checkNow"
        case .releaseAll: "releaseAll"
        case .wakeMirror: "wakeMirror"
        case .mirrorStatus: "mirrorStatus"
        case let .forMembership(_, command): "forMembership(\(command.description))"
        }
    }

    public var debugDescription: String { description }
    /// No payload is reflected: a command may carry a one-time code or a password.
    public var customMirror: Mirror { Mirror(self, children: [], displayStyle: .enum) }

    /// `self` for `nodeAccountID`'s membership; nil leaves it for the active one.
    public func scoped(to nodeAccountID: String?) -> PlainpostNodeAccountCommand {
        guard let nodeAccountID else { return self }
        if case let .forMembership(_, command) = self { return .forMembership(nodeAccountID: nodeAccountID, command: command) }
        return .forMembership(nodeAccountID: nodeAccountID, command: self)
    }

    /// The bound on either payload on the wire.
    public static let maximumEncodedSize = 64 * 1024

    public func encoded() throws -> Data {
        let data = try JSONEncoder().encode(self)
        guard data.count <= Self.maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        return data
    }

    public static func decode(_ data: Data) throws -> PlainpostNodeAccountCommand {
        guard data.count <= maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        return try JSONDecoder().decode(Self.self, from: data)
    }
}

/// The service's answer: a move's outcome (for `.move`), the pending switches, and the
/// Node accounts this Mac holds a sign-in for. No credential or token; a message may name
/// the account's address, for the app to show.
public struct PlainpostNodeAccountReply: Equatable, Sendable, Codable {
    public enum MoveOutcome: Equatable, Sendable, Codable {
        /// The account is on the Node and this Mac switched to it.
        case moved
        /// The Node has it and is catching up; this Mac switches on its own.
        case switchPending
        /// Gmail: sign in to Google with this client ID, then move again with the code.
        case googleSignInRequired(clientID: String)
        /// Gmail with no app password on this Mac to give the Node: move (or sign in) again with
        /// one the user enters.
        case appPasswordRequired
        /// Outlook: sign in to Microsoft with this client ID and these scopes, then move again
        /// with the code.
        case microsoftSignInRequired(clientID: String, scopes: [String])
        /// Outlook on a Node without its own Microsoft client: the account stays on this Mac.
        case microsoftNotSetUp
        case failed(message: String, code: String?)
        /// The Node took the Gmail app password and the move (or Sign In Again) went on, but this Mac couldn't keep
        /// the password, so it can't sync the account while the Node is away (#102). `switchPending`: a move that
        /// waits for the Node to catch up, as `.switchPending`; otherwise as `.moved`.
        case notKeptHere(switchPending: Bool, message: String, code: String?)
    }

    public struct PendingSwitch: Equatable, Sendable, Codable {
        public enum State: String, Equatable, Sendable, Codable {
            case waiting, switching, problem
        }

        public let accountID: String
        public let state: State
        public let message: String?
        public let code: String?

        public init(accountID: String, state: State, message: String? = nil, code: String? = nil) {
            self.accountID = accountID
            self.state = state
            self.message = message
            self.code = code
        }
    }

    public var move: MoveOutcome?
    public var pending: [PendingSwitch]
    /// Node accounts whose provider sign-in is on this Mac: they keep syncing from here
    /// while the Node is away.
    public var signedInHere: [String]
    /// The account's verified trust names a Sync Node: moves can be offered.
    public var nodeConnected: Bool
    /// The service's Node mirror (`wakeMirror`, `mirrorStatus`); nil for the other commands,
    /// or when the service runs no mirror.
    public var mirror: PlainpostNodeMirrorStatus?

    public init(move: MoveOutcome? = nil, pending: [PendingSwitch] = [], signedInHere: [String] = [], nodeConnected: Bool = false,
                mirror: PlainpostNodeMirrorStatus? = nil) {
        self.move = move
        self.pending = pending
        self.signedInHere = signedInHere
        self.nodeConnected = nodeConnected
        self.mirror = mirror
    }

    public func encoded() throws -> Data {
        let data = try JSONEncoder().encode(self)
        guard data.count <= PlainpostNodeAccountCommand.maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        return data
    }

    public static func decode(_ data: Data) throws -> PlainpostNodeAccountReply {
        guard data.count <= PlainpostNodeAccountCommand.maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        return try JSONDecoder().decode(Self.self, from: data)
    }
}
