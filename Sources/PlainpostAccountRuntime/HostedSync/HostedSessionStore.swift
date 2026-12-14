import Foundation
import PlainpostAccountProtocol

/// The one hosted session slot. `save` takes the `hosted.session.v1` bytes as
/// Central sent them.
public protocol HostedSessionStoring: Sendable {
    func load() throws -> HostedSession?
    func save(_ document: Data) throws
    func clear() throws
}

/// The hosted session in the app's Keychain: item
/// `com.marynavdovenko.Plainpost.HostedSession.v1` / `current`, device-only,
/// value the `hosted.session.v1` bytes as received. Each app passes its own group, never one
/// another process shares: the Mac `PlainpostMacAppKeychain.accessGroup`, iOS
/// `PlainpostIOSAppKeychain.accessGroup`.
public final class KeychainHostedSessionStore: HostedSessionStoring {
    static let service = "com.marynavdovenko.Plainpost.HostedSession.v1"
    static let account = "current"

    static func storageKey(accessGroup: String?) -> AccountSecretKey {
        AccountSecretKey(service: service, account: account, accessGroup: accessGroup)
    }

    private let secretStore: any AccountSecretStoring
    private let key: AccountSecretKey

    /// The Keychain access group the session is kept in.
    public var accessGroup: String? { key.accessGroup }

    public convenience init(accessGroup: String) {
        self.init(secretStore: KeychainAccountSecretStore(), accessGroup: accessGroup)
    }

    init(secretStore: any AccountSecretStoring, accessGroup: String?) {
        self.secretStore = secretStore
        key = Self.storageKey(accessGroup: accessGroup)
    }

    public func load() throws -> HostedSession? {
        guard let record = try secretStore.load(key) else { return nil }
        guard record.attributes == .deviceOnly, let session = try? HostedSyncWire.decodeSession(record.value) else { throw AccountRuntimeError.corruptSecret }
        return session
    }

    /// Writes `document` with a compare-and-swap on the slot's previous bytes,
    /// so a concurrent writer is never silently overwritten mid-write.
    public func save(_ document: Data) throws {
        guard (try? HostedSyncWire.decodeSession(document)) != nil else { throw AccountRuntimeError.corruptSecret }
        for _ in 0 ..< 3 {
            let previous = try secretStore.load(key)?.value
            if previous == document { return }
            if try secretStore.compareAndSwap(expected: previous, replacement: document, key: key, attributes: .deviceOnly) { return }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    public func clear() throws {
        try secretStore.delete(key)
    }
}
