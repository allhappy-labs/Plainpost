import CryptoKit
import Foundation

/// An outside client's key (agent-actions slice 7; design section 8, owner decision 2026-11-21; the Local API grant,
/// section 16): the P-256 key the CLI made for an MCP client, or the browser extension's native host made for itself,
/// which the person approves in Plainpost's Settings, and the grant that approval issues. The grant ID derives from
/// the public key and the client's kind (`AgentGrantIdentity`), so the client needs nothing back from the app.
public struct AgentClientKey: Sendable {
    public let kind: AgentClientKind
    public let clientName: String
    public let publicKey: P256.Signing.PublicKey
    /// P-256 ECDSA over SHA-256 of the bytes given.
    public let sign: @Sendable (Data) throws -> P256.Signing.ECDSASignature

    /// SEC1 uncompressed, unpadded base64url (core-api's `agentKey`).
    public var agentKey: String { Base64URL.encode(publicKey.x963Representation) }
    public var grantID: String { AgentGrantIdentity.grantID(agentKey: agentKey, kind: kind) }
    public var pairingCode: AgentClientPairingCode? {
        AgentClientPairingCode(clientName: clientName, agentKey: agentKey, kind: kind)
    }

    public init(kind: AgentClientKind = .mcp, clientName: String, publicKey: P256.Signing.PublicKey,
                sign: @escaping @Sendable (Data) throws -> P256.Signing.ECDSASignature) {
        self.kind = kind
        self.clientName = clientName
        self.publicKey = publicKey
        self.sign = sign
    }

    /// A software key (tests).
    public init(kind: AgentClientKind = .mcp, clientName: String, privateKey: P256.Signing.PrivateKey) {
        self.init(kind: kind, clientName: clientName, publicKey: privateKey.publicKey,
                  sign: { try privateKey.signature(for: $0) })
    }
}

/// Where a client keeps each key and the last sequence it signed under the key's grant. The sequence is the client's
/// to keep (the core, and the Mac app's Local API, only need each request above the last they accepted, gaps allowed).
public protocol AgentClientKeyStore: Sendable {
    func key(for clientName: String) throws -> AgentClientKey?
    /// A new key for `clientName`, replacing any it had (its grant, if any, then belongs to no key the client holds).
    func makeKey(for clientName: String) throws -> AgentClientKey
    /// The next sequence to sign `clientName`'s request with, recorded before it is used: above the last recorded,
    /// and at least the current time in milliseconds, so two processes for one client rarely sign the same one and a
    /// lost write never repeats one.
    func nextSequence(for clientName: String, now: Date) throws -> Int
    /// The client's key, made when it has none, when its record can't be read (set aside first: a damaged record
    /// heals, Local API review N8), or when its key's grant is `replacing` (an approval that ended). Checked and made
    /// under one lock across processes, so callers that all find no key, or all find the ended one, make one key
    /// between them (N3).
    func currentKey(for clientName: String, replacing grantID: String?) throws -> AgentClientKey
}

public enum AgentClientKeyStoreError: Error, Equatable {
    case unreadable
    /// This Mac can't make a Secure Enclave key (a virtual machine).
    case noSecureEnclave
}

/// One record per client: its name, the Secure Enclave key's wrapped form and the last sequence.
public struct AgentClientKeyRecord: Codable, Equatable, Sendable {
    public var clientName: String
    /// `SecureEnclave.P256.Signing.PrivateKey.dataRepresentation`: only this Mac's Secure Enclave can use it.
    public var key: String
    public var lastSequence: Int

    public init(clientName: String, key: String, lastSequence: Int) {
        self.clientName = clientName
        self.key = key
        self.lastSequence = lastSequence
    }

    public static func next(after last: Int, now: Date) -> Int {
        let millis = Int((now.timeIntervalSince1970 * 1_000).rounded(.down))
        return min(max(last + 1, millis), AgentRequestSigning.maximumSequence)
    }
}

/// A client's keys on this Mac. The private key never leaves this Mac's Secure Enclave: the CLI and the native host
/// are clients of the service's vault and keep no keychain items of their own
/// (`Scripts/plainpost/assert-service-vault-boundary.sh`), so what they keep is the enclave's wrapped key, which
/// nothing else can sign with, in a file only the person can read (`directory`, 0700, one 0600 record per client named
/// by the SHA-256 of its name): the CLI's MCP clients in `MCPClients/`, the native host's in `BrowserClients/`, both
/// beside Plainpost's database. Every key the store makes is `kind`'s.
public struct SecureEnclaveAgentClientKeyStore: AgentClientKeyStore {
    public let directory: URL
    public let kind: AgentClientKind

    public init(directory: URL, kind: AgentClientKind) {
        self.directory = directory
        self.kind = kind
    }

    /// The client's record: `<SHA-256 of its name, first 16 bytes, hex>.json`.
    public func recordURL(for clientName: String) -> URL {
        let digest = SHA256.hash(data: Data(clientName.utf8)).prefix(16).map { String(format: "%02x", $0) }.joined()
        return directory.appendingPathComponent("\(digest).json", isDirectory: false)
    }

    private func record(_ clientName: String) throws -> AgentClientKeyRecord? {
        let url = recordURL(for: clientName)
        guard FileManager.default.fileExists(atPath: url.path) else { return nil }
        guard let data = try? Data(contentsOf: url),
              let record = try? JSONDecoder().decode(AgentClientKeyRecord.self, from: data),
              record.clientName == clientName else { throw AgentClientKeyStoreError.unreadable }
        return record
    }

    /// The folder, made 0700, or narrowed to 0700 when a looser build made it (security review N1).
    private func prepareDirectory() throws {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: directory.path)
    }

    /// Written to a new 0600 file beside it (created so, `O_EXCL`, never readable by anyone else even for a moment),
    /// then renamed over the record (security review N1).
    private func write(_ record: AgentClientKeyRecord) throws {
        try prepareDirectory()
        let url = recordURL(for: record.clientName)
        let data = try JSONEncoder().encode(record)
        let temporary = url.deletingLastPathComponent().appendingPathComponent(".\(url.lastPathComponent).\(UUID().uuidString)")
        let descriptor = open(temporary.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0o600)
        guard descriptor >= 0 else { throw AgentClientKeyStoreError.unreadable }
        var written = false
        defer { if !written { unlink(temporary.path) } }
        let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        try handle.write(contentsOf: data)
        try handle.synchronize()
        try handle.close()
        guard rename(temporary.path, url.path) == 0 else { throw AgentClientKeyStoreError.unreadable }
        written = true
    }

    private func key(_ record: AgentClientKeyRecord) throws -> AgentClientKey {
        guard let wrapped = Base64URL.decode(record.key),
              let key = try? SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: wrapped) else {
            throw AgentClientKeyStoreError.unreadable
        }
        return AgentClientKey(kind: kind, clientName: record.clientName, publicKey: key.publicKey,
                              sign: { try key.signature(for: $0) })
    }

    public func key(for clientName: String) throws -> AgentClientKey? {
        try record(clientName).map(key)
    }

    public func makeKey(for clientName: String) throws -> AgentClientKey {
        guard SecureEnclave.isAvailable else { throw AgentClientKeyStoreError.noSecureEnclave }
        let key = try SecureEnclave.P256.Signing.PrivateKey()
        let record = AgentClientKeyRecord(clientName: clientName, key: Base64URL.encode(key.dataRepresentation), lastSequence: 0)
        try write(record)
        return try self.key(record)
    }

    public func currentKey(for clientName: String, replacing grantID: String?) throws -> AgentClientKey {
        try locked(clientName) {
            do {
                if let record = try record(clientName) {
                    let key = try key(record)
                    if key.grantID != grantID { return key }
                }
            } catch AgentClientKeyStoreError.unreadable {
                try setAside(clientName)
            }
            return try makeKey(for: clientName)
        }
    }

    /// Renames an unreadable record to `<record>.unreadable-<seconds>` beside it (still 0600), so a new key can be made
    /// and the old one is kept for a look.
    private func setAside(_ clientName: String) throws {
        let url = recordURL(for: clientName)
        let aside = url.path + ".unreadable-\(Int(Date().timeIntervalSince1970))-\(UUID().uuidString.prefix(8))"
        guard rename(url.path, aside) == 0 || errno == ENOENT else { throw AgentClientKeyStoreError.unreadable }
    }

    /// Read, advanced and written under an exclusive lock on the client's lock file, so two processes for one client
    /// never read the same last sequence (security review S3).
    public func nextSequence(for clientName: String, now: Date) throws -> Int {
        try locked(clientName) {
            guard var record = try record(clientName) else { throw AgentClientKeyStoreError.unreadable }
            record.lastSequence = AgentClientKeyRecord.next(after: record.lastSequence, now: now)
            try write(record)
            return record.lastSequence
        }
    }

    /// Runs `body` holding `flock(LOCK_EX)` on `<record>.lock` (made 0600 beside the record; never removed, so every
    /// process locks the same file).
    private func locked<T>(_ clientName: String, _ body: () throws -> T) throws -> T {
        try prepareDirectory()
        let descriptor = open(recordURL(for: clientName).path + ".lock", O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
        guard descriptor >= 0 else { throw AgentClientKeyStoreError.unreadable }
        defer { close(descriptor) }
        var status: Int32
        repeat { status = flock(descriptor, LOCK_EX) } while status != 0 && errno == EINTR
        guard status == 0 else { throw AgentClientKeyStoreError.unreadable }
        defer { flock(descriptor, LOCK_UN) }
        return try body()
    }
}

/// Tests: software keys in memory.
public final class InMemoryAgentClientKeyStore: AgentClientKeyStore, @unchecked Sendable {
    private let lock = NSLock()
    private let kind: AgentClientKind
    private var records: [String: (key: P256.Signing.PrivateKey, last: Int)] = [:]

    public init(kind: AgentClientKind = .mcp, keys: [String: P256.Signing.PrivateKey] = [:]) {
        self.kind = kind
        records = keys.mapValues { ($0, 0) }
    }

    public func key(for clientName: String) throws -> AgentClientKey? {
        lock.withLock { records[clientName].map { AgentClientKey(kind: kind, clientName: clientName, privateKey: $0.key) } }
    }

    public func makeKey(for clientName: String) throws -> AgentClientKey {
        lock.withLock {
            let key = P256.Signing.PrivateKey()
            records[clientName] = (key, 0)
            return AgentClientKey(kind: kind, clientName: clientName, privateKey: key)
        }
    }

    public func currentKey(for clientName: String, replacing grantID: String?) throws -> AgentClientKey {
        lock.withLock {
            if let record = records[clientName] {
                let key = AgentClientKey(kind: kind, clientName: clientName, privateKey: record.key)
                if key.grantID != grantID { return key }
            }
            let key = P256.Signing.PrivateKey()
            records[clientName] = (key, 0)
            return AgentClientKey(kind: kind, clientName: clientName, privateKey: key)
        }
    }

    public func nextSequence(for clientName: String, now: Date) throws -> Int {
        try lock.withLock {
            guard let record = records[clientName] else { throw AgentClientKeyStoreError.unreadable }
            let next = AgentClientKeyRecord.next(after: record.last, now: now)
            records[clientName] = (record.key, next)
            return next
        }
    }

    public func lastSequence(for clientName: String) -> Int? {
        lock.withLock { records[clientName]?.last }
    }
}
