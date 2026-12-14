import CryptoKit
import Foundation
import ParleyCore
import PlainpostAgent

/// One Ask Mail chat as saved: what the user sees, what the model saw, and the IDs it may act on.
struct SavedAgentChat: Codable, Equatable {
    var transcript: ParleyTranscript
    var history: [AgentMessage]
    var knownIDs: Set<String>
    /// The short IDs the history uses for `knownIDs`. Chats saved before aliases have none.
    var aliases = AgentIDAliases()
    /// The last answer's follow-up prompts, shown again when the chat reopens. Chats saved
    /// before follow-ups have none.
    var followUps: [String] = []

    init(transcript: ParleyTranscript, history: [AgentMessage], knownIDs: Set<String>, aliases: AgentIDAliases = AgentIDAliases(),
         followUps: [String] = []) {
        self.transcript = transcript; self.history = history; self.knownIDs = knownIDs; self.aliases = aliases
        self.followUps = followUps
    }

    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        transcript = try container.decode(ParleyTranscript.self, forKey: .transcript)
        history = try container.decode([AgentMessage].self, forKey: .history)
        knownIDs = try container.decode(Set<String>.self, forKey: .knownIDs)
        aliases = try container.decodeIfPresent(AgentIDAliases.self, forKey: .aliases) ?? AgentIDAliases()
        followUps = try container.decodeIfPresent([String].self, forKey: .followUps) ?? []
    }
}

/// Keeps each Ask Mail chat on this device only, one JSON file per scope.
struct AgentChatStore: Sendable {
    let directory: URL

    init(directory: URL) { self.directory = directory }

    /// This device's saved chats, in Application Support. While tests run (XCTest is loaded)
    /// it is a folder in the temporary directory instead, so no test reads or deletes them.
    static var `default`: AgentChatStore {
        if NSClassFromString("XCTestCase") != nil {
            return AgentChatStore(directory: FileManager.default.temporaryDirectory
                .appendingPathComponent("PlainpostTestAskMailChats-\(ProcessInfo.processInfo.processIdentifier)", isDirectory: true))
        }
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        return AgentChatStore(directory: base.appendingPathComponent("Plainpost/AskMailChats", isDirectory: true))
    }

    /// For sessions and chats built without a runtime (previews, snapshots, tests): a
    /// temporary folder, never the device's saved chats. The runtime passes `.default`.
    static var scratch: AgentChatStore {
        AgentChatStore(directory: FileManager.default.temporaryDirectory
            .appendingPathComponent("PlainpostScratchAskMailChats-\(ProcessInfo.processInfo.processIdentifier)", isDirectory: true))
    }

    /// `"global"` for all mail, or a conversation's key hashed so no subject or ID names the file.
    static func key(for conversationKey: String?) -> String {
        guard let conversationKey else { return "global" }
        let digest = SHA256.hash(data: Data(conversationKey.utf8)).map { String(format: "%02x", $0) }.joined()
        return "conversation-\(digest)"
    }

    func load(key: String) -> SavedAgentChat? {
        guard let data = try? Data(contentsOf: url(key)) else { return nil }
        return try? JSONDecoder().decode(SavedAgentChat.self, from: data)
    }

    func save(_ chat: SavedAgentChat, key: String) {
        try? FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        guard let data = try? JSONEncoder().encode(chat) else { return }
        #if os(iOS)
        let options: Data.WritingOptions = [.atomic, .completeFileProtection]
        #else
        let options: Data.WritingOptions = [.atomic]
        #endif
        try? data.write(to: url(key), options: options)
    }

    func delete(key: String) { try? FileManager.default.removeItem(at: url(key)) }
    /// Every saved chat, gone (an account removed, or Start Over).
    func removeAll() { try? FileManager.default.removeItem(at: directory) }

    private func url(_ key: String) -> URL { directory.appendingPathComponent("\(key).json") }
}

extension ParleyTranscript {
    /// A saved transcript as reopened: nothing is still running, no undo can still be used, and
    /// no stopped step reads as a failure.
    func restoredForDisplay() -> ParleyTranscript {
        // An older build saved a stopped step as failed("Stopped"): it reopens as stopped.
        var restored = ParleyTranscript(items: items.map { item in
            if case let .tool(call, .failed("Stopped")) = item { return .tool(call, state: .cancelled(message: "Stopped")) }
            return item
        }, isResponding: isResponding)
        restored.apply(.turnFinished)
        for item in restored.items {
            if case let .undo(undo, .available) = item { restored.apply(.undoResolved(id: undo.id, state: .expired)) }
        }
        return restored
    }
}
