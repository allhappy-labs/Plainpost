import CryptoKit
import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostSecrets

/// The core's SecretStore host port (spec A4; phase 4 plan decision 12): answers `secretGet`,
/// `secretPut`, `secretDelete` and `secretProbe` (CR-5: whether a record is there, without its value) from the
/// credential vault, the same records `MailCredentialKeys`
/// names (`account:<id>:imap-password`, …). On the Mac it is the service's vault (the writer core
/// runs there); on the iPhone the app's.
///
/// A ref names only one account's mail credentials, its CalDAV passwords and its Google Calendar grant, so the
/// core can never read another vault record. A `revision` is the first 53 bits of the stored value's SHA-256: `secretPut` with a
/// revision writes only when the stored value still has it (the rotation's compare-and-swap). Host
/// requests run one at a time (the bridge's host executor), so the compare and the write don't
/// interleave with another host request; they aren't atomic against the vault's other writers in
/// the process (today's Swift token providers), which go when the apps switch to the core (P4-f).
public struct CoreSecretHost: Sendable {
    public enum Refusal: Error, Equatable, Sendable, CustomStringConvertible {
        /// The ref's account ID (or a calendarPassword's connection) isn't one a vault record key can carry.
        case invalidAccountID
        /// The stored value isn't UTF-8 text (every mail credential is).
        case notText

        public var description: String {
            switch self {
            case .invalidAccountID: "the secretRef's accountID can't name a vault record"
            case .notText: "the stored secret isn't text"
            }
        }
    }

    private let vault: any CredentialVault

    public init(vault: any CredentialVault) {
        self.vault = vault
    }

    /// The vault record a ref names.
    public static func recordKey(_ ref: CoreAPIV1.SecretRef) throws -> CredentialRecordKey {
        let raw = ref.accountID
        guard !raw.isEmpty, raw.utf8.count <= 256,
              !raw.unicodeScalars.contains(where: { $0 == ":" || $0.properties.isWhitespace || $0.properties.generalCategory == .control })
        else { throw Refusal.invalidAccountID }
        let id = AccountID(raw)
        if ref.kind == .calendarPassword {
            // The calendar scope (phase 7 decision 8): one CalDAV password per calendar connection, never a mail record.
            guard let connection = ref.calendarConnectionID, MailCredentialKeys.isCalendarConnectionID(connection)
            else { throw Refusal.invalidAccountID }
            return MailCredentialKeys.calendarPassword(id, connectionID: connection)
        }
        guard ref.calendarConnectionID == nil else { throw Refusal.invalidAccountID }
        return switch ref.kind {
        case .imapPassword: MailCredentialKeys.imapPassword(id)
        case .smtpPassword: MailCredentialKeys.smtpPassword(id)
        case .googleRefreshToken: MailCredentialKeys.googleRefreshToken(id)
        case .microsoftRefreshToken: MailCredentialKeys.microsoftRefreshToken(id)
        case .googleCalendarRefreshToken: MailCredentialKeys.googleCalendarRefreshToken(id)
        case .calendarPassword: MailCredentialKeys.calendarPassword(id, connectionID: ref.calendarConnectionID ?? "")
        }
    }

    /// A value's revision: the first 53 bits of its SHA-256 (a JSON-safe integer).
    public static func revision(of value: Data) -> Int {
        let digest = Array(SHA256.hash(data: value))
        let bits = digest.prefix(8).reduce(UInt64(0)) { ($0 << 8) | UInt64($1) }
        return Int(bits >> 11)
    }

    /// The answer to a secret host request, or nil for any other host request.
    public func answer(_ request: CoreAPIV1.HostRequest) async throws -> CoreAPIV1.HostResult? {
        switch request {
        case .secretGet(let get):
            let key = try Self.recordKey(get.ref)
            guard let stored = try await vault.load(key), !stored.isEmpty else {
                return .secretGetResult(.init(found: false))
            }
            guard let text = String(data: stored, encoding: .utf8) else { throw Refusal.notText }
            return .secretGetResult(.init(found: true, value: text, revision: Self.revision(of: stored)))
        case .secretPut(let put):
            let key = try Self.recordKey(put.ref)
            let value = Data(put.value.utf8)
            if let expected = put.revision {
                guard let stored = try await vault.load(key), Self.revision(of: stored) == expected else {
                    return .secretPutResult(.init(written: false))
                }
            }
            try Task.checkCancellation()
            try await vault.store(value, for: key)
            return .secretPutResult(.init(written: true))
        case .secretDelete(let delete):
            try await vault.remove(Self.recordKey(delete.ref))
            return .secretDeleteResult(.init())
        case .secretProbe(let probe):
            // As `MailProviderSignIn.wasSignedInHere` reads it: a vault that can't answer throws, which the core
            // reads as unreadable, so the switcher never removes an account on a guess (S1).
            guard let stored = try await vault.load(Self.recordKey(probe.ref)), !stored.isEmpty else {
                return .secretProbeResult(.init(state: .absent))
            }
            return .secretProbeResult(.init(state: .present))
        default:
            return nil
        }
    }
}

extension CoreSecretHost {
    /// The secret host requests' family in the host-request registry (`CoreHostRequests`). The core opens
    /// before the credential vault exists, so the vault is installed later
    /// (`PlainpostCoreRuntime.installCredentialVault`); until then a secret request fails, and the core
    /// reports the account `unavailable`.
    static let family: CoreHostRequests.Family = {
        var family = CoreHostRequests.Family(name: "secrets", unavailable: "no credential vault is installed in this process yet") { request in
            switch request {
            case .secretGet, .secretPut, .secretDelete, .secretProbe: true
            default: false
            }
        }
        // The vault is installed right after the writer core and the store open (both apps): a deletion the core
        // resumes at its open waits for it rather than failing until the next open (CR-6).
        family.waitsForInstall = .seconds(3)
        return family
    }()

    /// Installs `host` as the process's secret answerer, or uninstalls it with nil.
    static func install(_ host: CoreSecretHost?) {
        guard let host else { return CoreHostRequests.install(family, nil) }
        let answer: CoreHostRequests.Answer = { request in
            guard let result = try await host.answer(request) else {
                throw CoreHostRequests.Unavailable(description: "not a secret request")
            }
            return result
        }
        CoreHostRequests.install(family, answer)
    }
}
