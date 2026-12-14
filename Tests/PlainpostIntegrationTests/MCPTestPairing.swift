import CryptoKit
import Foundation
import XCTest
@testable import PlainpostCLI
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// Pairs the `plainpost` executable's MCP client with a store, as a person does (security review B1): the key
/// `plainpost mcp pair` makes (a Secure Enclave key in `MCPClients/` beside the database) and the grant Settings
/// issues for it, in the store's core file beside the database (`Core/core-mail.sqlite`). The executable's
/// `mcp serve` reads, drafts and asks to send only for a client paired this way. Skips on a Mac without a Secure
/// Enclave, where no client can pair.
enum MCPTestPairing {
    static func pair(
        databaseURL: URL, client: String = "default",
        capabilities: [CoreAPIV1.ActionCapability] = [.read, .draft, .change, .send],
        writer: PlainpostCore? = nil
    ) async throws {
        try XCTSkipUnless(SecureEnclave.isAvailable, "no Secure Enclave on this Mac, so no MCP client can pair")
        let directory = databaseURL.deletingLastPathComponent()
        let key = try SecureEnclaveMCPClientKeyStore(directory: directory.appendingPathComponent("MCPClients", isDirectory: true))
            .makeKey(for: client)
        let issue = CoreAPIV1.IssueAgentGrant(
            idempotencyKey: AgentGrantIdentity.idempotencyKey(agentKey: key.agentKey), label: client, clientName: client,
            agentKey: key.agentKey, capabilities: capabilities, allMailboxes: true,
            expiresAt: Date().timeIntervalSince1970.rounded(.down) + 30 * 86_400, issuedBy: .init(origin: .human, surface: .ui))
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .issueAgentGrant(issue)))
        let core: PlainpostCore
        if let writer {
            core = writer
        } else {
            // The core file the store attaches (an installed app's is `Core/` beside its database; a test store's
            // may be elsewhere), so the executable reads the grant where it reads the mail.
            let store = try SQLiteMailStore(path: databaseURL.path)
            try store.migrate(splitsStore: false)
            let coreFile = store.coreStorePath ?? SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL).path
            core = try PlainpostCore(configuration: .init(
                dataDirectory: URL(fileURLWithPath: coreFile).deletingLastPathComponent(), role: .writer))
        }
        defer { if writer == nil { core.close() } }
        let response = try await core.submitRaw(envelope)
        guard response.ok else { throw Failure(message: "the core didn't issue the grant: \(String(describing: response.error))") }
    }

    struct Failure: Error, CustomStringConvertible {
        let message: String
        var description: String { message }
    }
}
