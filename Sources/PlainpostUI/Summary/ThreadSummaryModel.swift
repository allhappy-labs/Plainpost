import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// What the line under the subject shows.
public enum ThreadSummaryLine: Equatable, Sendable {
    case loading
    case text(String)
}

/// Settings › AI › "Summary line under the subject". On unless turned off.
enum ThreadSummarySetting {
    static let key = "Plainpost.ai.summaryLine.enabled"

    /// Who reads the mail.
    static func footer(providerID: String, modelID: String, device: String = ThisDevice.name) -> String {
        guard let vendor = AIProviderSelection.remoteVendor(providerID) else { return "Written on this \(device). Your mail doesn't leave it." }
        let model = modelID.trimmingCharacters(in: .whitespacesAndNewlines)
        let provider = model.isEmpty ? vendor.displayName : "\(vendor.displayName) (\(model))"
        return "Each conversation you open is sent to \(provider) for its summary."
    }

    static func isOn(_ defaults: UserDefaults = .standard) -> Bool {
        defaults.object(forKey: key) == nil ? true : defaults.bool(forKey: key)
    }
}

/// The open conversation's one-line summary, in the reader's translation language. Written on the
/// first open, then read from the store until the conversation's messages or that language change. The model's text is kept and shown as returned. A
/// failure hides the line until the next open.
@MainActor
public final class ThreadSummaryModel: ObservableObject {
    public typealias Summarize = @Sendable (ThreadID?, MessageID) async throws -> (text: String, providerID: String, modelID: String)

    @Published public private(set) var line: ThreadSummaryLine?

    private let store: SQLiteMailStore
    private let isEnabled: () -> Bool
    private let callDelay: Duration
    private let summarize: Summarize
    /// The translation language's ID: a summary is kept per language.
    private let languageID: () -> String
    /// Bumped by each load, so a superseded one changes nothing.
    private var loadToken = 0
    private var loadedKey: String?

    public init(
        store: SQLiteMailStore, isEnabled: @escaping () -> Bool, callDelay: Duration = .milliseconds(400),
        languageID: @escaping () -> String = { TranslationLanguageOption.saved().id },
        summarize: @escaping Summarize
    ) {
        self.languageID = languageID
        self.callDelay = callDelay
        self.store = store
        self.isEnabled = isEnabled
        self.summarize = summarize
    }

    /// The caller's task is the request: cancelling it (J/K past the conversation) cancels the
    /// provider call. Run by `.task(id:)` for the conversation's key and message set.
    public func load(accountID: AccountID, threadKey: String, threadID: ThreadID?, latestMessageID: MessageID) async {
        loadToken &+= 1
        let token = loadToken
        // Another conversation doesn't show this one's line, even while its own is read.
        let key = "\(accountID.rawValue)\n\(threadKey)"
        if key != loadedKey {
            loadedKey = key
            line = nil
        }
        guard isEnabled() else {
            line = nil
            return
        }
        let store = store
        let languageID = languageID()
        let (version, cached) = await Task.detached { () -> (String?, String?) in
            guard (try? store.messageIsInTrashOrSpam(latestMessageID)) != true,
                  let messages = try? store.threadVersion(accountID: accountID, threadKey: threadKey) else { return (nil, nil) }
            let version = ThreadSummaryModel.storedVersion(messages: messages, languageID: languageID)
            return (version, try? store.threadSummary(accountID: accountID, threadKey: threadKey, version: version))
        }.value
        guard token == loadToken, !Task.isCancelled else {
            if token == loadToken { line = nil }
            return
        }
        guard let version else {
            line = nil
            return
        }
        if let cached {
            line = .text(cached)
            return
        }
        line = .loading
        // J/K through the list passes conversations: only one that stays gets the provider call.
        try? await Task.sleep(for: callDelay)
        guard token == loadToken else { return }
        guard !Task.isCancelled else {
            line = nil
            return
        }
        let result = try? await summarize(threadID, latestMessageID)
        guard token == loadToken else { return }
        // Structure only: a result with no words isn't a summary. The text itself stays as written.
        guard !Task.isCancelled, let result, !result.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            line = nil
            return
        }
        line = .text(result.text)
        await Task.detached {
            try? store.saveThreadSummary(
                accountID: accountID, threadKey: threadKey, version: version, text: result.text,
                providerID: result.providerID, modelID: result.modelID, now: Date()
            )
        }.value
    }

    /// What a summary is stored under: the conversation's message set (`threadVersion`) and the
    /// language it's written in, so another translation language writes it again.
    nonisolated static func storedVersion(messages: String, languageID: String) -> String {
        "\(messages)|\(languageID)"
    }

    /// No conversation to summarize.
    public func clear() {
        loadToken &+= 1
        loadedKey = nil
        line = nil
    }

    /// Design previews, tests and the seeded app: shows `line` as if a load had.
    func showForPreview(_ line: ThreadSummaryLine?) {
        loadToken &+= 1
        self.line = line
    }

    /// The account owning `latestMessageID`, then `load`. Nothing shows when no one account does.
    public func load(threadKey: String, threadID: ThreadID?, latestMessageID: MessageID) async {
        let store = store
        let accountID = await Task.detached {
            try? store.operationAccountID(forMessageID: latestMessageID, explicitAccountID: nil)
        }.value
        guard let accountID else {
            clear()
            return
        }
        await load(accountID: accountID, threadKey: threadKey, threadID: threadID, latestMessageID: latestMessageID)
    }
}

/// What a summary line is loaded for: another conversation, message set or setting loads again,
/// and the previous request is cancelled.
struct ThreadSummaryLoadKey: Equatable {
    let conversationKey: String?
    let messageIDs: [String]
    let providerID: String
    let settingIsOn: Bool
    /// The translation language the summary is written in.
    let languageID: String
}
