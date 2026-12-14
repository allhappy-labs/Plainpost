import Foundation
import PlainpostAccountProtocol

// Email and passkey sign-in (email-passkey sign-in design §7; Protocol/hosted-session-v1; Go
// `hostedwire/signin.go`). Requests are written as hostedwire encodes them and refused here when hostedwire's
// strict decoder would refuse them; answers are read forward-compatibly, as the rest of `HostedSyncWire`.

/// `hosted.email-sign-in-challenge.v1`: the challenge only this app holds (the mail carries the code alone).
public struct HostedEmailSignInChallenge: Equatable, Sendable {
    public let challengeID: String
    public let expiresAt: Date
    public let codeLength: Int

    public init(challengeID: String, expiresAt: Date, codeLength: Int) {
        self.challengeID = challengeID
        self.expiresAt = expiresAt
        self.codeLength = codeLength
    }
}

/// `hosted.email-sign-in-no-account.v1`: a proven address no account uses, and the one-use ticket that creates
/// one (owner decision Q6: the app asks first). The ticket never reaches a description or `Mirror`.
public struct HostedEmailSignInNoAccount: Equatable, Sendable, CustomStringConvertible, CustomReflectable {
    public let ticket: String
    public let expiresAt: Date

    public init(ticket: String, expiresAt: Date) {
        self.ticket = ticket
        self.expiresAt = expiresAt
    }

    public var description: String { "HostedEmailSignInNoAccount(redacted)" }
    public var customMirror: Mirror { Mirror(self, children: ["expiresAt": expiresAt], displayStyle: .struct) }
}

/// An email finalize's answer: a session, or no account for the proven address.
public enum HostedEmailSignInResult: Equatable, Sendable {
    case session(HostedSession)
    case noAccount(HostedEmailSignInNoAccount)
}

/// `hosted.passkey-request-options.v1`: a discoverable-credential assertion request.
public struct HostedPasskeyRequestOptions: Equatable, Sendable {
    public let challengeID: String
    public let challenge: Data
    public let rpID: String
    public let timeout: TimeInterval

    public init(challengeID: String, challenge: Data, rpID: String, timeout: TimeInterval) {
        self.challengeID = challengeID
        self.challenge = challenge
        self.rpID = rpID
        self.timeout = timeout
    }
}

/// `hosted.passkey-creation-options.v1`: a resident-key creation for the account's random user handle, excluding
/// its passkeys already registered.
public struct HostedPasskeyCreationOptions: Equatable, Sendable {
    public let challengeID: String
    public let challenge: Data
    public let rpID: String
    public let timeout: TimeInterval
    public let userHandle: Data
    public let userName: String
    public let excludeCredentials: [Data]

    public init(challengeID: String, challenge: Data, rpID: String, timeout: TimeInterval, userHandle: Data, userName: String, excludeCredentials: [Data]) {
        self.challengeID = challengeID
        self.challenge = challenge
        self.rpID = rpID
        self.timeout = timeout
        self.userHandle = userHandle
        self.userName = userName
        self.excludeCredentials = excludeCredentials
    }
}

/// The authenticator's assertion, byte for byte (`hosted.passkey-assertion.v1` without its challenge).
public struct HostedPasskeyAssertion: Equatable, Sendable {
    public let credentialID: Data
    public let clientDataJSON: Data
    public let authenticatorData: Data
    public let signature: Data
    public let userHandle: Data

    public init(credentialID: Data, clientDataJSON: Data, authenticatorData: Data, signature: Data, userHandle: Data) {
        self.credentialID = credentialID
        self.clientDataJSON = clientDataJSON
        self.authenticatorData = authenticatorData
        self.signature = signature
        self.userHandle = userHandle
    }
}

/// The authenticator's new credential (`hosted.passkey-registration.v1` without its challenge).
public struct HostedPasskeyRegistration: Equatable, Sendable {
    public let credentialID: Data
    public let clientDataJSON: Data
    public let attestationObject: Data
    public let transports: [String]

    public init(credentialID: Data, clientDataJSON: Data, attestationObject: Data, transports: [String]) {
        self.credentialID = credentialID
        self.clientDataJSON = clientDataJSON
        self.attestationObject = attestationObject
        self.transports = transports
    }
}

/// `hosted.sign-in-methods.v1`: the account's ways in and its recent sign-in changes, newest first.
public struct HostedSignInMethods: Equatable, Sendable {
    public struct Identity: Equatable, Sendable, Identifiable {
        public let id: String
        /// `apple` or `email` today; a later provider is listed by name.
        public let provider: String
        /// The masked address of an email identity (`o•••@example.com`); nil for Apple.
        public let label: String?
        public let addedAt: Date
        public let lastUsedAt: Date
        public init(id: String, provider: String, label: String?, addedAt: Date, lastUsedAt: Date) {
            self.id = id
            self.provider = provider
            self.label = label
            self.addedAt = addedAt
            self.lastUsedAt = lastUsedAt
        }
    }

    public struct Passkey: Equatable, Sendable, Identifiable {
        public let id: String
        public let name: String
        /// Backed up by its provider (iCloud Keychain).
        public let synced: Bool
        public let addedAt: Date
        public let lastUsedAt: Date?
        /// A recovery hold (Q3): the passkey can't sign in before it.
        public let holdUntil: Date?
        public init(id: String, name: String, synced: Bool, addedAt: Date, lastUsedAt: Date?, holdUntil: Date?) {
            self.id = id
            self.name = name
            self.synced = synced
            self.addedAt = addedAt
            self.lastUsedAt = lastUsedAt
            self.holdUntil = holdUntil
        }
    }

    public struct Event: Equatable, Sendable {
        public enum Kind: String, Sendable {
            case identityAdded = "identity_added", identityRemoved = "identity_removed", passkeyAdded = "passkey_added"
            case passkeyRemoved = "passkey_removed", recoveryHold = "recovery_hold", recoveryCancelled = "recovery_cancelled"
        }
        public let kind: Kind
        public let platform: String?
        public let at: Date
        public init(kind: Kind, platform: String?, at: Date) {
            self.kind = kind
            self.platform = platform
            self.at = at
        }
    }

    public let identities: [Identity]
    public let passkeys: [Passkey]
    public let events: [Event]

    public init(identities: [Identity], passkeys: [Passkey], events: [Event]) {
        self.identities = identities
        self.passkeys = passkeys
        self.events = events
    }
}

/// The email sign-in address and code rules both sides share (Protocol/hosted-session-v1 address.json and
/// code-input.json; Go `hostedemail.ValidateAddress`, `MaskAddress`, `hostedwire.NormalizeEmailSignInCode`).
public enum HostedSignInText {
    /// `hostedemail.MaxAddressBytes`.
    public static let maximumAddressBytes = 254
    /// `hostedwire.EmailSignInCodeLength` (owner decision Q1).
    public static let codeLength = 8

    /// One bare ASCII address with a dotted domain (punycode for an international one): exactly what
    /// `hostedemail.ValidateAddress` accepts, so the app refuses before sending what Central would refuse.
    public static func isValidAddress(_ address: String) -> Bool {
        let bytes = Array(address.utf8)
        guard !bytes.isEmpty, bytes.count <= maximumAddressBytes else { return false }
        let specials = Set("<>(),:;\"\\[]".utf8)
        guard bytes.allSatisfy({ $0 > 0x20 && $0 < 0x7f && !specials.contains($0) }) else { return false }
        let parts = bytes.split(separator: UInt8(ascii: "@"), omittingEmptySubsequences: false)
        guard parts.count == 2 else { return false }
        let local = Array(parts[0]), domain = Array(parts[1])
        // net/mail's dot-atom: atext runs joined by single dots, on both sides.
        guard dotAtom(local), dotAtom(domain), local.count <= 64, domain.contains(UInt8(ascii: ".")) else { return false }
        for label in domain.split(separator: UInt8(ascii: "."), omittingEmptySubsequences: false) {
            guard !label.isEmpty, label.count <= 63, label.first != UInt8(ascii: "-"), label.last != UInt8(ascii: "-") else { return false }
        }
        return true
    }

    /// The identity's key: the address in lower case, nothing else folded (Gmail dots and `+tags` stay distinct).
    public static func normalizedAddress(_ address: String) -> String? {
        isValidAddress(address) ? address.lowercased() : nil
    }

    /// A valid address as a sign-in method names it: its first character, "•••", then the domain, lower case.
    public static func maskedAddress(_ address: String) -> String? {
        guard let normalized = normalizedAddress(address), let at = normalized.firstIndex(of: "@") else { return nil }
        return String(normalized[normalized.startIndex]) + "•••" + normalized[at...]
    }

    /// What a person typed, as the app sends it: white space and dashes removed, then exactly eight ASCII digits;
    /// nil otherwise ("That code doesn't work." without sending it).
    public static func normalizedCode(_ typed: String) -> String? {
        var digits = ""
        for scalar in typed.unicodeScalars {
            if scalar.properties.isWhitespace || scalar == "-" || (0x2010 ... 0x2015).contains(scalar.value) || scalar.value == 0x2212 { continue }
            guard ("0" ... "9").contains(scalar) else { return nil }
            digits.unicodeScalars.append(scalar)
        }
        return digits.count == codeLength ? digits : nil
    }

    private static func dotAtom(_ bytes: [UInt8]) -> Bool {
        let atextSpecials = Set("!#$%&'*+-/=?^_`{|}~".utf8)
        let atoms = bytes.split(separator: UInt8(ascii: "."), omittingEmptySubsequences: false)
        return atoms.allSatisfy { atom in
            !atom.isEmpty && atom.allSatisfy { ($0 >= 0x30 && $0 <= 0x39) || ($0 >= 0x41 && $0 <= 0x5a) || ($0 >= 0x61 && $0 <= 0x7a) || atextSpecials.contains($0) }
        }
    }
}

extension HostedSyncWire {
    /// The email provider: `/v1/hosted/sessions/email/…` and `/v1/hosted/identities/email/…`.
    public static let providerEmail = "email"
    /// A passkey session's provider.
    public static let providerPasskey = "passkey"
    static let emailSignInBeginKind = "hosted.email-sign-in-begin.v1"
    static let emailSignInChallengeKind = "hosted.email-sign-in-challenge.v1"
    static let emailSignInFinalizeKind = "hosted.email-sign-in-finalize.v1"
    static let emailSignInNoAccountKind = "hosted.email-sign-in-no-account.v1"
    static let passkeySignInBeginKind = "hosted.passkey-sign-in-begin.v1"
    static let passkeyRequestOptionsKind = "hosted.passkey-request-options.v1"
    static let passkeyAssertionKind = "hosted.passkey-assertion.v1"
    static let passkeyRegistrationBeginKind = "hosted.passkey-registration-begin.v1"
    static let passkeyCreationOptionsKind = "hosted.passkey-creation-options.v1"
    static let passkeyRegistrationKind = "hosted.passkey-registration.v1"
    static let signInMethodsKind = "hosted.sign-in-methods.v1"

    // hostedwire's bounds (signin.go).
    static let platforms = ["ios", "macos"]
    static let maximumEmailWireBytes = 1024
    static let maximumCodeBytes = 16
    static let credentialIDBytes = 16 ... 1023
    static let clientDataJSONBytes = 1 ... 4096
    static let authenticatorDataBytes = 37 ... 2048
    static let signatureBytes = 1 ... 1024
    static let attestationObjectBytes = 1 ... (16 * 1024)
    static let userHandleBytes = 1 ... 64
    static let maximumUserNameBytes = 256
    static let maximumRPIDBytes = 253
    static let maximumTransports = 8
    static let maximumPasskeyNameBytes = 64
    static let maximumMethodLabelBytes = 320
    static let passkeyTimeoutMs = 1000 ... (10 * 60 * 1000)
    /// `MaxPasskeysPerAccount`: a creation's excludeCredentials.
    static let maximumPasskeysPerAccount = 20
    /// `MaxListedPasskeys`: above the cap, so an account past it still lists and removes every passkey.
    static let maximumListedPasskeys = 64
    static let maximumSignInIdentities = 8
    static let maximumSecurityEvents = 50

    // MARK: Paths

    static let signInMethodsPath = "/v1/hosted/sign-in-methods"
    static let passkeysPath = "/v1/hosted/passkeys"

    /// `/v1/hosted/identities/{provider}/begin` or `/finalize`: a link from a strong session.
    static func identityLinkPath(provider: String, _ action: String) -> String {
        "/v1/hosted/identities/\(provider)/\(action)"
    }

    static func identityPath(id: String) throws -> String { "/v1/hosted/identities/\(try uuid(id))" }
    static func passkeyPath(id: String) throws -> String { "\(passkeysPath)/\(try uuid(id))" }
    static func passkeyHoldCancelPath(id: String) throws -> String { "\(passkeysPath)/holds/\(try uuid(id))/cancel" }

    // MARK: Requests

    static func emailSignInBegin(platform: String, address: String) throws -> Data {
        guard platforms.contains(platform), !address.isEmpty, address.utf8.count <= maximumEmailWireBytes else { throw HostedCentralError.refused(.invalidRequest) }
        return encodeObject([("address", string(address)), ("kind", string(emailSignInBeginKind)), ("platform", string(platform))])
    }

    /// `create` is the no-account answer's ticket; present, the finalize creates the account.
    static func emailSignInFinalize(challengeID: String, code: String, create: String?) throws -> Data {
        guard !code.isEmpty, code.utf8.count <= maximumCodeBytes, code.utf8.allSatisfy({ $0 >= 0x30 && $0 <= 0x39 }) else { throw HostedCentralError.refused(.invalidRequest) }
        var members = [("challengeID", string(try request(uuid(challengeID)))), ("code", string(code))]
        if let create { members.append(("create", string(try request(token(create))))) }
        members.append(("kind", string(emailSignInFinalizeKind)))
        return encodeObject(members)
    }

    static func passkeySignInBegin(platform: String) throws -> Data {
        guard platforms.contains(platform) else { throw HostedCentralError.refused(.invalidRequest) }
        return encodeObject([("kind", string(passkeySignInBeginKind)), ("platform", string(platform))])
    }

    static func passkeyAssertion(challengeID: String, _ assertion: HostedPasskeyAssertion) throws -> Data {
        guard credentialIDBytes.contains(assertion.credentialID.count), clientDataJSONBytes.contains(assertion.clientDataJSON.count),
              authenticatorDataBytes.contains(assertion.authenticatorData.count), signatureBytes.contains(assertion.signature.count),
              userHandleBytes.contains(assertion.userHandle.count)
        else { throw HostedCentralError.refused(.invalidRequest) }
        return encodeObject([
            ("authenticatorData", base64URL(assertion.authenticatorData)), ("challengeID", string(try request(uuid(challengeID)))),
            ("clientDataJSON", base64URL(assertion.clientDataJSON)), ("credentialID", base64URL(assertion.credentialID)),
            ("kind", string(passkeyAssertionKind)), ("signature", base64URL(assertion.signature)), ("userHandle", base64URL(assertion.userHandle)),
        ])
    }

    static var passkeyRegistrationBegin: Data { encodeObject([("kind", string(passkeyRegistrationBeginKind))]) }

    /// The transport hints are sent sorted and unique, as hostedwire requires.
    static func passkeyRegistration(challengeID: String, _ registration: HostedPasskeyRegistration) throws -> Data {
        let transports = Array(Set(registration.transports)).sorted { Array($0.utf8).lexicographicallyPrecedes(Array($1.utf8)) }
        guard credentialIDBytes.contains(registration.credentialID.count), clientDataJSONBytes.contains(registration.clientDataJSON.count),
              attestationObjectBytes.contains(registration.attestationObject.count), transports.count <= maximumTransports,
              transports.allSatisfy(validTransport)
        else { throw HostedCentralError.refused(.invalidRequest) }
        return encodeObject([
            ("attestationObject", base64URL(registration.attestationObject)), ("challengeID", string(try request(uuid(challengeID)))),
            ("clientDataJSON", base64URL(registration.clientDataJSON)), ("credentialID", base64URL(registration.credentialID)),
            ("kind", string(passkeyRegistrationKind)), ("transports", "[" + transports.map(string).joined(separator: ",") + "]"),
        ])
    }

    // MARK: Answers

    static func decodeEmailSignInChallenge(_ data: Data) throws -> HostedEmailSignInChallenge {
        let fields = try document(data, kind: emailSignInChallengeKind)
        let codeLength = try requiredInt(fields, "codeLength")
        guard (4 ... maximumCodeBytes).contains(codeLength) else { throw HostedCentralError.untrusted }
        return HostedEmailSignInChallenge(challengeID: try uuid(requiredString(fields, "challengeID")), expiresAt: try time(requiredString(fields, "expiresAt")), codeLength: codeLength)
    }

    static func decodeEmailSignInNoAccount(_ data: Data) throws -> HostedEmailSignInNoAccount {
        let fields = try document(data, kind: emailSignInNoAccountKind)
        return HostedEmailSignInNoAccount(ticket: try token(requiredString(fields, "ticket")), expiresAt: try time(requiredString(fields, "expiresAt")))
    }

    /// An email finalize answers a session or no account; anything else is untrusted.
    static func decodeEmailSignInResult(_ data: Data) throws -> HostedEmailSignInResult {
        let fields = try object(data)
        switch try requiredString(fields, "kind") {
        case sessionKind: return .session(try decodeSession(data))
        case emailSignInNoAccountKind: return .noAccount(try decodeEmailSignInNoAccount(data))
        default: throw HostedCentralError.untrusted
        }
    }

    static func decodePasskeyRequestOptions(_ data: Data) throws -> HostedPasskeyRequestOptions {
        let fields = try document(data, kind: passkeyRequestOptionsKind)
        return HostedPasskeyRequestOptions(
            challengeID: try uuid(requiredString(fields, "challengeID")), challenge: try bytes(requiredString(fields, "challenge"), 32 ... 32),
            rpID: try rpID(requiredString(fields, "rpID")), timeout: try timeout(fields)
        )
    }

    static func decodePasskeyCreationOptions(_ data: Data) throws -> HostedPasskeyCreationOptions {
        let fields = try document(data, kind: passkeyCreationOptionsKind)
        guard let excludeData = fields["excludeCredentials"], let elements = try? NodeAccountRawJSON.elements(excludeData, maximumCount: maximumPasskeysPerAccount) else { throw HostedCentralError.untrusted }
        let exclude = try elements.map { element -> Data in
            guard element.first == 0x22, let text = try? NodeAccountRawJSON.string(element) else { throw HostedCentralError.untrusted }
            return try bytes(text, credentialIDBytes)
        }
        let userName = try requiredString(fields, "userName")
        guard validText(userName, maximumBytes: maximumUserNameBytes) else { throw HostedCentralError.untrusted }
        return HostedPasskeyCreationOptions(
            challengeID: try uuid(requiredString(fields, "challengeID")), challenge: try bytes(requiredString(fields, "challenge"), 32 ... 32),
            rpID: try rpID(requiredString(fields, "rpID")), timeout: try timeout(fields),
            userHandle: try bytes(requiredString(fields, "userHandle"), userHandleBytes), userName: userName, excludeCredentials: exclude
        )
    }

    /// An event of a kind this build doesn't know is set aside, so a newer Central can't break the list.
    static func decodeSignInMethods(_ data: Data) throws -> HostedSignInMethods {
        let fields = try document(data, kind: signInMethodsKind)
        func list(_ name: String, _ maximum: Int) throws -> [[String: Data]] {
            guard let member = fields[name], let elements = try? NodeAccountRawJSON.elements(member, maximumCount: maximum) else { throw HostedCentralError.untrusted }
            return try elements.map(object)
        }
        let identities = try list("identities", maximumSignInIdentities).map { identity -> HostedSignInMethods.Identity in
            let label = try optionalString(identity, "label")
            guard validProvider(try requiredString(identity, "provider")), label.map({ validText($0, maximumBytes: maximumMethodLabelBytes) }) ?? true else { throw HostedCentralError.untrusted }
            return HostedSignInMethods.Identity(
                id: try uuid(requiredString(identity, "id")), provider: try requiredString(identity, "provider"), label: label,
                addedAt: try time(requiredString(identity, "addedAt")), lastUsedAt: try time(requiredString(identity, "lastUsedAt"))
            )
        }
        let passkeys = try list("passkeys", maximumListedPasskeys).map { passkey -> HostedSignInMethods.Passkey in
            let name = try requiredString(passkey, "name")
            guard validText(name, maximumBytes: maximumPasskeyNameBytes), let synced = try optionalBool(passkey, "synced") else { throw HostedCentralError.untrusted }
            return HostedSignInMethods.Passkey(
                id: try uuid(requiredString(passkey, "id")), name: name, synced: synced, addedAt: try time(requiredString(passkey, "addedAt")),
                lastUsedAt: try optionalString(passkey, "lastUsedAt").map(time), holdUntil: try optionalString(passkey, "holdUntil").map(time)
            )
        }
        let events = try list("events", maximumSecurityEvents).compactMap { event -> HostedSignInMethods.Event? in
            let at = try time(requiredString(event, "at"))
            let platform = try optionalString(event, "platform")
            guard platform.map(validProvider) ?? true else { throw HostedCentralError.untrusted }
            guard let kind = HostedSignInMethods.Event.Kind(rawValue: try requiredString(event, "kind")) else { return nil }
            return HostedSignInMethods.Event(kind: kind, platform: platform, at: at)
        }
        return HostedSignInMethods(identities: identities, passkeys: passkeys, events: events)
    }

    /// A `hosted.problem.v1` body's code and status, both required; nil for any other document or a code outside
    /// the closed set.
    static func decodeProblem(_ data: Data) -> (code: HostedProblemCode, status: Int)? {
        guard let fields = try? document(data, kind: problemKind), let text = try? requiredString(fields, "code"),
              let code = HostedProblemCode(rawValue: text), let status = try? requiredInt(fields, "status"), (400 ... 599).contains(status)
        else { return nil }
        return (code, status)
    }

    // MARK: Helpers

    /// A request member that fails its check: the app never sends it.
    private static func request<T>(_ value: @autoclosure () throws -> T) throws -> T {
        do { return try value() } catch { throw HostedCentralError.refused(.invalidRequest) }
    }

    private static func base64URL(_ value: Data) -> String { string(AccountWireCodec.encodeBase64URL(value)) }

    /// base64url without padding (its one spelling) of a length in `range`.
    private static func bytes(_ text: String, _ range: ClosedRange<Int>) throws -> Data {
        guard let decoded = try? AccountWireCodec.decodeBase64URL(text), range.contains(decoded.count) else { throw HostedCentralError.untrusted }
        return decoded
    }

    /// A JSON integer as Go writes it: an optional minus, then digits without a leading zero.
    static func requiredInt(_ fields: [String: Data], _ name: String) throws -> Int {
        guard let data = fields[name], data.count <= 18 else { throw HostedCentralError.untrusted }
        let digits = data.first == 0x2d ? data.dropFirst() : data[...]
        guard !digits.isEmpty, digits.allSatisfy({ $0 >= 0x30 && $0 <= 0x39 }), digits.count == 1 || digits.first != 0x30,
              let value = Int(String(decoding: data, as: UTF8.self))
        else { throw HostedCentralError.untrusted }
        return value
    }

    private static func timeout(_ fields: [String: Data]) throws -> TimeInterval {
        let milliseconds = try requiredInt(fields, "timeoutMs")
        guard passkeyTimeoutMs.contains(milliseconds) else { throw HostedCentralError.untrusted }
        return TimeInterval(milliseconds) / 1000
    }

    /// hostedwire's `validRPID`: a lower-case DNS name.
    private static func rpID(_ text: String) throws -> String {
        guard !text.isEmpty, text.utf8.count <= maximumRPIDBytes else { throw HostedCentralError.untrusted }
        for label in text.utf8.split(separator: UInt8(ascii: "."), omittingEmptySubsequences: false) {
            guard !label.isEmpty, label.count <= 63, label.first != UInt8(ascii: "-"), label.last != UInt8(ascii: "-"),
                  label.allSatisfy({ ($0 >= 0x61 && $0 <= 0x7a) || ($0 >= 0x30 && $0 <= 0x39) || $0 == 0x2d })
            else { throw HostedCentralError.untrusted }
        }
        return text
    }

    /// hostedwire's `validText`: 1…maximum bytes with no control character.
    private static func validText(_ text: String, maximumBytes: Int) -> Bool {
        !text.isEmpty && text.utf8.count <= maximumBytes && !text.unicodeScalars.contains { $0.properties.generalCategory == .control }
    }

    /// hostedwire's `validTransport`: `[a-z][a-z-]{0,31}`.
    private static func validTransport(_ text: String) -> Bool {
        guard let first = text.utf8.first, (0x61 ... 0x7a).contains(first), text.utf8.count <= 32 else { return false }
        return text.utf8.allSatisfy { (0x61 ... 0x7a).contains($0) || $0 == 0x2d }
    }
}
