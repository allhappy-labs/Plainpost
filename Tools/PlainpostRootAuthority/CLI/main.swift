import CryptoKit
import Darwin
import Foundation
import PlainpostAccountProtocol
import PlainpostRootAuthorityCore

private struct PublicArtifactReceipt: Encodable {
    let name: String
    let sha256: String
}

private struct IssuanceReceipt: Encodable {
    let kind = "plainpost-root-authority-issuance.v1"
    let root: RootAuthorityPublicMetadata
    let manifestVersion: String
    let notBefore: String
    let expiresAt: String
    let publicArtifacts: [PublicArtifactReceipt]
    let privateArtifactNames: [String]
}

private struct SessionResigningReceipt: Encodable {
    let kind = "plainpost-root-authority-session-resigning.v1"
    let root: RootAuthorityPublicMetadata
    let publicArtifacts: [PublicArtifactReceipt]
}

private enum CommandError: Error {
    case usage
    case invalidArgument(String)
}

@main
private enum PlainpostRootAuthorityCommand {
    static func main() {
        do {
            try run(Array(CommandLine.arguments.dropFirst()))
        } catch CommandError.usage {
            writeError(usage)
            exit(64)
        } catch {
            writeError("plainpost-root-authority: \(sanitized(error))\n")
            exit(1)
        }
    }

    private static func run(_ arguments: [String]) throws {
        guard let command = arguments.first else { throw CommandError.usage }
        if arguments.count == 1, let keyCommand = RootAuthorityCommandRouting.keyCommand(command) {
            let store = SecureEnclaveRootKey(identity: keyCommand.identity)
            switch keyCommand.operation {
            case .diagnose: try printJSON(store.diagnose())
            case .inspect: try printJSON(store.inspect())
            case .create: try printJSON(store.create())
            case .selfTest: try printJSON(store.selfTest())
            }
            return
        }
        switch command {
        case "issue":
            let options = try parseOptions(
                Array(arguments.dropFirst()),
                allowed: ["private-dir", "public-dir", "key-location", "not-before", "expires-at", "manifest-version"]
            )
            let privateDirectory = try requiredPath("private-dir", options)
            let publicDirectory = try requiredPath("public-dir", options)
            let keyLocation = try requiredPath("key-location", options)
            let notBefore = try required("not-before", options)
            let expiresAt = try required("expires-at", options)
            let versionText = options["manifest-version"] ?? "1"
            guard let version = UInt64(versionText), version > 0 else { throw CommandError.invalidArgument("manifest-version") }
            try validateWindow(notBefore: notBefore, expiresAt: expiresAt)
            let store = SecureEnclaveRootKey(identity: .account)
            let root = try store.inspect()
            let recordedRootData = try Data(contentsOf: keyLocation)
            guard recordedRootData.count <= 4_096,
                  (try? JSONDecoder().decode(RootAuthorityPublicMetadata.self, from: recordedRootData)) == root
            else { throw CommandError.invalidArgument("key-location") }
            let rootPublicKey = try AccountWireCodec.decodeBase64URL(root.publicKey, exactBytes: 65)
            let configuration = RootAuthorityIssuanceConfiguration(
                rootKeyID: RootAuthorityKeyIdentity.account.rootKeyID,
                rootPublicKey: rootPublicKey,
                manifestVersion: version,
                notBefore: notBefore,
                expiresAt: expiresAt,
                bootstrapKeyID: "plainpost-bootstrap-challenge-prod-2026-09",
                paginationKeyID: "plainpost-trust-pagination-prod-2026-09",
                recoveryKeyID: "plainpost-recovery-authorization-prod-2026-09",
                accessKeyID: "plainpost-access-prod-2026-09",
                offlineLeaseKeyID: "plainpost-offline-lease-prod-2026-09"
            )
            let artifacts = try RootAuthorityIssuance.build(
                configuration: configuration,
                leaves: try RootAuthorityIssuance.generateLeaves(),
                sign: { try store.sign($0, reason: "Sign the Plainpost production key manifests") }
            )
            try RootAuthorityArtifactWriter.write(artifacts, privateDirectory: privateDirectory, publicDirectory: publicDirectory)
            let receipt = IssuanceReceipt(
                root: root,
                manifestVersion: versionText,
                notBefore: notBefore,
                expiresAt: expiresAt,
                publicArtifacts: artifacts.publicFiles.keys.sorted().map { name in
                    PublicArtifactReceipt(name: name, sha256: hexDigest(artifacts.publicFiles[name]!))
                },
                privateArtifactNames: artifacts.privateFiles.keys.sorted()
            )
            try printJSON(receipt)
        case "resign-session-manifest":
            let options = try parseOptions(
                Array(arguments.dropFirst()),
                allowed: ["manifest", "account-root", "session-key-location", "public-dir"]
            )
            let manifestLocation = try requiredPath("manifest", options)
            let accountRootLocation = try requiredPath("account-root", options)
            let sessionKeyLocation = try requiredPath("session-key-location", options)
            let publicDirectory = try requiredPath("public-dir", options)
            let sessionStore = SecureEnclaveRootKey(identity: .session)
            let sessionRoot = try sessionStore.inspect()
            let recordedSessionRoot = try read(RootAuthorityPublicMetadata.self, from: sessionKeyLocation, maximumBytes: 4_096)
            guard recordedSessionRoot == sessionRoot else { throw CommandError.invalidArgument("session-key-location") }
            let accountRootPublicKey = try decodeRootPublicKey(at: accountRootLocation)
            let sessionRootPublicKey = try AccountWireCodec.decodeBase64URL(sessionRoot.publicKey, exactBytes: 65)
            let artifacts = try RootAuthoritySessionManifestResigning.build(
                currentManifestData: try readData(from: manifestLocation, maximumBytes: 1_048_576),
                accountRootPublicKey: accountRootPublicKey,
                sessionRootPublicKey: sessionRootPublicKey,
                sign: { try sessionStore.sign($0, reason: "Re-sign the Plainpost production session key manifest") }
            )
            try RootAuthorityArtifactWriter.writePublicOnly(artifacts, directory: publicDirectory)
            try printJSON(SessionResigningReceipt(
                root: sessionRoot,
                publicArtifacts: artifacts.publicFiles.keys.sorted().map { name in
                    PublicArtifactReceipt(name: name, sha256: hexDigest(artifacts.publicFiles[name]!))
                }
            ))
        default:
            throw CommandError.usage
        }
    }

    private static func parseOptions(_ arguments: [String], allowed: Set<String>) throws -> [String: String] {
        guard arguments.count.isMultiple(of: 2) else { throw CommandError.usage }
        var options: [String: String] = [:]
        for index in stride(from: 0, to: arguments.count, by: 2) {
            let flag = arguments[index]
            guard flag.hasPrefix("--"), flag.count > 2, !arguments[index + 1].isEmpty else { throw CommandError.usage }
            let name = String(flag.dropFirst(2))
            guard allowed.contains(name), options[name] == nil else {
                throw CommandError.invalidArgument(name)
            }
            options[name] = arguments[index + 1]
        }
        return options
    }

    private static func required(_ name: String, _ options: [String: String]) throws -> String {
        guard let value = options[name], !value.isEmpty else { throw CommandError.invalidArgument(name) }
        return value
    }

    private static func requiredPath(_ name: String, _ options: [String: String]) throws -> URL {
        let value = try required(name, options)
        guard value.hasPrefix("/") else { throw CommandError.invalidArgument(name) }
        return URL(fileURLWithPath: value)
    }

    private static func validateWindow(notBefore: String, expiresAt: String) throws {
        guard let start = AccountWireCodec.parseTimestamp(notBefore),
              let end = AccountWireCodec.parseTimestamp(expiresAt),
              start < end,
              end.timeIntervalSince(start) <= 400 * 24 * 60 * 60,
              end > Date()
        else { throw CommandError.invalidArgument("manifest validity window") }
    }

    private static func readData(from url: URL, maximumBytes: Int) throws -> Data {
        let data = try Data(contentsOf: url, options: .mappedIfSafe)
        guard data.count <= maximumBytes else { throw CommandError.invalidArgument(url.lastPathComponent) }
        return data
    }

    private static func read<T: Decodable>(_ type: T.Type, from url: URL, maximumBytes: Int) throws -> T {
        try JSONDecoder().decode(type, from: readData(from: url, maximumBytes: maximumBytes))
    }

    private static func decodeRootPublicKey(at url: URL) throws -> Data {
        let data = try readData(from: url, maximumBytes: 256)
        guard let text = String(data: data, encoding: .utf8),
              text.hasSuffix("\n"),
              !text.dropLast().contains("\n")
        else { throw CommandError.invalidArgument("account-root") }
        do {
            return try AccountWireCodec.decodeBase64URL(String(text.dropLast()), exactBytes: 65)
        } catch {
            throw CommandError.invalidArgument("account-root")
        }
    }

    private static func printJSON<T: Encodable>(_ value: T) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        FileHandle.standardOutput.write(try encoder.encode(value) + Data("\n".utf8))
    }

    private static func writeError(_ value: String) {
        FileHandle.standardError.write(Data(value.utf8))
    }

    private static func sanitized(_ error: Error) -> String {
        switch error {
        case CommandError.invalidArgument(let name): return "invalid \(name)"
        case RootKeyStoreError.notFound: return "production root was not found in the dedicated Data Protection Keychain access group"
        case RootKeyStoreError.identityMismatch: return "production root metadata does not match the fixed authority identity"
        case RootKeyStoreError.osStatus(let status, _): return "Keychain operation failed (OSStatus \(status))"
        case RootKeyStoreError.securityFailure(let message): return message
        case RootAuthorityError.artifactAlreadyExists(let path): return "refusing to overwrite existing item at \(path)"
        case RootAuthorityError.fileWriteFailed(let path): return "could not create artifact at \(path)"
        default: return String(describing: error)
        }
    }

    private static func hexDigest(_ data: Data) -> String {
        Data(SHA256.hash(data: data)).map { String(format: "%02x", $0) }.joined()
    }

    private static let usage = """
    Usage:
      plainpost-root-authority diagnose
      plainpost-root-authority inspect
      plainpost-root-authority create
      plainpost-root-authority self-test
      plainpost-root-authority diagnose-session
      plainpost-root-authority inspect-session
      plainpost-root-authority create-session
      plainpost-root-authority self-test-session
      plainpost-root-authority issue --private-dir ABSOLUTE_PATH --public-dir ABSOLUTE_PATH --key-location ABSOLUTE_PATH --not-before YYYY-MM-DDTHH:MM:SSZ --expires-at YYYY-MM-DDTHH:MM:SSZ [--manifest-version 1]
      plainpost-root-authority resign-session-manifest --manifest ABSOLUTE_PATH --account-root ABSOLUTE_PATH --session-key-location ABSOLUTE_PATH --public-dir ABSOLUTE_PATH

    The diagnose command reads the exact production item and prints only fixed
    attribute presence/type/match evidence plus its public-key fingerprint. The
    create command is fixed to the production 2026-09 tag and refuses an
    existing tag. The issue command creates five new leaf keys and refuses to
    overwrite any output file. The resign-session-manifest command accepts only
    the fixed production account and session roots, verifies the old manifest,
    preserves its leaf set, and writes only the two session public artifacts to
    an empty mode-0700 directory. Root signing can require user presence.
    """ + "\n"
}
