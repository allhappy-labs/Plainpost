import Darwin
import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC

public struct PlainpostCLI: Sendable {
    private let serviceClient: any PlainpostServiceClientProtocol
    private let stdout: @Sendable (String) -> Void
    private let stderr: @Sendable (String) -> Void
    private let mcpReadLine: @Sendable () -> String?
    private let mailStoreOpener: PlainpostCLIMailStoreOpener
    private let coreChannel: (any PlainpostCoreRequestChannel)?
    /// Nil: the installed store, beside the database the command resolves (`SecureEnclaveMCPClientKeyStore`).
    private let mcpKeys: (any MCPClientKeyStore)?
    /// Nil: the grants the store's core keeps, through the CLI's reader core (`AgentGrants`).
    private let mcpGrants: MCPGrantGate.Source?
    private let now: @Sendable () -> Date

    public init(
        serviceClient: any PlainpostServiceClientProtocol,
        stdout: @escaping @Sendable (String) -> Void,
        stderr: @escaping @Sendable (String) -> Void
    ) {
        self.serviceClient = serviceClient
        self.stdout = stdout
        self.stderr = stderr
        mcpReadLine = {
            readLine(strippingNewline: true)
        }
        mailStoreOpener = .installedService
        coreChannel = serviceClient as? any PlainpostCoreRequestChannel
        mcpKeys = nil
        mcpGrants = nil
        now = { Date() }
    }

    /// Tests: stdin for `mcp serve`, and the store the draft and send-request commands use (a test store with a
    /// writer standing in for the service's writer core). The public init always uses `.installedService`.
    init(
        serviceClient: any PlainpostServiceClientProtocol,
        stdout: @escaping @Sendable (String) -> Void,
        stderr: @escaping @Sendable (String) -> Void,
        mcpReadLine: @escaping @Sendable () -> String?,
        mailStoreOpener: PlainpostCLIMailStoreOpener = .installedService,
        coreChannel: (any PlainpostCoreRequestChannel)? = nil,
        mcpKeys: any MCPClientKeyStore = InMemoryMCPClientKeyStore(),
        mcpGrants: MCPGrantGate.Source? = nil,
        now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.serviceClient = serviceClient
        self.stdout = stdout
        self.stderr = stderr
        self.mcpReadLine = mcpReadLine
        self.mailStoreOpener = mailStoreOpener
        self.coreChannel = coreChannel ?? serviceClient as? any PlainpostCoreRequestChannel
        self.mcpKeys = mcpKeys
        self.mcpGrants = mcpGrants
        self.now = now
    }

    /// Tests: an MCP client paired and approved as `approval` says.
    init(
        serviceClient: any PlainpostServiceClientProtocol,
        stdout: @escaping @Sendable (String) -> Void,
        stderr: @escaping @Sendable (String) -> Void,
        mcpReadLine: @escaping @Sendable () -> String?,
        mailStoreOpener: PlainpostCLIMailStoreOpener = .installedService,
        coreChannel: (any PlainpostCoreRequestChannel)? = nil,
        mcpApproval approval: MCPTestApproval,
        now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.init(serviceClient: serviceClient, stdout: stdout, stderr: stderr, mcpReadLine: mcpReadLine,
                  mailStoreOpener: mailStoreOpener, coreChannel: coreChannel, mcpKeys: approval.keys,
                  mcpGrants: approval.grants, now: now)
    }

    public func run(_ arguments: [String]) async throws -> Int {
        let runner = PlainpostCLIRunner(
            arguments: arguments,
            serviceClient: serviceClient,
            mcpReadLine: mcpReadLine,
            mcpWrite: stdout,
            mailStoreOpener: mailStoreOpener,
            coreChannel: coreChannel,
            mcpKeys: mcpKeys,
            mcpGrants: mcpGrants,
            now: now
        )
        let output = await runner.run()
        if !output.isEmpty {
            stdout(output)
        }
        guard let data = output.data(using: .utf8),
              let object = try? JSONSerialization.jsonObject(with: data)
                as? [String: Any],
              let ok = object["ok"] as? Bool
        else {
            return 0
        }
        return ok ? 0 : 1
    }

    public static func run(arguments: [String]) async -> String {
        let client = PlainpostServiceClient(capability: .cli)
        let cli = PlainpostCLIRunner(
            arguments: arguments,
            serviceClient: client,
            mcpReadLine: {
                readLine(strippingNewline: true)
            },
            mcpWrite: {
                FileHandle.standardOutput.write(Data($0.utf8))
            },
            mailStoreOpener: .installedService,
            coreChannel: client,
            mcpKeys: nil,
            mcpGrants: nil,
            now: { Date() }
        )
        return await cli.run()
    }
}

extension PlainpostCLI {
    /// Installs a core writer for the store beside a database (P4-f2): the `plainpost` executable sets it to one
    /// over the service's core channel, so the CLI's writes into the moved tables (drafts, send requests and their
    /// cancel) run in the service's writer core, as the Mac app's do. The library doesn't link the core's
    /// bridge (A8), so it's a hook. Without it (the library on its own) the draft and send-request commands refuse:
    /// they never write anywhere but the service.
    nonisolated(unsafe) public static var coreWriterInstaller: (@Sendable (_ coreDirectory: URL) -> Void)?

    /// Opens and installs a reader core of the CLI's own on a core directory (P5-S2b): search's, for a store whose
    /// core file has no reader yet (a database the service didn't migrate, such as a test fixture's). The
    /// `plainpost` executable sets it; without it such a store's search is unavailable.
    nonisolated(unsafe) public static var coreReaderInstaller: (@Sendable (_ coreDirectory: URL) -> Void)?
}

/// The store the draft and send-request commands (`draft create/update/delete`, `send request/status/cancel` and
/// their MCP tools) use, given the database path the command resolved (`--db-path`, `PLAINPOST_DATA_DIR`, or the
/// installed app's). Whatever opens it, the CLI uses a store only when Plainpost Service's writer core takes its
/// writes (`SQLiteMailStore.coreMailWriter`); otherwise the command fails with nothing changed. There is no
/// fixture store behind these commands.
struct PlainpostCLIMailStoreOpener: Sendable {
    let open: @Sendable (_ databasePath: String) throws -> SQLiteMailStore

    init(open: @escaping @Sendable (_ databasePath: String) throws -> SQLiteMailStore) {
        self.open = open
    }

    /// The installed app's store (P4-f2): its core file beside it, migrated by the service, with the service's
    /// writer core installed over the CLI's core channel. A database that isn't one (no core file, as under
    /// tests) or a library without the installer can't reach the service.
    static let installedService = PlainpostCLIMailStoreOpener { databasePath in
        guard try PlainpostCLIRunner.waitForServiceMigrationIfInstalled(databasePath: databasePath),
              PlainpostCLI.coreWriterInstaller != nil
        else {
            throw PlainpostCLIServiceRouteError.serviceUnreachable
        }
        PlainpostCLIRunner.installServiceCoreWriter(databasePath: databasePath)
        return try PlainpostCLIRunner.openStore(databasePath: databasePath, splitsStore: false)
    }
}

/// Why a draft or send-request command couldn't reach Plainpost Service: it changed nothing.
enum PlainpostCLIServiceRouteError: Error, Equatable {
    case serviceUnreachable
}

/// A draft or send-request failure with its own code (`SEND_NOT_CANCELLED`, `DRAFT_NOT_FOUND`, …).
private struct PlainpostCLIServiceMailError: Error {
    let code: String
    let message: String
}

/// MCP tool arguments that can't make a request (JSON-RPC -32602), with what's missing.
private struct MCPArgumentError: Error {
    let message: String
}

private struct PlainpostCLIRunner {
    let arguments: [String]
    let serviceClient: any PlainpostServiceClientProtocol
    let mcpReadLine: @Sendable () -> String?
    let mcpWrite: @Sendable (String) -> Void
    let mailStoreOpener: PlainpostCLIMailStoreOpener
    let coreChannel: (any PlainpostCoreRequestChannel)?
    let mcpKeys: (any MCPClientKeyStore)?
    let mcpGrants: MCPGrantGate.Source?
    let now: @Sendable () -> Date

    func run() async -> String {
        do {
            if arguments.contains("--version") {
                return "\(PlainpostVersion.current.name) 0.0.0\n"
            }
            if isForbiddenCommand {
                return error("PERMISSION_DENIED", "This command is not available. Sending requires local user approval.")
            }

            switch commandKey {
            case ["vault", "status"]:
                return await vaultStatus()
            case ["vault", "unlock"]:
                return await vaultUnlock()
            case ["vault", "lock"]:
                return await vaultLock()
            case ["account", "list"]:
                return mailRead { ["accounts": $0.accounts()] }
            case ["account", "test"]:
                return await accountTest()
            case ["account", "add"]:
                return await accountAdd()
            case ["account", "sync"]:
                return await accountSync()
            case ["mailbox", "list"]:
                return mailRead { ["mailboxes": try $0.mailboxes(accountID: value(after: "--account"))] }
            case ["mail", "search"]:
                return try await mailSearch()
            case ["mail", "read"]:
                return mailReadMessage()
            case ["mail", "thread"]:
                return mailThread()
            case ["mail", "mark-read"]:
                return await mailAction(action: "mark_read", seen: true, archived: false, deleted: false)
            case ["mail", "mark-unread"]:
                return await mailAction(action: "mark_unread", seen: false, archived: false, deleted: false)
            case ["mail", "archive"]:
                return await mailAction(action: "archive", seen: nil, archived: true, deleted: false)
            case ["mail", "delete"]:
                return await mailAction(action: "delete", seen: nil, archived: false, deleted: true)
            case ["smart-inbox", "show"]:
                return smartInbox()
            case ["smart-inbox", "batch"]:
                return await smartInboxBatch()
            case ["smart-inbox", "recategorize"]:
                return smartInboxRecategorize()
            case ["label", "list"]:
                return mailRead { ["labels": try $0.labels(accountID: value(after: "--account"))] }
            case ["label", "add"]:
                return await labelAdd()
            case ["label", "remove"]:
                return await labelRemove()
            case ["draft", "create"]:
                return draftCreate()
            case ["draft", "update"]:
                return draftUpdate()
            case ["draft", "delete"]:
                return draftDelete()
            case ["draft", "sync"]:
                return await draftSync()
            case ["send", "request"]:
                if arguments.contains("--help") || arguments.contains("-h") {
                    return sendRequestHelp
                }
                return sendRequest()
            case ["send", "status"]:
                return sendStatus()
            case ["send", "cancel"]:
                return sendCancel()
            case ["service", "launch-agent"]:
                return try serviceLaunchAgent()
            case ["mcp", "serve"]:
                return await mcpServe()
            case ["mcp", "pair"]:
                return mcpPair()
            default:
                return error("VALIDATION_FAILED", "Unsupported command.")
            }
        } catch let mailError as PlainpostError {
            return error(mailError.code, mailError.message)
        } catch {
            return self.error("VALIDATION_FAILED", "\(error)")
        }
    }

    private var commandKey: [String] {
        Array(arguments.filter { !$0.hasPrefix("--") && !$0.hasPrefix("-") }.prefix(2))
    }

    private var isForbiddenCommand: Bool {
        arguments.starts(with: ["send", "now"])
            || arguments.contains("--yes")
            || arguments.starts(with: ["approval", "approve"])
            || arguments.starts(with: ["approve", "send"])
    }

    private func vaultStatus() async -> String {
        do {
            let status = try await serviceClient.status()
            return success([
                "availability": vaultAvailabilityJSON(status.availability),
                "matching_key_item_count": status.matchingKeyItemCount,
            ])
        } catch {
            return serviceError(error)
        }
    }

    private func vaultUnlock() async -> String {
        do {
            try await serviceClient.unlock(
                reason: "Unlock Plainpost for this service session"
            )
            return success(["availability": "unlocked"])
        } catch {
            return serviceError(error)
        }
    }

    private func vaultLock() async -> String {
        do {
            try await serviceClient.lock()
            return success(["availability": "locked"])
        } catch {
            return serviceError(error)
        }
    }

    private func accountTest() async -> String {
        guard
            let imapHost = value(after: "--imap-host"),
            let imapPort = UInt16(value(after: "--imap-port") ?? ""),
            let smtpHost = value(after: "--smtp-host"),
            let smtpPort = Int(value(after: "--smtp-port") ?? ""),
            let username = value(after: "--username"),
            let imapPassword =
                value(after: "--imap-password")
                    ?? value(after: "--password"),
            let smtpPassword =
                value(after: "--smtp-password")
                    ?? value(after: "--password")
        else {
            return error("VALIDATION_FAILED", "Missing account test connection arguments.")
        }

        do {
            let operation = PlainpostForegroundOperation.accountTest(
                PlainpostAccountSetupPayload(
                    displayName: value(after: "--display-name") ?? username,
                    email: value(after: "--email") ?? username,
                    imapHost: imapHost,
                    imapPort: imapPort,
                    smtpHost: smtpHost,
                    smtpPort: smtpPort,
                    username: username,
                    sentMailbox: value(after: "--sent-mailbox") ?? "Sent",
                    imapPassword: imapPassword,
                    smtpPassword: smtpPassword
                )
            )
            guard case .accountTest(let result) =
                try await serviceClient.perform(operation)
            else {
                return error(
                    "SERVICE_UNAVAILABLE",
                    "PlainpostService returned an unexpected account test result."
                )
            }
            return success([
                "service": "PlainpostService",
                "action": "account_test",
                "imap": result.isIMAPVerified,
                "smtp": result.isSMTPVerified,
            ])
        } catch {
            return serviceError(error)
        }
    }

    private func accountAdd() async -> String {
        guard
            let displayName = value(after: "--display-name"),
            let email = value(after: "--email"),
            let imapHost = value(after: "--imap-host"),
            let imapPort = UInt16(value(after: "--imap-port") ?? ""),
            let smtpHost = value(after: "--smtp-host"),
            let smtpPort = Int(value(after: "--smtp-port") ?? ""),
            let username = value(after: "--username"),
            let imapPassword =
                value(after: "--imap-password")
                    ?? value(after: "--password"),
            let smtpPassword =
                value(after: "--smtp-password")
                    ?? value(after: "--password")
        else {
            return error("VALIDATION_FAILED", "Missing account add arguments.")
        }

        do {
            guard case .accountAdd(let result) =
                try await serviceClient.perform(
                    .accountAdd(
                        PlainpostAccountSetupPayload(
                            displayName: displayName,
                            email: email,
                            imapHost: imapHost,
                            imapPort: imapPort,
                            smtpHost: smtpHost,
                            smtpPort: smtpPort,
                            username: username,
                            sentMailbox:
                                value(after: "--sent-mailbox") ?? "Sent",
                            imapPassword: imapPassword,
                            smtpPassword: smtpPassword
                        )
                    )
                )
            else {
                return error(
                    "SERVICE_UNAVAILABLE",
                    "PlainpostService returned an unexpected account add result."
                )
            }
            return success([
                "service": "PlainpostService",
                "action": "account_add",
                "account_id": result.accountID,
                "email": result.email,
                "imap_verified": result.isIMAPVerified,
                "smtp_verified": result.isSMTPVerified,
                "synced_message_count": result.syncedMessageCount,
            ])
        } catch {
            return serviceError(error)
        }
    }

    private func accountSync() async -> String {
        guard let account = positional(after: ["account", "sync"]) else {
            return error("VALIDATION_FAILED", "Missing account sync account.")
        }

        do {
            let result = try await serviceClient.perform(
                .inboxSync(
                    PlainpostInboxSyncInput(
                        accountID: AccountID(account),
                        trigger: .manual
                    )
                )
            )
            guard case .inboxSync(let sync) = result else {
                return error(
                    "SERVICE_UNAVAILABLE",
                    "PlainpostService returned an unexpected account sync result."
                )
            }
            return success([
                "service": "PlainpostService",
                "action": "sync_inbox",
                "account": sync.accountID.rawValue,
                "synced_message_count": sync.syncedMessageCount,
                "newly_discovered_message_count":
                    sync.newlyDiscoveredMessageCount,
                "message_ids":
                    sync.newMessageIDs.map(\.rawValue),
                "mailboxes": sync.mailboxes.map {
                    ["path": $0.path]
                },
                "messages": sync.messages.map {
                    [
                        "message_id": $0.messageID.rawValue,
                        "subject": $0.subject,
                        "preview": $0.preview,
                        "path": $0.path,
                    ]
                },
                "job_id": sync.jobID,
            ])
        } catch {
            return serviceError(error)
        }
    }

    private func mailSearch() async throws -> String {
        if arguments.contains("--help") || arguments.contains("-h") {
            return mailSearchHelp
        }

        let options = try mailSearchOptions()
        let request = MailSearchRequest(
            query: options.query,
            scope: MailSearchSelectionScope(
                accountIDs: options.accountIDs,
                mailboxIDs: options.mailboxIDs
            ),
            mode: options.mode,
            limit: options.limit,
            cursor: options.cursor
        )
        do {
            try request.validate()
        } catch MailSearchError.invalidQuery(let reason, _) {
            throw PlainpostError.validationFailed(reason)
        } catch {
            throw PlainpostError.validationFailed(
                "Mail search accepts at most \(MailSearchScopeContract.maximumAccountCount) unique account IDs and \(MailSearchScopeContract.maximumMailboxCount) unique mailbox IDs; each ID is limited to \(MailSearchScopeContract.maximumIdentifierUTF8Length) UTF-8 bytes."
            )
        }
        do {
            let response = try await localMailSearch(request)
            let data = try MailSearchJSON.encoder().encode(response)
            guard
                let payload = try JSONSerialization.jsonObject(with: data)
                    as? [String: Any]
            else {
                throw MailSearchError.unavailable
            }
            if options.json {
                return success(payload)
            }
            return humanMailSearchOutput(response)
        } catch let searchError as MailSearchError {
            return mailSearchError(searchError)
        } catch {
            return self.error("SEARCH_UNAVAILABLE", "Mail search is unavailable.")
        }
    }

    /// Searches through the core (phase 5, P5-S2b): the reader core of the store's core file (the CLI's own,
    /// installed before an installed store opens; P5-r0b) runs the engine, signs the cursor with the file's key
    /// and parses the query with the CLI's clock and zone. A database without a core file has no reader: search is
    /// unavailable.
    private func localMailSearch(
        _ request: MailSearchRequest
    ) async throws -> MailSearchResponse {
        let (sqliteStore, _) = try sqliteStoreForSearch()
        if sqliteStore.coreMailReader == nil, let coreStorePath = sqliteStore.coreStorePath {
            PlainpostCLI.coreReaderInstaller?(URL(fileURLWithPath: coreStorePath).deletingLastPathComponent())
        }
        return try await CoreMailSearchService(store: sqliteStore).search(request)
    }

    private func mailSearchOptions() throws -> MailSearchCLIOptions {
        guard arguments.count > 2 else {
            throw PlainpostError.validationFailed("Mail search requires one positional QUERY.")
        }
        let query = arguments[2].trimmingCharacters(in: .whitespacesAndNewlines)
        guard !arguments[2].hasPrefix("--") else {
            throw PlainpostError.validationFailed("Mail search requires one positional QUERY immediately after 'mail search'.")
        }

        var accountIDs: [AccountID] = []
        var mailboxIDs: [MailboxID] = []
        var mode = MailSearchMode.conversations
        var limit = MailSearchRequest.defaultLimit
        var cursor: MailSearchCursor?
        var json = false
        var seenMode = false
        var seenLimit = false
        var seenCursor = false
        var seenJSON = false
        var index = 3

        while index < arguments.count {
            let argument = arguments[index]
            switch argument {
            case "--account", "--mailbox", "--mode", "--limit", "--cursor":
                let valueIndex = index + 1
                guard valueIndex < arguments.count,
                      !arguments[valueIndex].hasPrefix("--"),
                      !arguments[valueIndex].isEmpty
                else {
                    throw PlainpostError.validationFailed("Mail search option \(argument) requires a value.")
                }
                let optionValue = arguments[valueIndex]
                switch argument {
                case "--account":
                    accountIDs.append(AccountID(optionValue))
                case "--mailbox":
                    mailboxIDs.append(MailboxID(optionValue))
                case "--mode":
                    guard !seenMode, let parsedMode = MailSearchMode(rawValue: optionValue) else {
                        throw PlainpostError.validationFailed("Mail search mode must be conversations or messages.")
                    }
                    seenMode = true
                    mode = parsedMode
                case "--limit":
                    guard !seenLimit,
                          let parsedLimit = Int(optionValue),
                          (1...MailSearchRequest.maximumLimit).contains(parsedLimit)
                    else {
                        throw PlainpostError.validationFailed("Mail search limit must be an integer from 1 through 100.")
                    }
                    seenLimit = true
                    limit = parsedLimit
                case "--cursor":
                    guard !seenCursor else {
                        throw PlainpostError.validationFailed("Mail search accepts only one cursor.")
                    }
                    seenCursor = true
                    cursor = MailSearchCursor(rawValue: optionValue)
                default:
                    break
                }
                index += 2
            case "--json":
                guard !seenJSON else {
                    throw PlainpostError.validationFailed("Mail search accepts --json only once.")
                }
                seenJSON = true
                json = true
                index += 1
            default:
                throw PlainpostError.validationFailed("Unknown mail search argument: \(argument).")
            }
        }

        return MailSearchCLIOptions(
            query: query,
            accountIDs: accountIDs,
            mailboxIDs: mailboxIDs,
            mode: mode,
            limit: limit,
            cursor: cursor,
            json: json
        )
    }

    private func humanMailSearchOutput(_ response: MailSearchResponse) -> String {
        var lines = ["Mode: \(response.mode.rawValue.capitalized)"]
        for (offset, hit) in response.hits.enumerated() {
            switch hit {
            case .conversation(let conversation):
                let count = "\(conversation.matchingMessageCount)/\(conversation.totalMessageCount) matching messages"
                let content = [
                    humanSearchText(conversation.subject, fallback: "(no subject)"),
                    humanSearchText(conversation.participants.joined(separator: ", "), fallback: "unknown participants"),
                    humanSearchText(conversation.snippet.text, fallback: "no preview"),
                ].joined(separator: " — ")
                let availableContentLength = max(1, 240 - count.count - 8)
                lines.append(
                    "\(offset + 1). \(boundedHumanSearchText(content, maximum: availableContentLength)) — \(count)"
                )
            case .message(let message):
                let sender = message.senderDisplayName.map { "\($0) <\(message.sender.rawValue)>" }
                    ?? message.sender.rawValue
                let content = [
                    humanSearchText(message.subject, fallback: "(no subject)"),
                    humanSearchText(sender, fallback: "unknown sender"),
                    humanSearchText(message.snippet.text, fallback: "no preview"),
                ].joined(separator: " — ")
                let prefix = "\(offset + 1). "
                lines.append(
                    prefix + boundedHumanSearchText(content, maximum: 240 - prefix.count)
                )
            }
        }
        if let nextCursor = response.nextCursor {
            lines.append("Next cursor: \(nextCursor.rawValue)")
        }
        return lines.joined(separator: "\n") + "\n"
    }

    private func humanSearchText(_ value: String, fallback: String) -> String {
        let withoutControls = value.unicodeScalars.filter {
            !CharacterSet.controlCharacters.contains($0)
        }
        let normalized = String(String.UnicodeScalarView(withoutControls))
            .components(separatedBy: .whitespacesAndNewlines)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        return normalized.isEmpty ? fallback : normalized
    }

    private func boundedHumanSearchText(_ value: String, maximum: Int) -> String {
        guard value.count > maximum else { return value }
        return String(value.prefix(maximum - 1)) + "…"
    }

    private func mailReadMessage() -> String {
        guard let messageID = positional(after: ["mail", "read"]) else {
            return error("MESSAGE_NOT_FOUND", "Message not found.")
        }
        return mailRead { ["message": try $0.message(id: messageID, include: value(after: "--include"), actor: cliActor)] }
    }

    private func mailThread() -> String {
        guard let threadID = positional(after: ["mail", "thread"]) else {
            return error("THREAD_NOT_FOUND", "Thread not found.")
        }
        return mailRead { ["thread": try $0.thread(id: threadID)] }
    }

    // MARK: Reads, through the CLI's reader core (P5-cli)

    /// The installed app's store for the read commands and their MCP tools: the database the command resolved
    /// (`--db-path`, `PLAINPOST_DATA_DIR`, or the installed app's), with its core file beside it
    /// (`Core/core-mail.sqlite`) and the CLI's reader core on that (installed by the `plainpost` executable's hook).
    /// No database, no core file or no reader: the read refuses (`MAIL_UNAVAILABLE`) before anything is opened or
    /// created, and nothing is read from anywhere else.
    private func mailReadStore() throws -> SQLiteMailStore {
        let databasePath = serviceDatabasePath()
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath))
        guard FileManager.default.fileExists(atPath: databasePath), FileManager.default.fileExists(atPath: coreFile.path) else {
            throw CLIMailReadError.unavailable
        }
        let migratedByService = try Self.waitForServiceMigrationIfInstalled(databasePath: databasePath)
        if migratedByService { Self.installServiceCoreWriter(databasePath: databasePath) }
        // The CLI never migrates the moved tables or splits a store: the service does (P4-f2).
        let store = try Self.openStore(databasePath: databasePath, splitsStore: false)
        guard let coreStorePath = store.coreStorePath else { throw CLIMailReadError.unavailable }
        if store.coreMailReader == nil {
            PlainpostCLI.coreReaderInstaller?(URL(fileURLWithPath: coreStorePath).deletingLastPathComponent())
        }
        guard store.coreMailReader != nil else { throw CLIMailReadError.unavailable }
        return store
    }

    private func mailRead(_ read: (CLIMailReads) throws -> [String: Any]) -> String {
        do {
            return success(try read(CLIMailReads(store: try mailReadStore())))
        } catch {
            if let readError = CLIMailReadError.from(error) {
                return self.error(readError.code, readError.message)
            }
            if let mailError = error as? PlainpostError {
                return self.error(mailError.code, mailError.message)
            }
            return self.error("VALIDATION_FAILED", "\(error)")
        }
    }

    /// `mail mark-read | mark-unread | archive | delete MESSAGE_ID`: one `PerformAction` as the person at the terminal
    /// (agent-actions slice 8; `CLIPersonActions`). `--source-mailbox` names the copy to act on for a Done or a
    /// delete (the action's `shownIn`).
    private func mailAction(
        action: String,
        seen: Bool?,
        archived: Bool,
        deleted: Bool
    ) async -> String {
        guard let messageID = positional(after: ["mail", action.replacingOccurrences(of: "_", with: "-")]),
              !messageID.isEmpty
        else {
            return error("MESSAGE_NOT_FOUND", "Message not found.")
        }
        // The CLI never erases: a delete moves to Trash, and erasing is the app's alone (issue #19). The contract
        // has no erase, and Plainpost Service refuses a permanent delete from the CLI too.
        if action == "delete", arguments.contains("--permanent") {
            return error("PERMISSION_DENIED", TrashDelete.agentEraseRefusedMessage)
        }
        if let retired = Self.retiredMailActionOption(in: arguments) {
            return error("VALIDATION_FAILED", retired)
        }
        let ids = [messageID]
        let shownIn = archived || deleted ? value(after: "--source-mailbox") : nil
        let contract: MailActionsV1.Action
        switch action {
        case "mark_read": contract = .mailMarkRead(.init(messageIDs: ids))
        case "mark_unread": contract = .mailMarkUnread(.init(messageIDs: ids))
        case "archive": contract = .mailArchive(.init(messageIDs: ids, shownIn: shownIn))
        case "delete": contract = .mailTrash(.init(messageIDs: ids, shownIn: shownIn))
        default: return error("VALIDATION_FAILED", "Unsupported mail action.")
        }
        return await personAction(contract) { result in
            var payload: [String: Any] = [
                "service": "PlainpostService",
                "message_id": messageID,
                "action": action,
                "status": result.status.rawValue,
                "deleted": false,
            ]
            if let seen { payload["seen"] = seen }
            if let mailboxPath = result.targets.first(where: { $0.id == messageID })?.mailboxPath {
                payload["mailbox"] = mailboxPath
            }
            if archived { payload["archived"] = true }
            if deleted {
                // A delete from the CLI only ever moves to Trash; a queued one leaves when the server is reached.
                payload["outcome"] = DeleteOutcome.movedToTrash.rawValue
                payload["result"] = result.status == .queued
                    ? "Queued: moves to Trash once Plainpost reaches the server."
                    : DeleteOutcome.movedToTrash.summary
            }
            return payload
        }
    }

    /// The options the typed service operations took that the action contract doesn't (agent-actions slice 8): Done
    /// moves to the account's archive mailbox, and the copy to act on is named by its mailbox alone.
    static func retiredMailActionOption(in arguments: [String]) -> String? {
        if arguments.contains("--archive-mailbox") {
            return "--archive-mailbox is no longer taken: Done moves messages to the account's archive mailbox, set in Plainpost. Nothing was changed."
        }
        if arguments.contains("--source-uid") {
            return "--source-uid is no longer taken: name the copy with --source-mailbox. Nothing was changed."
        }
        return nil
    }

    /// One person's action through the service's core (`CLIPersonActions`): the payload `describe` makes from a result
    /// that changed something, else the error.
    private func personAction(
        _ action: MailActionsV1.Action, describe: (CoreAPIV1.ActionResult) -> [String: Any]
    ) async -> String {
        switch await CLIPersonActions(channel: coreChannel).perform(action) {
        case .result(let result):
            if let refusal = CLIPersonActions.refusal(of: result) {
                return error(refusal.code, refusal.message)
            }
            var payload = describe(result)
            if result.status == .partial { payload["targets"] = CLIPersonActions.targets(result) }
            return success(payload)
        case .refused(let code, let message):
            return error(code, message)
        case .channel(let channelError):
            return serviceError(channelError)
        }
    }

    private func smartInbox() -> String {
        let limit = value(after: "--limit")
        if let limit, Int(limit) == nil {
            return error(CLIMailReadError.invalidLimit.code, CLIMailReadError.invalidLimit.message)
        }
        return mailRead { try $0.smartInbox(category: value(after: "--category"), limit: limit.flatMap { Int($0) }) }
    }

    /// `smart-inbox batch CATEGORY --action archive-read --account ACCOUNT_ID`: the account's Smart Inbox messages in
    /// the category, marked read and marked Done, as the person at the terminal (agent-actions slice 8;
    /// `CLISmartInboxBatch`). The selection is read from the installed store (the CLI's reader core); the core decides
    /// and routes each change.
    private func smartInboxBatch() async -> String {
        guard let rawCategory = positional(after: ["smart-inbox", "batch"]) else {
            return error("VALIDATION_FAILED", "Missing Smart Inbox category.")
        }
        guard let category = SmartInboxBatchCategory(argument: rawCategory) else {
            return error("VALIDATION_FAILED", "Unsupported Smart Inbox category.")
        }
        guard let action = SmartInboxBatchAction(argument: value(after: "--action") ?? "") else {
            return error("VALIDATION_FAILED", "Unsupported Smart Inbox batch action.")
        }
        // A batch acts on one account's mail.
        guard let accountID = value(after: "--account") else {
            return error("VALIDATION_FAILED", Self.smartInboxBatchNeedsAccount)
        }
        if let retired = Self.retiredMailActionOption(in: arguments) {
            return error("VALIDATION_FAILED", retired)
        }
        let listed: [MailboxListMessage]
        do {
            listed = try mailReadStore().smartInboxListMessages()
        } catch {
            if let readError = CLIMailReadError.from(error) { return self.error(readError.code, readError.message) }
            return self.error("SERVICE_UNAVAILABLE", PlainpostCLIRunnerMessages.serviceUnreachable)
        }
        let batch = CLISmartInboxBatch(
            matching: CLISmartInboxBatch.selection(listed, accountID: AccountID(accountID), category: category))
        guard batch.matching.count <= CLISmartInboxBatch.maximum else {
            return error("VALIDATION_FAILED", "More than \(CLISmartInboxBatch.maximum) messages match: make this change in Plainpost. Nothing was changed.")
        }
        switch await batch.run(CLIPersonActions(channel: coreChannel)) {
        case .done(let affected, let unprocessed):
            return success(CLISmartInboxBatch.json(
                category: category.rawValue, action: action.rawValue, affected: affected, unprocessed: unprocessed))
        case .refused(let code, let message):
            return error(code, message)
        case .channel(let channelError):
            return serviceError(channelError)
        }
    }

    static let smartInboxBatchNeedsAccount =
        "Smart Inbox batches run in Plainpost Service on one account's mail: pass --account ACCOUNT_ID. Nothing was changed."

    private func smartInboxRecategorize() -> String {
        guard let messageID = positional(after: ["smart-inbox", "recategorize"]),
              let categoryValue = value(after: "--category"),
              let category = SmartCategory(rawValue: categoryValue)
        else {
            return error("VALIDATION_FAILED", "Missing message id or category.")
        }

        guard cliActor.permissions.recategorize else {
            return error("PERMISSION_DENIED", "Actor is not allowed to recategorize messages.")
        }
        // The only store here is the in-memory fixture: success would persist nothing.
        _ = (messageID, category)
        return error("UNSUPPORTED", "Smart Inbox categories can't be changed from the command line yet: change them in Plainpost.")
    }

    private func labelAdd() async -> String {
        guard let messageID = positional(after: ["label", "add"]),
              arguments.count > 3
        else {
            return error("VALIDATION_FAILED", "Missing message id or label id.")
        }

        return await mutateLabel(messageID: messageID, labelID: arguments[3], selected: true)
    }

    private func labelRemove() async -> String {
        guard let messageID = positional(after: ["label", "remove"]),
              arguments.count > 3
        else {
            return error("VALIDATION_FAILED", "Missing message id or label id.")
        }

        return await mutateLabel(messageID: messageID, labelID: arguments[3], selected: false)
    }

    /// `label add | remove MESSAGE_ID LABEL_ID`: one `mail.label_add`/`mail.label_remove` as the person at the
    /// terminal (agent-actions slice 8; `CLIPersonActions`).
    private func mutateLabel(messageID: String, labelID: String, selected: Bool) async -> String {
        let action: MailActionsV1.Action = selected
            ? .mailLabelAdd(.init(messageIDs: [messageID], labelID: labelID))
            : .mailLabelRemove(.init(messageIDs: [messageID], labelID: labelID))
        return await personAction(action) { result in
            [
                "service": "PlainpostService",
                "message_id": messageID,
                "label_id": labelID,
                "action": selected ? "add_label" : "remove_label",
                "status": result.status.rawValue,
            ]
        }
    }

    // MARK: Drafts and send requests, through Plainpost Service

    /// `draft create --account ACCOUNT_ID --to … --subject … --body-file …`: saved by the service's writer core.
    private func draftCreate() -> String {
        guard let to = value(after: "--to"),
              let subject = value(after: "--subject"),
              let bodyFile = value(after: "--body-file")
        else {
            return error("VALIDATION_FAILED", "Missing draft fields.")
        }
        guard cliActor.permissions.createDrafts else {
            return error("PERMISSION_DENIED", "Actor is not allowed to create drafts.")
        }
        guard let accountID = value(after: "--account") else {
            return error("VALIDATION_FAILED", Self.draftNeedsAccount)
        }
        let body: String
        do {
            body = try String(contentsOfFile: bodyFile, encoding: .utf8)
        } catch {
            return self.error("VALIDATION_FAILED", "The body file can't be read.")
        }
        do {
            let created = try serviceCreateDraft(
                accountID: accountID, from: value(after: "--from"), to: recipients(to), subject: subject, body: body,
                idPrefix: Self.cliDraftPrefix, createdBy: Self.cliDraftCreator, actor: cliActor
            )
            return success(serviceDraftJSON(created, action: "draft_create"))
        } catch {
            return serviceMailError(error)
        }
    }

    /// `draft update DRAFT_ID [--subject …] [--body …]`: a draft this CLI created, saved over its current hash.
    private func draftUpdate() -> String {
        guard let draftID = positional(after: ["draft", "update"]) else {
            return error("DRAFT_NOT_FOUND", "Draft not found.")
        }
        let patch = DraftPatch(subject: value(after: "--subject"), bodyPlain: value(after: "--body"))
        guard patch.subject != nil || patch.bodyPlain != nil else {
            return error("VALIDATION_FAILED", "Pass --subject or --body to change.")
        }
        do {
            let updated = try serviceUpdateDraft(
                id: draftID, patch: patch, idPrefix: Self.cliDraftPrefix, creatorID: Self.cliDraftCreator, actor: cliActor
            )
            return success(serviceDraftJSON(updated, action: "draft_update"))
        } catch {
            return serviceMailError(error)
        }
    }

    /// `draft delete DRAFT_ID`: a draft this CLI created.
    private func draftDelete() -> String {
        guard let draftID = positional(after: ["draft", "delete"]) else {
            return error("DRAFT_NOT_FOUND", "Draft not found.")
        }
        do {
            try serviceDeleteDraft(id: draftID, idPrefix: Self.cliDraftPrefix, creatorID: Self.cliDraftCreator, actor: cliActor)
            return success([
                "service": "PlainpostService",
                "action": "draft_delete",
                "draft_id": draftID,
                "status": "deleted",
            ])
        } catch {
            return serviceMailError(error)
        }
    }

    private func draftSync() async -> String {
        guard
            arguments.contains("--to-server"),
            let draftID = positional(after: ["draft", "sync"])
        else {
            return error("VALIDATION_FAILED", "Missing draft sync arguments.")
        }

        do {
            let mailbox = value(after: "--drafts-mailbox") ?? "Drafts"
            let result = try await serviceClient.syncDraftToServer(
                draftID: draftID,
                mailbox: mailbox
            )
            var payload: [String: Any] = [
                "service": "PlainpostService",
                "action": "draft_sync",
                "draft_id": result.draftID,
                "mailbox": result.mailbox,
                "server_draft_mailbox_id": result.mailbox,
                "synced_to_server": true,
            ]
            payload["server_draft_uid"] =
                result.serverDraftUID ?? NSNull()
            return success(payload)
        } catch {
            return serviceError(error)
        }
    }

    private func sendRequest() -> String {
        let agent = value(after: "--agent") ?? "cli"
        let actor = Actor(
            id: agent,
            kind: .cli,
            displayName: agent,
            permissions: Self.personPermissions
        )
        guard actor.permissions.requestSend else {
            return error("PERMISSION_DENIED", "Actor is not allowed to request sends.")
        }
        let reason = value(after: "--reason")
        if let draftID = value(after: "--draft") {
            do {
                let request = try serviceRequestSend(draftID: draftID, actor: actor, reason: reason)
                return success(serviceSendRequestJSON(request, action: "send_request"))
            } catch {
                return serviceMailError(error)
            }
        }

        guard
            let account = value(after: "--account"),
            let to = value(after: "--to"),
            let subject = value(after: "--subject"),
            let bodyFile = value(after: "--body-file")
        else {
            return error("DRAFT_NOT_FOUND", "Draft not found.")
        }
        let body: String
        do {
            body = try String(contentsOfFile: bodyFile, encoding: .utf8)
        } catch {
            return self.error("VALIDATION_FAILED", "The body file can't be read.")
        }
        do {
            let request = try serviceDraftAndRequestSend(
                accountID: account, from: value(after: "--from"), to: recipients(to), subject: subject, body: body,
                idPrefix: "drf_", createdBy: agent, actor: actor, reason: reason
            )
            return success(serviceSendRequestJSON(request, action: "send_request"))
        } catch {
            return serviceMailError(error)
        }
    }

    private func sendStatus() -> String {
        guard let requestID = positional(after: ["send", "status"]) else {
            return error("VALIDATION_FAILED", "Missing request id.")
        }
        do {
            return success(sendRequestJSON(try serviceSendStatus(requestID: requestID)))
        } catch {
            return serviceMailError(error, changing: false)
        }
    }

    /// Says cancelled only once the service's state reads cancelled: a send already under way isn't.
    private func sendCancel() -> String {
        guard let requestID = positional(after: ["send", "cancel"]) else {
            return error("VALIDATION_FAILED", "Missing request id.")
        }
        do {
            let request = try serviceCancelSendRequest(requestID: requestID, actor: cliActor)
            return success(serviceSendRequestJSON(request, action: "send_cancel"))
        } catch {
            return serviceMailError(error)
        }
    }

    static let cliDraftPrefix = "drf_cli_"
    /// Who a `draft create` draft says made it; `draft update` and `draft delete` act only on those.
    static let cliDraftCreator = "cli"
    static let mcpDraftPrefix = "drf_mcp_"
    static let draftNeedsAccount =
        "Missing --account ACCOUNT_ID: a draft is saved to one of your accounts in Plainpost."
    static let serviceUnreachableMessage =
        "Plainpost Service isn't reachable, so nothing was changed. Open Plainpost and try again."
    static let serviceUnreachableReadMessage =
        "Plainpost Service isn't reachable. Open Plainpost and try again."

    /// The installed app's database (or `--db-path`, or `PLAINPOST_DATA_DIR`'s): the one Plainpost Service writes.
    private func serviceDatabasePath() -> String {
        if let explicitPath = value(after: "--db-path") {
            return explicitPath
        }
        if let dataDirectoryPath = nonEmptyEnvironmentValue("PLAINPOST_DATA_DIR") {
            return URL(fileURLWithPath: dataDirectoryPath, isDirectory: true)
                .appendingPathComponent("Plainpost.sqlite").path
        }
        let directory: URL
        if let applicationSupportPath = nonEmptyEnvironmentValue("PLAINPOST_APPLICATION_SUPPORT_DIR") {
            directory = URL(fileURLWithPath: applicationSupportPath, isDirectory: true)
        } else {
            directory = URL(fileURLWithPath: nonEmptyEnvironmentValue("HOME") ?? NSHomeDirectory(), isDirectory: true)
                .appendingPathComponent("Library", isDirectory: true)
                .appendingPathComponent("Application Support", isDirectory: true)
                .appendingPathComponent("Plainpost", isDirectory: true)
        }
        return directory.appendingPathComponent("Plainpost.sqlite").path
    }

    /// The store whose draft and send-request writes Plainpost Service's writer core makes (over the CLI's core
    /// channel). Without one (no installed store, no service writer) the command changes nothing; a store's own
    /// writes (a DEBUG seeding store's) are never used.
    private func serviceMailStore() throws -> SQLiteMailStore {
        let serviceStore: SQLiteMailStore
        do {
            serviceStore = try mailStoreOpener.open(serviceDatabasePath())
        } catch let refusal as PlainpostError {
            throw refusal
        } catch {
            throw PlainpostCLIServiceRouteError.serviceUnreachable
        }
        guard serviceStore.coreMailWriter != nil else {
            throw PlainpostCLIServiceRouteError.serviceUnreachable
        }
        return serviceStore
    }

    private func serviceCreateDraft(
        accountID: String, from: String?, to: [EmailAddress], subject: String, body: String,
        idPrefix: String, createdBy: String, actor: Actor
    ) throws -> Draft {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to create drafts.")
        }
        let serviceStore = try serviceMailStore()
        guard let account = serviceStore.accounts.first(where: { $0.id.rawValue == accountID }) else {
            throw PlainpostCLIServiceMailError(
                code: "ACCOUNT_NOT_FOUND", message: "Plainpost has no account \(accountID). Nothing was changed."
            )
        }
        let draft = Draft(
            id: DraftID(idPrefix + UUID().uuidString.lowercased()),
            accountID: account.id,
            from: from.map { EmailAddress($0) } ?? account.email,
            to: to,
            cc: [],
            bcc: [],
            subject: subject,
            bodyPlain: body,
            createdBy: createdBy,
            aiGenerated: false,
            sourceThreadID: nil
        )
        // Returns once the service's `SaveDraft` answered: the draft is in its store.
        return try serviceStore.createDraft(draft, actor: actor)
    }

    private func serviceUpdateDraft(
        id: String, patch: DraftPatch, idPrefix: String, creatorID: String, actor: Actor
    ) throws -> Draft {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to update drafts.")
        }
        let serviceStore = try serviceMailStore()
        let existing = try serviceDraft(id: id, in: serviceStore)
        return try serviceStore.updateDraft(
            id: existing.id, expectedHash: existing.contentHash, patch: patch, actor: actor,
            requiredIDPrefix: idPrefix, requiredCreatorID: creatorID
        )
    }

    private func serviceDeleteDraft(id: String, idPrefix: String, creatorID: String, actor: Actor) throws {
        guard actor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to delete drafts.")
        }
        let serviceStore = try serviceMailStore()
        let existing = try serviceDraft(id: id, in: serviceStore)
        try serviceStore.deleteDraft(
            id: existing.id, expectedHash: existing.contentHash, actor: actor,
            requiredIDPrefix: idPrefix, requiredCreatorID: creatorID
        )
    }

    private func serviceDraft(id: String, in serviceStore: SQLiteMailStore) throws -> Draft {
        do {
            return try serviceStore.draft(id: DraftID(id))
        } catch PlainpostError.notFound {
            throw PlainpostCLIServiceMailError(code: "DRAFT_NOT_FOUND", message: "Draft not found.")
        }
    }

    /// A pending request, as the service's store reads after its `RequestSend` answered.
    private func serviceRequestSend(draftID: String, actor: Actor, reason: String?) throws -> SendRequest {
        guard actor.permissions.requestSend else {
            throw PlainpostError.permissionDenied("Actor is not allowed to request sends.")
        }
        let serviceStore = try serviceMailStore()
        let request = try serviceStore.requestSend(draftID: DraftID(draftID), actor: actor, reason: reason)
        guard request.status == .pending else {
            throw PlainpostCLIServiceMailError(
                code: "SEND_REQUEST_NOT_CONFIRMED",
                message: "Plainpost Service didn't confirm the send request: it reads \(request.status.rawValue)."
            )
        }
        return request
    }

    /// A new draft and its send request. When the request fails after the draft was saved, the error says so.
    private func serviceDraftAndRequestSend(
        accountID: String, from: String?, to: [EmailAddress], subject: String, body: String,
        idPrefix: String, createdBy: String, actor: Actor, reason: String?
    ) throws -> SendRequest {
        let created = try serviceCreateDraft(
            accountID: accountID, from: from, to: to, subject: subject, body: body,
            idPrefix: idPrefix, createdBy: createdBy, actor: actor
        )
        do {
            return try serviceRequestSend(draftID: created.id.rawValue, actor: actor, reason: reason)
        } catch {
            // The draft is the service's now: the message mustn't say nothing changed.
            let details = serviceMailErrorDetails(error, changing: false)
            throw PlainpostCLIServiceMailError(
                code: details.code,
                message: "The draft \(created.id.rawValue) was saved, but no send was requested: \(details.message)"
            )
        }
    }

    private func serviceSendStatus(requestID: String) throws -> SendRequest {
        try serviceMailStore().sendRequest(id: SendRequestID(requestID))
    }

    /// `CancelSendRequest` in the service, then its state read back: only `cancelled` is a cancel. A request
    /// that isn't pending any more (approved, sending, sent, …) is refused before the service is asked.
    private func serviceCancelSendRequest(requestID: String, actor: Actor) throws -> SendRequest {
        let serviceStore = try serviceMailStore()
        let id = SendRequestID(requestID)
        let request: SendRequest
        do {
            request = try serviceStore.cancelSendRequest(id: id, actor: actor)
        } catch PlainpostError.validationFailed(let message) {
            if let current = try? serviceStore.sendRequest(id: id), current.status != .pending {
                throw PlainpostCLIServiceMailError(
                    code: "SEND_NOT_CANCELLED", message: Self.notCancelledMessage(current.status)
                )
            }
            throw PlainpostError.validationFailed(message)
        }
        guard request.status == .cancelled else {
            throw PlainpostCLIServiceMailError(
                code: "SEND_NOT_CANCELLED", message: Self.notCancelledMessage(request.status)
            )
        }
        return request
    }

    static func notCancelledMessage(_ status: SendRequestStatus) -> String {
        switch status {
        case .cancelled:
            "The send request was already cancelled."
        case .approved, .sending:
            "The send request isn't cancelled: it's already being sent. Check Sent mail."
        case .sent:
            "The send request isn't cancelled: it was already sent."
        case .deliveryUncertain:
            "The send request isn't cancelled: delivery is uncertain. Check Sent mail before taking further action."
        case .pending, .denied, .failed, .expired:
            "The send request isn't cancelled: it's \(status.rawValue)."
        }
    }

    private func recipients(_ list: String) -> [EmailAddress] {
        list.split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
            .map { EmailAddress($0) }
    }

    private func serviceDraftJSON(_ draft: Draft, action: String) -> [String: Any] {
        var payload = draftJSON(draft)
        payload["service"] = "PlainpostService"
        payload["action"] = action
        return payload
    }

    private func serviceSendRequestJSON(_ request: SendRequest, action: String) -> [String: Any] {
        var payload = sendRequestJSON(request)
        payload["service"] = "PlainpostService"
        payload["action"] = action
        return payload
    }

    private func serviceMailError(_ caughtError: Error, changing: Bool = true) -> String {
        let details = serviceMailErrorDetails(caughtError, changing: changing)
        return error(details.code, details.message)
    }

    /// What a draft or send-request failure says. None of them changed anything in the service, except a
    /// timeout, whose outcome the CLI can't know.
    private func serviceMailErrorDetails(_ caughtError: Error, changing: Bool) -> (code: String, message: String) {
        let unreachable = changing ? Self.serviceUnreachableMessage : Self.serviceUnreachableReadMessage
        switch caughtError {
        case let failure as PlainpostCLIServiceMailError:
            return (failure.code, failure.message)
        case PlainpostCLIServiceRouteError.serviceUnreachable:
            return ("SERVICE_UNAVAILABLE", unreachable)
        case let serviceError as PlainpostServiceClientError:
            switch serviceError {
            case .serviceUnavailable:
                return ("SERVICE_UNAVAILABLE", unreachable)
            case .timedOut:
                return (
                    "SERVICE_UNAVAILABLE",
                    "Plainpost Service didn't confirm the change in time. Check Plainpost before trying again."
                )
            default:
                return serviceErrorDetails(serviceError)
            }
        case let mailError as PlainpostError:
            return (mailError.code, mailError.message)
        case is DraftOptimisticUpdateError:
            return ("DRAFT_CONFLICT", "The draft changed meanwhile, so nothing was saved. Read it again and retry.")
        case is CoreWriteBoundaryError:
            return ("SERVICE_UNAVAILABLE", unreachable)
        default:
            return ("OPERATION_FAILED", "Plainpost Service couldn't complete the change.")
        }
    }

    /// The MCP client this server speaks for (`--client NAME`, default `default`): its key signs the action tools'
    /// requests (agent-actions slice 7).
    /// The MCP clients' keys: the test's, or the installed store's in `MCPClients/` beside the database.
    private var clientKeys: any MCPClientKeyStore {
        mcpKeys ?? SecureEnclaveMCPClientKeyStore(directory: URL(fileURLWithPath: serviceDatabasePath())
            .deletingLastPathComponent().appendingPathComponent("MCPClients", isDirectory: true))
    }

    private var mcpClientName: String {
        value(after: "--client").map { $0.trimmingCharacters(in: .whitespacesAndNewlines) } ?? "default"
    }

    /// `plainpost mcp pair [--client NAME] [--new-key]`: makes the client's P-256 key in the Secure Enclave (or keeps the
    /// one it has; `--new-key` replaces it, after its approval was revoked or ended) and prints the pairing code the
    /// person pastes into Plainpost's Settings › Privacy › Connected clients, with the key's fingerprint to compare there.
    private func mcpPair() -> String {
        let name = mcpClientName
        guard AgentClientPairingCode.isValidClientName(name) else {
            return error("VALIDATION_FAILED", "A client name is 1 to 128 characters, with no control characters.")
        }
        let keys = clientKeys
        let key: MCPClientKey
        do {
            if !arguments.contains("--new-key"), let existing = try keys.key(for: name) {
                key = existing
            } else {
                key = try keys.makeKey(for: name)
            }
        } catch MCPClientKeyStoreError.noSecureEnclave {
            return error("KEY_UNAVAILABLE", "This Mac has no Secure Enclave to keep an MCP client's key in.")
        } catch {
            return self.error("KEY_UNAVAILABLE", "The MCP client's key couldn't be made or read. Pair it again with --new-key.")
        }
        guard let code = key.pairingCode else {
            return error("KEY_UNAVAILABLE", "The MCP client's key couldn't be read.")
        }
        return success([
            "client": name,
            "fingerprint": code.fingerprint,
            "grant_id": code.grantID,
            "pairing_code": code.text,
            "next": "Paste the pairing code into Plainpost's Settings › Privacy › Connected clients › Approve Client, check the fingerprint matches, and choose what it may do. Then run the MCP server with `plainpost mcp serve --client \(MCPActionCaller.quoted(name))`.",
        ])
    }

    /// An action-contract tool's call, as a JSON-RPC response.
    private func mcpPerformAction(id: Any?, name: String, arguments: [String: Any]) async -> [String: Any] {
        let caller = MCPActionCaller(channel: coreChannel, keys: clientKeys, clientName: mcpClientName, now: now)
        switch await caller.call(name: name, arguments: arguments) {
        case .result(let payload):
            return mcpResult(id: id, result: [
                "content": [["type": "text", "text": encode(payload).trimmingCharacters(in: .newlines)]],
                "structuredContent": payload,
            ])
        case .error(let code, let message, let data):
            return mcpError(id: id, code: code, message: message, data: data.isEmpty ? nil : data)
        }
    }

    private func mcpServe() async -> String {
        if arguments.contains("--schema") {
            return success([
                "protocol": "mcp",
                "tools": MCPToolRegistry.default.tools.map { tool in
                    [
                        "name": tool.name,
                        "description": tool.description,
                        "input_schema": tool.inputSchema.jsonObject,
                        "annotations": tool.annotations.jsonObject
                    ] as [String: Any]
                }
            ])
        }

        return await awaitMCPStdio()
    }

    private func awaitMCPStdio() async -> String {
        while let line = mcpReadLine() {
            guard !line.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                continue
            }
            let response = await handleMCPRequestLine(line)
            mcpWrite(response)
        }
        return ""
    }

    private func handleMCPRequestLine(_ line: String) async -> String {
        guard
            let data = line.data(using: .utf8),
            let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
            let method = object["method"] as? String
        else {
            return encode(mcpError(id: nil, code: -32700, message: "Parse error."))
        }

        let id = object["id"]
        switch method {
        case "initialize":
            return encode(mcpResult(id: id, result: [
                "protocolVersion": "2024-11-05",
                "serverInfo": ["name": "Plainpost", "version": "0.0.0"],
                "capabilities": ["tools": [:], "resources": [:]]
            ]))
        case "tools/list":
            return encode(mcpResult(id: id, result: [
                "tools": MCPToolRegistry.default.tools.map { tool in
                    [
                        "name": tool.name,
                        "description": tool.description,
                        "inputSchema": tool.inputSchema.jsonObject,
                        "annotations": tool.annotations.jsonObject
                    ] as [String: Any]
                }
            ]))
        case "resources/list":
            if let refusal = mcpGrantGate.check(.read) {
                return encode(mcpGrantRefusal(id: id, refusal))
            }
            do {
                return encode(mcpResult(id: id, result: ["resources": try mcpResources()]))
            } catch {
                return encode(mcpMailReadError(id: id, error))
            }
        case "resources/read":
            guard
                let params = object["params"] as? [String: Any],
                let uri = params["uri"] as? String
            else {
                return encode(mcpError(id: id, code: -32602, message: "Invalid resource read parameters."))
            }
            return handleMCPResourceRead(id: id, uri: uri)
        case "tools/call":
            guard
                let params = object["params"] as? [String: Any],
                let name = params["name"] as? String
            else {
                return encode(mcpError(id: id, code: -32602, message: "Invalid tool call parameters."))
            }
            let arguments = params["arguments"] as? [String: Any] ?? [:]
            return await handleMCPToolCall(
                id: id,
                name: name,
                arguments: arguments
            )
        default:
            return encode(mcpError(id: id, code: -32601, message: "Unsupported MCP method."))
        }
    }

    private func handleMCPToolCall(
        id: Any?,
        name: String,
        arguments: [String: Any]
    ) async -> String {
        // Everything but the action contract's tools (the core checks their grant) and the tools that never run needs
        // the client's grant to hold its class, checked before anything is read or written (security review B1).
        if !MCPToolRegistry.actionToolNames.contains(name), !Self.unavailableMCPTools.contains(name) {
            guard let needed = MCPGrantGate.capability(forTool: name) else {
                return encode(mcpError(id: id, code: -32601, message: "Unknown MCP tool."))
            }
            if let refusal = mcpGrantGate.check(needed) {
                return encode(mcpGrantRefusal(id: id, refusal))
            }
        }
        let payload: [String: Any]?
        switch name {
        case "email.list_accounts", "email.list_mailboxes", "email.list_labels", "email.read", "email.read_thread",
             "email.smart_inbox":
            do {
                payload = try mcpMailRead(name: name, arguments: arguments)
            } catch {
                return encode(mcpMailReadError(id: id, error))
            }
        case "email.search":
            do {
                payload = try await mcpMailSearch(arguments: arguments)
            } catch let error as MCPMailSearchInvocationError {
                return encode(mcpError(
                    id: id,
                    code: error.jsonRPCCode,
                    message: error.safeMessage
                ))
            } catch {
                return encode(mcpError(
                    id: id,
                    code: -32003,
                    message: "Mail search is unavailable."
                ))
            }
        case "email.recategorize":
            do {
                payload = try mcpRecategorize(arguments: arguments)
            } catch let mailError as PlainpostError {
                return encode(mcpError(id: id, code: -32003, message: mailError.message))
            } catch {
                return encode(mcpError(id: id, code: -32003, message: "\(error)"))
            }
        case "email.create_draft", "email.update_draft", "email.delete_draft",
             "email.request_send", "email.send_status", "email.cancel_send_request":
            // Drafts and send requests: Plainpost Service's, or an error that says nothing was changed.
            do {
                payload = try mcpServiceMailTool(name: name, arguments: arguments)
            } catch let argumentError as MCPArgumentError {
                return encode(mcpError(id: id, code: -32602, message: argumentError.message))
            } catch {
                let details = serviceMailErrorDetails(error, changing: name != "email.send_status")
                return encode(mcpError(id: id, code: -32003, message: details.message, data: ["code": details.code]))
            }
        case "email.approval_status":
            // A change this client asked for that Plainpost holds for the person (#71): read on the CLI's reader core.
            guard let approvalID = stringArgument(arguments, keys: ["approval_id", "id"]) else {
                return encode(mcpError(id: id, code: -32602, message: "Pass approval_id, from a change tool's queued_for_approval result."))
            }
            do {
                payload = try mcpApprovalStatus(approvalID: approvalID)
            } catch let refusal as MCPGrantGate.Refusal {
                return encode(mcpGrantRefusal(id: id, refusal))
            } catch {
                return encode(mcpError(id: id, code: -32003, message: "Plainpost couldn't read this approval. Open Plainpost and try again.",
                                       data: ["code": "APPROVAL_UNAVAILABLE"]))
            }
        case "email.sync_draft":
            do {
                payload = try await mcpSyncDraft(
                    arguments: arguments
                )
            } catch let serviceError as PlainpostServiceClientError {
                return mcpServiceError(id: id, error: serviceError)
            } catch let mailError as PlainpostError {
                return encode(mcpError(id: id, code: -32003, message: mailError.message))
            } catch {
                return encode(mcpError(id: id, code: -32003, message: "\(error)"))
            }
        case let action where MCPToolRegistry.actionToolNames.contains(action):
            // The action contract's tools: a PerformAction signed under this client's grant (agent-actions slice 7).
            return encode(await mcpPerformAction(id: id, name: action, arguments: arguments))
        case let unavailable where Self.unavailableMCPTools.contains(unavailable):
            return encode(mcpError(id: id, code: -32601, message: "Tool is not available. Sending requires local user approval."))
        default:
            return encode(mcpError(id: id, code: -32601, message: "Unknown MCP tool."))
        }

        guard let payload else {
            return encode(mcpError(id: id, code: -32602, message: "Tool arguments did not match local data."))
        }
        return encode(mcpResult(id: id, result: [
            "content": [
                [
                    "type": "text",
                    "text": encode(payload).trimmingCharacters(in: .newlines)
                ]
            ],
            "structuredContent": payload
        ]))
    }

    private func handleMCPResourceRead(id: Any?, uri: String) -> String {
        // A resource is a read: under the client's grant (B1). A URI that names none reads nothing.
        if Self.isMCPResourceURI(uri), let refusal = mcpGrantGate.check(.read) {
            return encode(mcpGrantRefusal(id: id, refusal))
        }
        let payload: [String: Any]?
        do {
            payload = try mcpResourcePayload(uri: uri)
        } catch {
            return encode(mcpMailReadError(id: id, error))
        }
        guard let payload else {
            return encode(mcpError(id: id, code: -32002, message: "Resource not found."))
        }
        return encode(mcpResult(id: id, result: [
            "contents": [
                [
                    "uri": uri,
                    "mimeType": "application/json",
                    "text": encode(payload).trimmingCharacters(in: .newlines)
                ]
            ],
            "structuredContent": payload
        ]))
    }

    /// The Smart Inbox, and the messages and threads of its first page. Drafts and send requests are read by id
    /// (`email://draft/{id}`, `email://send-request/{id}`).
    private func mcpResources() throws -> [[String: Any]] {
        let reads = CLIMailReads(store: try mailReadStore())
        let page = try reads.smartInbox(category: nil, limit: nil)["messages"] as? [[String: Any]] ?? []
        var resources: [[String: Any]] = [[
            "uri": "email://smart-inbox",
            "name": "Smart Inbox",
            "description": "Local Smart Inbox grouped view.",
            "mimeType": "application/json"
        ]]
        var threadIDs: [String] = []
        for message in page {
            guard let messageID = message["id"] as? String else { continue }
            resources.append([
                "uri": "email://message/\(messageID)",
                "name": message["subject"] as? String ?? "",
                "description": "Local cached email message.",
                "mimeType": "application/json"
            ])
            if let threadID = message["thread_id"] as? String, !threadIDs.contains(threadID) {
                threadIDs.append(threadID)
            }
        }
        for threadID in threadIDs {
            resources.append([
                "uri": "email://thread/\(threadID)",
                "name": "Thread \(threadID)",
                "description": "Local cached email thread.",
                "mimeType": "application/json"
            ])
        }
        return resources
    }

    private static let mcpResourceKinds = ["email://message/", "email://thread/", "email://draft/", "email://send-request/"]

    private static func isMCPResourceURI(_ uri: String) -> Bool {
        uri == "email://smart-inbox" || mcpResourceKinds.contains { uri.hasPrefix($0) && uri.count > $0.count }
    }

    /// The tools that are never available over MCP: sending is the person's, in Plainpost.
    private static let unavailableMCPTools: Set<String> = ["email.send_now", "email.approve_send", "email.smtp_send"]

    /// This server's client's grant check, on the grants the store's core keeps (B1).
    private var mcpGrantGate: MCPGrantGate {
        MCPGrantGate(keys: clientKeys, clientName: mcpClientName, grants: mcpGrants ?? { try storedAgentGrants() }, now: now)
    }

    /// `approvalID`'s record, when it is this client's (its actor names this client's grant): its state, what it
    /// would change and, once answered, what happened. Another client's, or none, reads as not found.
    private func mcpApprovalStatus(approvalID: String) throws -> [String: Any] {
        guard let key = try clientKeys.key(for: mcpClientName) else {
            throw MCPGrantGate.Refusal(code: "NOT_PAIRED", message: MCPGrantGate.notApproved)
        }
        guard approvalID.count == 36,
              case .actionApprovalsResult(let result) = try storedCoreRead(.actionApprovals(.init(approvalIDs: [approvalID.lowercased()]))),
              let record = MCPActionCaller.ownApproval(result.approvals, grantID: key.grantID)
        else {
            throw MCPGrantGate.Refusal(code: "NOT_FOUND", message: "No change this MCP client asked for has this approval_id.")
        }
        return MCPActionCaller.approvalStatusJSON(record)
    }

    /// The agent grants the core of the store this server reads keeps (the installed app's: `Core/` beside its
    /// database), read through the CLI's reader core (a read: `AgentGrants`). No database: nothing is opened or made.
    private func storedAgentGrants() throws -> [CoreAPIV1.AgentGrant] {
        guard case .agentGrantsResult(let result) = try storedCoreRead(.agentGrants(.init())) else { throw CLIMailReadError.unavailable }
        return result.grants
    }

    /// `request` on the CLI's reader core of the store this server reads (a read only).
    private func storedCoreRead(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let databasePath = serviceDatabasePath()
        guard FileManager.default.fileExists(atPath: databasePath) else { throw CLIMailReadError.unavailable }
        let store: SQLiteMailStore
        if FileManager.default.fileExists(
            atPath: SQLiteMailStore.coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath)).path) {
            store = try mailReadStore()
        } else {
            // A store whose core file is elsewhere (one the CLI split, such as a test fixture's): its own core.
            store = try Self.openStore(databasePath: databasePath, splitsStore: false)
            guard let coreStorePath = store.coreStorePath else { throw CLIMailReadError.unavailable }
            if store.coreMailReader == nil {
                PlainpostCLI.coreReaderInstaller?(URL(fileURLWithPath: coreStorePath).deletingLastPathComponent())
            }
        }
        // The store holds its core file's reader open while it lives (a test reader closes with the last store).
        return try withExtendedLifetime(store) { try store.coreReads().call(request) }
    }

    private func mcpGrantRefusal(id: Any?, _ refusal: MCPGrantGate.Refusal) -> [String: Any] {
        mcpError(id: id, code: -32003, message: refusal.message, data: ["code": refusal.code])
    }

    /// A resource's payload, read as its tool reads it; nil when there is no such resource.
    private func mcpResourcePayload(uri: String) throws -> [String: Any]? {
        guard Self.isMCPResourceURI(uri) else {
            return nil
        }
        let reads = CLIMailReads(store: try mailReadStore())
        var payload: [String: Any]
        do {
            if uri == "email://smart-inbox" {
                payload = ["smart_inbox": try reads.smartInbox(category: nil, limit: nil)]
            } else if let messageID = resourceID(from: uri, prefix: "email://message/") {
                payload = try reads.message(id: messageID, include: "body", actor: mcpActor)
            } else if let threadID = resourceID(from: uri, prefix: "email://thread/") {
                payload = ["thread": try reads.thread(id: threadID)]
            } else if let draftID = resourceID(from: uri, prefix: "email://draft/") {
                let draft = try reads.store.draft(id: DraftID(draftID))
                payload = draftJSON(draft)
                payload["body"] = draft.bodyPlain
            } else if let requestID = resourceID(from: uri, prefix: "email://send-request/") {
                payload = sendRequestJSON(try reads.store.sendRequest(id: SendRequestID(requestID)))
            } else {
                return nil
            }
        } catch CLIMailReadError.messageNotFound, CLIMailReadError.threadNotFound, PlainpostError.notFound {
            return nil
        }
        payload["uri"] = uri
        return payload
    }

    /// The read tools, answered as their commands answer (`CLIMailReads`).
    private func mcpMailRead(name: String, arguments: [String: Any]) throws -> [String: Any] {
        let accountID = stringArgument(arguments, keys: ["account_id", "account"])
        switch name {
        case "email.list_accounts":
            return ["accounts": CLIMailReads(store: try mailReadStore()).accounts()]
        case "email.list_mailboxes":
            return ["mailboxes": try CLIMailReads(store: try mailReadStore()).mailboxes(accountID: accountID)]
        case "email.list_labels":
            return ["labels": try CLIMailReads(store: try mailReadStore()).labels(accountID: accountID)]
        case "email.read":
            guard let messageID = stringArgument(arguments, keys: ["message_id", "id"]) else {
                throw MCPArgumentError(message: "Pass message_id.")
            }
            let include = stringArgument(arguments, keys: ["include"])
            return ["message": try CLIMailReads(store: try mailReadStore()).message(id: messageID, include: include, actor: mcpActor)]
        case "email.read_thread":
            guard let threadID = stringArgument(arguments, keys: ["thread_id", "id"]) else {
                throw MCPArgumentError(message: "Pass thread_id.")
            }
            return ["thread": try CLIMailReads(store: try mailReadStore()).thread(id: threadID)]
        default:
            if arguments["limit"] != nil, intArgument(arguments, key: "limit") == nil {
                throw CLIMailReadError.invalidLimit
            }
            return try CLIMailReads(store: try mailReadStore()).smartInbox(
                category: stringArgument(arguments, keys: ["category"]), limit: intArgument(arguments, key: "limit")
            )
        }
    }

    /// A read tool's or resource's failure: bad arguments -32602, else -32003 with the command's code.
    private func mcpMailReadError(id: Any?, _ error: Error) -> [String: Any] {
        if let argumentError = error as? MCPArgumentError {
            return mcpError(id: id, code: -32602, message: argumentError.message)
        }
        if let readError = CLIMailReadError.from(error) {
            let code = readError.code == "VALIDATION_FAILED" ? -32602 : -32003
            return mcpError(id: id, code: code, message: readError.message, data: ["code": readError.code])
        }
        if let mailError = error as? PlainpostError {
            return mcpError(id: id, code: -32003, message: mailError.message, data: ["code": mailError.code])
        }
        return mcpError(id: id, code: -32003, message: "\(error)")
    }

    private func mcpMailSearch(
        arguments: [String: Any]
    ) async throws -> [String: Any] {
        let request = try mcpMailSearchRequest(arguments: arguments)
        do {
            let response = try await localMailSearch(request)
            let encoded = try MailSearchJSON.encoder().encode(response)
            guard
                let payload = try JSONSerialization.jsonObject(with: encoded)
                    as? [String: Any]
            else {
                throw MCPMailSearchInvocationError.search(.unavailable)
            }
            return payload
        } catch let searchError as MailSearchError {
            throw MCPMailSearchInvocationError.search(searchError)
        }
    }

    private func mcpMailSearchRequest(arguments: [String: Any]) throws -> MailSearchRequest {
        let supportedArguments: Set<String> = [
            "query", "mode", "account_ids", "mailbox_ids", "limit", "cursor",
        ]
        guard Set(arguments.keys).isSubset(of: supportedArguments),
              arguments["query"] == nil || arguments["query"] is String
        else {
            throw MCPMailSearchInvocationError.invalidArguments
        }
        let query = (arguments["query"] as? String ?? "")
            .trimmingCharacters(in: .whitespacesAndNewlines)

        let mode: MailSearchMode
        if let rawMode = arguments["mode"] {
            guard let rawMode = rawMode as? String,
                  let parsedMode = MailSearchMode(rawValue: rawMode) else {
                throw MCPMailSearchInvocationError.invalidArguments
            }
            mode = parsedMode
        } else {
            mode = .conversations
        }

        let accountIDs = try mcpMailSearchIDs(
            arguments["account_ids"],
            maximumCount: MailSearchScopeContract.maximumAccountCount
        ) { AccountID($0) }
        let mailboxIDs = try mcpMailSearchIDs(
            arguments["mailbox_ids"],
            maximumCount: MailSearchScopeContract.maximumMailboxCount
        ) { MailboxID($0) }

        let limit: Int
        if let rawLimit = arguments["limit"] {
            guard !(rawLimit is Bool),
                  let parsedLimit = rawLimit as? Int,
                  (1...MailSearchRequest.maximumLimit).contains(parsedLimit) else {
                throw MCPMailSearchInvocationError.invalidArguments
            }
            limit = parsedLimit
        } else {
            limit = MailSearchRequest.defaultLimit
        }

        let cursor: MailSearchCursor?
        if let rawCursor = arguments["cursor"] {
            guard let rawCursor = rawCursor as? String, !rawCursor.isEmpty else {
                throw MCPMailSearchInvocationError.invalidArguments
            }
            cursor = MailSearchCursor(rawValue: rawCursor)
        } else {
            cursor = nil
        }

        let request = MailSearchRequest(
            query: query,
            scope: MailSearchSelectionScope(
                accountIDs: accountIDs,
                mailboxIDs: mailboxIDs
            ),
            mode: mode,
            limit: limit,
            cursor: cursor
        )
        do {
            try request.validate()
        } catch {
            throw MCPMailSearchInvocationError.invalidArguments
        }
        return request
    }

    private func mcpMailSearchIDs<ID>(
        _ value: Any?,
        maximumCount: Int,
        _ makeID: (String) -> ID
    ) throws -> [ID] {
        guard let value else { return [] }
        guard let rawIDs = value as? [Any], rawIDs.count <= maximumCount else {
            throw MCPMailSearchInvocationError.invalidArguments
        }
        return try rawIDs.map { rawID in
            guard let rawID = rawID as? String,
                  MailSearchScopeContract.isValidIdentifier(rawID) else {
                throw MCPMailSearchInvocationError.invalidArguments
            }
            return makeID(rawID)
        }
    }

    private func mcpRecategorize(arguments: [String: Any]) throws -> [String: Any]? {
        guard let messageID = stringArgument(arguments, keys: ["message_id", "id"]),
              let categoryValue = stringArgument(arguments, keys: ["category"]),
              let category = SmartCategory(rawValue: categoryValue)
        else { return nil }
        guard mcpActor.permissions.recategorize else {
            throw PlainpostError.permissionDenied("Actor is not allowed to recategorize messages.")
        }
        // The only store here is the in-memory fixture: success would persist nothing.
        _ = (messageID, category)
        throw PlainpostError.validationFailed("Smart Inbox categories can't be changed from the command line yet: change them in Plainpost.")
    }

    /// The MCP draft and send-request tools, through Plainpost Service as the CLI's commands are. An MCP draft is
    /// `drf_mcp_…`, made by this server's actor; `email.update_draft` and `email.delete_draft` act only on those.
    private func mcpServiceMailTool(name: String, arguments: [String: Any]) throws -> [String: Any]? {
        switch name {
        case "email.create_draft":
            return serviceDraftJSON(try mcpCreateDraft(arguments: arguments), action: "draft_create")
        case "email.update_draft":
            guard let draftID = stringArgument(arguments, keys: ["draft_id", "id"]) else { return nil }
            let patch = DraftPatch(
                subject: stringArgument(arguments, keys: ["subject"]),
                bodyPlain: stringArgument(arguments, keys: ["body", "body_plain"])
            )
            guard patch.subject != nil || patch.bodyPlain != nil else {
                throw MCPArgumentError(message: "email.update_draft needs subject or body to change.")
            }
            let updated = try serviceUpdateDraft(
                id: draftID, patch: patch, idPrefix: Self.mcpDraftPrefix, creatorID: mcpActor.id, actor: mcpActor
            )
            return serviceDraftJSON(updated, action: "draft_update")
        case "email.delete_draft":
            guard let draftID = stringArgument(arguments, keys: ["draft_id", "id"]) else { return nil }
            try serviceDeleteDraft(id: draftID, idPrefix: Self.mcpDraftPrefix, creatorID: mcpActor.id, actor: mcpActor)
            return ["service": "PlainpostService", "action": "draft_delete", "draft_id": draftID, "status": "deleted"]
        case "email.request_send":
            return serviceSendRequestJSON(try mcpRequestSend(arguments: arguments), action: "send_request")
        case "email.send_status":
            guard let requestID = stringArgument(arguments, keys: ["request_id", "id"]) else { return nil }
            return sendRequestJSON(try serviceSendStatus(requestID: requestID))
        case "email.cancel_send_request":
            guard let requestID = stringArgument(arguments, keys: ["request_id", "id"]) else { return nil }
            return serviceSendRequestJSON(
                try serviceCancelSendRequest(requestID: requestID, actor: mcpActor), action: "send_cancel"
            )
        default:
            return nil
        }
    }

    private func mcpCreateDraft(arguments: [String: Any]) throws -> Draft {
        guard
            let to = stringArgument(arguments, keys: ["to", "recipient"]),
            let subject = stringArgument(arguments, keys: ["subject"]),
            let body = stringArgument(arguments, keys: ["body", "body_plain"])
        else {
            throw MCPArgumentError(message: Self.mcpDraftFieldsMessage)
        }
        guard mcpActor.permissions.createDrafts else {
            throw PlainpostError.permissionDenied("Actor is not allowed to create drafts.")
        }
        guard let accountID = stringArgument(arguments, keys: ["account_id", "account"]) else {
            throw MCPArgumentError(message: Self.mcpDraftFieldsMessage)
        }
        return try serviceCreateDraft(
            accountID: accountID, from: stringArgument(arguments, keys: ["from"]), to: recipients(to),
            subject: subject, body: body, idPrefix: Self.mcpDraftPrefix, createdBy: mcpActor.id, actor: mcpActor
        )
    }

    static let mcpDraftFieldsMessage = "A draft needs account_id, to, subject and body. Nothing was changed."

    private func mcpSyncDraft(
        arguments: [String: Any]
    ) async throws -> [String: Any]? {
        guard let draftID = stringArgument(arguments, keys: ["draft_id", "id"]) else {
            return nil
        }
        let result = try await serviceClient.syncDraftToServer(
            draftID: draftID,
            mailbox:
                stringArgument(
                    arguments,
                    keys: ["drafts_mailbox", "mailbox"]
                ) ?? "Drafts"
        )
        return [
            "service": "PlainpostService",
            "action": "draft_sync",
            "draft_id": result.draftID,
            "mailbox": result.mailbox,
            "server_draft_mailbox_id": result.mailbox,
            "server_draft_uid": result.serverDraftUID ?? NSNull(),
            "synced_to_server": true,
        ]
    }

    /// `draft_id`, or the fields of a new draft (`account_id`, `to`, `subject`, `body`) to request it with.
    private func mcpRequestSend(arguments: [String: Any]) throws -> SendRequest {
        guard mcpActor.permissions.requestSend else {
            throw PlainpostError.permissionDenied("Actor is not allowed to request sends.")
        }
        let reason = stringArgument(arguments, keys: ["reason"])
        if let draftID = stringArgument(arguments, keys: ["draft_id", "draft"]) {
            return try serviceRequestSend(draftID: draftID, actor: mcpActor, reason: reason)
        }
        guard
            let accountID = stringArgument(arguments, keys: ["account_id", "account"]),
            let to = stringArgument(arguments, keys: ["to", "recipient"]),
            let subject = stringArgument(arguments, keys: ["subject"]),
            let body = stringArgument(arguments, keys: ["body", "body_plain"])
        else {
            throw MCPArgumentError(
                message: "email.request_send needs draft_id, or account_id, to, subject and body. Nothing was changed."
            )
        }
        return try serviceDraftAndRequestSend(
            accountID: accountID, from: stringArgument(arguments, keys: ["from"]), to: recipients(to),
            subject: subject, body: body, idPrefix: Self.mcpDraftPrefix, createdBy: mcpActor.id, actor: mcpActor,
            reason: reason
        )
    }

    private func mcpResult(id: Any?, result: [String: Any]) -> [String: Any] {
        ["jsonrpc": "2.0", "id": id ?? NSNull(), "result": result]
    }

    private func mcpError(
        id: Any?,
        code: Int,
        message: String,
        data: [String: Any]? = nil
    ) -> [String: Any] {
        var error: [String: Any] = [
            "code": code,
            "message": message,
        ]
        if let data {
            error["data"] = data
        }
        return [
            "jsonrpc": "2.0",
            "id": id ?? NSNull(),
            "error": error,
        ]
    }

    private func mcpServiceError(
        id: Any?,
        error serviceError: PlainpostServiceClientError
    ) -> String {
        let details = serviceErrorDetails(serviceError)
        return encode(
            mcpError(
                id: id,
                code: -32003,
                message: details.message,
                data: ["code": details.code]
            )
        )
    }

    private func stringArgument(_ arguments: [String: Any], keys: [String]) -> String? {
        for key in keys {
            if let value = arguments[key] as? String {
                return value
            }
        }
        return nil
    }

    private func intArgument(_ arguments: [String: Any], keys: [String]) -> Int? {
        for key in keys {
            if let value = arguments[key] as? Int {
                return value
            }
            if let value = arguments[key] as? String, let intValue = Int(value) {
                return intValue
            }
        }
        return nil
    }

    private func resourceID(from uri: String, prefix: String) -> String? {
        guard uri.hasPrefix(prefix), uri.count > prefix.count else {
            return nil
        }
        return String(uri.dropFirst(prefix.count))
    }

    private func intArgument(_ arguments: [String: Any], key: String) -> Int? {
        if let value = arguments[key] as? Int { return value }
        if let value = arguments[key] as? NSNumber { return value.intValue }
        if let value = arguments[key] as? String { return Int(value) }
        return nil
    }

    private func sqliteStoreIfRequested() throws -> SQLiteMailStore? {
        let path: String
        if let explicitPath = value(after: "--db-path") {
            path = explicitPath
        } else if let dataDirectoryPath = ProcessInfo.processInfo.environment["PLAINPOST_DATA_DIR"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
            !dataDirectoryPath.isEmpty {
            let directory = URL(fileURLWithPath: dataDirectoryPath, isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            path = directory.appendingPathComponent("Plainpost.sqlite").path
        } else {
            return nil
        }
        // An app's data directory (the service's core file beside it): the service migrates and splits it, and
        // the CLI only reads its outcome (P4-f2), as the Mac app does.
        let migratedByService = try Self.waitForServiceMigrationIfInstalled(databasePath: path)
        if migratedByService { Self.installServiceCoreWriter(databasePath: path) }
        return try Self.openStore(databasePath: path, splitsStore: !migratedByService)
    }

    /// Every store the CLI opens (its one construction site): the database's own migrate, splitting the moved
    /// tables only where the CLI is the store's migrator (`splitsStore`; never an installed app's, whose migrator
    /// is the service).
    static func openStore(databasePath: String, splitsStore: Bool) throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databasePath)
        if splitsStore {
            try store.migrate()
        } else {
            try store.migrate(splitsStore: false)
        }
        return store
    }

    static func installServiceCoreWriter(databasePath: String) {
        let directory = URL(fileURLWithPath: databasePath).deletingLastPathComponent()
            .appendingPathComponent("Core", isDirectory: true)
        PlainpostCLI.coreWriterInstaller?(directory)
    }

    /// Whether `databasePath` is an installed app's database, whose writer is Plainpost Service: its core file
    /// (`Core/core-mail.sqlite`) is beside it. Then it waits for the service's migrate
    /// (`SQLiteMailStore.writerHasMigrated`), so the CLI never creates the moved tables in the app DB.
    static func waitForServiceMigrationIfInstalled(databasePath: String) throws -> Bool {
        guard !SQLiteMailStore.runsUnderXCTest,
              FileManager.default.fileExists(
                  atPath: SQLiteMailStore.coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath)).path)
        else { return false }
        guard SQLiteMailStore.waitForWriterMigration(databaseAt: databasePath, timeout: .seconds(10)) else {
            throw PlainpostError.validationFailed("Plainpost Service hasn't finished preparing the mail database.")
        }
        return true
    }

    private func sqliteStoreForSearch() throws -> (SQLiteMailStore, String) {
        if let requested = try sqliteStoreIfRequested() {
            let path: String
            if let explicitPath = value(after: "--db-path") {
                path = explicitPath
            } else if let dataDirectoryPath = ProcessInfo.processInfo
                .environment["PLAINPOST_DATA_DIR"]?
                .trimmingCharacters(in: .whitespacesAndNewlines),
                !dataDirectoryPath.isEmpty
            {
                path = URL(fileURLWithPath: dataDirectoryPath, isDirectory: true)
                    .appendingPathComponent("Plainpost.sqlite").path
            } else {
                throw PlainpostError.validationFailed(
                    "Mail search could not resolve its database path."
                )
            }
            return (requested, path)
        }
        let directory: URL
        if let applicationSupportPath = ProcessInfo.processInfo
            .environment["PLAINPOST_APPLICATION_SUPPORT_DIR"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !applicationSupportPath.isEmpty
        {
            directory = URL(
                fileURLWithPath: applicationSupportPath,
                isDirectory: true
            )
        } else {
            let homePath = ProcessInfo.processInfo.environment["HOME"]?
                .trimmingCharacters(in: .whitespacesAndNewlines)
            let resolvedHomePath =
                homePath?.isEmpty == false
                    ? homePath ?? NSHomeDirectory()
                    : NSHomeDirectory()
            directory = URL(
                fileURLWithPath: resolvedHomePath,
                isDirectory: true
            )
            .appendingPathComponent("Library", isDirectory: true)
            .appendingPathComponent(
                "Application Support",
                isDirectory: true
            )
            .appendingPathComponent("Plainpost", isDirectory: true)
        }
        try FileManager.default.createDirectory(
            at: directory,
            withIntermediateDirectories: true
        )
        let databasePath = directory.appendingPathComponent("Plainpost.sqlite").path
        if try Self.waitForServiceMigrationIfInstalled(databasePath: databasePath) {
            Self.installServiceCoreWriter(databasePath: databasePath)
        }
        // The installed app's store: the service is its migrator and splits it (P4-f0, P4-f2); search reads the
        // moved tables through the CLI's reader core (P5-S2b), so the CLI never splits or writes them.
        return (try Self.openStore(databasePath: databasePath, splitsStore: false), databasePath)
    }

    private func serviceLaunchAgent() throws -> String {
        guard arguments.contains("--json") else {
            return error("VALIDATION_FAILED", "LaunchAgent commands require --json.")
        }

        switch positional(after: ["service", "launch-agent"]) {
        case "print-plist":
            let configuration = try launchAgentConfiguration()
            return success([
                "label": configuration.label,
                "plist_path": launchAgentPlistURL().path,
                "plist": try PlainpostLaunchAgentPlist.string(for: configuration)
            ])
        case "install":
            let plistURL = launchAgentPlistURL()
            let configuration = try launchAgentConfiguration()
            try FileManager.default.createDirectory(
                at: plistURL.deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            try FileManager.default.createDirectory(
                at: URL(fileURLWithPath: configuration.standardOutPath).deletingLastPathComponent(),
                withIntermediateDirectories: true
            )
            if let dataDirectoryPath = configuration.dataDirectoryPath {
                try FileManager.default.createDirectory(
                    at: URL(fileURLWithPath: dataDirectoryPath, isDirectory: true),
                    withIntermediateDirectories: true
                )
            }
            try PlainpostLaunchAgentPlist.data(for: configuration).write(to: plistURL, options: .atomic)
            return success([
                "label": configuration.label,
                "plist_path": plistURL.path,
                "installed": true,
                "launchctl_loaded": false
            ])
        case "status":
            let plistURL = launchAgentPlistURL()
            guard FileManager.default.fileExists(atPath: plistURL.path) else {
                return success([
                    "label": PlainpostLaunchAgentConfiguration.defaultLabel,
                    "plist_path": plistURL.path,
                    "installed": false,
                    "launchctl_loaded": false
                ])
            }
            let data = try Data(contentsOf: plistURL)
            let propertyList = try PropertyListSerialization.propertyList(from: data, options: [], format: nil)
            let label = (propertyList as? [String: Any])?["Label"] as? String
                ?? PlainpostLaunchAgentConfiguration.defaultLabel
            return success([
                "label": label,
                "plist_path": plistURL.path,
                "installed": true,
                "launchctl_loaded": false
            ])
        default:
            return error("VALIDATION_FAILED", "Unsupported LaunchAgent command.")
        }
    }

    private func launchAgentConfiguration() throws -> PlainpostLaunchAgentConfiguration {
        let logDirectoryURL = launchAgentLogDirectoryURL()
        return PlainpostLaunchAgentConfiguration(
            label: value(after: "--label") ?? PlainpostLaunchAgentConfiguration.defaultLabel,
            serviceExecutablePath: try plainpostServiceExecutableURL().path,
            dataDirectoryPath: launchAgentDataDirectoryURL().path,
            standardOutPath: logDirectoryURL.appendingPathComponent("service.out.log").path,
            standardErrorPath: logDirectoryURL.appendingPathComponent("service.err.log").path
        )
    }

    private func launchAgentPlistURL() -> URL {
        if let explicitPath = value(after: "--plist-path") {
            return URL(fileURLWithPath: explicitPath)
        }
        let homePath = nonEmptyEnvironmentValue("HOME") ?? NSHomeDirectory()
        return URL(fileURLWithPath: homePath, isDirectory: true)
            .appendingPathComponent("Library", isDirectory: true)
            .appendingPathComponent("LaunchAgents", isDirectory: true)
            .appendingPathComponent("\(PlainpostLaunchAgentConfiguration.defaultLabel).plist")
    }

    private func launchAgentDataDirectoryURL() -> URL {
        if let explicitPath = value(after: "--data-dir") {
            return URL(fileURLWithPath: explicitPath, isDirectory: true)
        }
        if let dataDirectoryPath = nonEmptyEnvironmentValue("PLAINPOST_DATA_DIR") {
            return URL(fileURLWithPath: dataDirectoryPath, isDirectory: true)
        }
        let homePath = nonEmptyEnvironmentValue("HOME") ?? NSHomeDirectory()
        return URL(fileURLWithPath: homePath, isDirectory: true)
            .appendingPathComponent("Library", isDirectory: true)
            .appendingPathComponent("Application Support", isDirectory: true)
            .appendingPathComponent("Plainpost", isDirectory: true)
    }

    private func launchAgentLogDirectoryURL() -> URL {
        if let explicitPath = value(after: "--log-dir") {
            return URL(fileURLWithPath: explicitPath, isDirectory: true)
        }
        let homePath = nonEmptyEnvironmentValue("HOME") ?? NSHomeDirectory()
        return URL(fileURLWithPath: homePath, isDirectory: true)
            .appendingPathComponent("Library", isDirectory: true)
            .appendingPathComponent("Logs", isDirectory: true)
            .appendingPathComponent("Plainpost", isDirectory: true)
    }

    private func nonEmptyEnvironmentValue(_ key: String) -> String? {
        let value = ProcessInfo.processInfo.environment[key]?.trimmingCharacters(in: .whitespacesAndNewlines)
        return value?.isEmpty == false ? value : nil
    }

    private func plainpostServiceExecutableURL() throws -> URL {
        if let explicitPath = ProcessInfo.processInfo.environment["PLAINPOST_SERVICE_EXECUTABLE"]?
            .trimmingCharacters(in: .whitespacesAndNewlines), !explicitPath.isEmpty {
            return URL(fileURLWithPath: explicitPath)
        }
        if let explicitPath = value(after: "--service-executable") {
            return URL(fileURLWithPath: explicitPath)
        }
        if let executableURL = Bundle.main.executableURL {
            let executableDirectory = executableURL.deletingLastPathComponent()
            let contentsDirectory = executableDirectory.deletingLastPathComponent()
            if executableDirectory.lastPathComponent != "MacOS"
                || contentsDirectory.lastPathComponent != "Contents" {
                return executableDirectory.appendingPathComponent("PlainpostService")
            }
            return contentsDirectory
                .appendingPathComponent("Library/Helpers", isDirectory: true)
                .appendingPathComponent("PlainpostService.app", isDirectory: true)
                .appendingPathComponent("Contents/MacOS/PlainpostService")
        }
        throw PlainpostError.validationFailed("PlainpostService executable not found.")
    }

    /// The person at the terminal: the CLI's own commands (agent-actions design, section 3.4: actor kind human).
    private var cliActor: Actor {
        Actor(id: "plainpost", kind: .cli, displayName: "plainpost", permissions: Self.personPermissions)
    }

    /// An MCP client, for the tools not yet on the action contract (reads, drafts, send requests), which run only once
    /// `MCPGrantGate` found the client's grant holds their class (security review B1). The mail-changing tools are the
    /// contract's, under the same grant in the core; the agent permission switches in the environment are gone
    /// (agent-actions slice 7).
    private var mcpActor: Actor {
        Actor(id: "plainpost", kind: .cli, displayName: "plainpost", permissions: Self.mcpPermissions)
    }

    static let personPermissions = AgentPermissions.agentRequested(
        readBody: true, readAttachments: true, createDrafts: true, requestSend: true
    )

    /// What the tools may do once the grant gate let them run: bodies under `read`, drafts under `draft`, send
    /// requests (which a person approves in Plainpost) under `send`; never an attachment list, until reads carry the
    /// grant's qualifiers.
    static let mcpPermissions = AgentPermissions.agentRequested(
        readBody: true, readAttachments: false, createDrafts: true, requestSend: true
    )

    private func draftJSON(_ draft: Draft) -> [String: Any] {
        var payload: [String: Any] = [
            "draft_id": draft.id.rawValue,
            "subject": draft.subject,
            "to": draft.to.map(\.rawValue),
            "content_hash": draft.contentHash,
            "sent": false
        ]
        if let uid = draft.serverDraftUID {
            payload["server_draft_uid"] = uid
        }
        if let mailboxID = draft.serverDraftMailboxID {
            payload["server_draft_mailbox_id"] = mailboxID
        }
        return payload
    }

    private func sendRequestJSON(_ request: SendRequest) -> [String: Any] {
        [
            "request_id": request.id.rawValue,
            "draft_id": request.draftID.rawValue,
            "status": request.status.rawValue
        ]
    }

    private var systemActor: Actor {
        Actor(
            id: "plainpost-system",
            kind: .system,
            displayName: "Plainpost System",
            permissions: .guiUser
        )
    }

    private func value(after flag: String) -> String? {
        guard let index = arguments.firstIndex(of: flag) else { return nil }
        let valueIndex = arguments.index(after: index)
        guard valueIndex < arguments.endIndex else { return nil }
        return arguments[valueIndex]
    }

    private func positional(after prefix: [String]) -> String? {
        guard arguments.starts(with: prefix), arguments.count > prefix.count else {
            return nil
        }
        let candidate = arguments[prefix.count]
        return candidate.hasPrefix("-") ? nil : candidate
    }

    private func success(_ data: Any) -> String {
        encode(["ok": true, "data": data])
    }

    private func mailSearchError(_ searchError: MailSearchError) -> String {
        switch searchError {
        case .invalidQuery:
            return error("INVALID_QUERY", "Mail search query is invalid.")
        case .unsupportedField:
            return error(
                "UNSUPPORTED_FIELD",
                "Mail search field is not supported."
            )
        case .unsupportedValue:
            return error(
                "UNSUPPORTED_VALUE",
                "Mail search value is not supported."
            )
        case .requestTooLarge:
            return error(
                "REQUEST_TOO_LARGE",
                "Mail search request is too large."
            )
        case .invalidCursor:
            return error("INVALID_CURSOR", "Mail search cursor is invalid.")
        case .staleCursor:
            return error("STALE_CURSOR", "Mail search cursor is stale.")
        case .rebuilding:
            return error("SEARCH_REBUILDING", "Mail search index is rebuilding.")
        case .unavailable:
            return error("SEARCH_UNAVAILABLE", "Mail search is unavailable.")
        case .cancelled:
            return error("SEARCH_CANCELLED", "Mail search was cancelled.")
        }
    }

    private func serviceError(_ caughtError: Error) -> String {
        // A refusal the service explains (no Trash, not in Trash, and so on)
        // is shown as itself, as MCP does, not as an unavailable service.
        if let mailError = caughtError as? PlainpostError {
            return error(mailError.code, mailError.message)
        }
        guard let serviceError = caughtError as? PlainpostServiceClientError else {
            return error(
                "SERVICE_UNAVAILABLE",
                "PlainpostService is unavailable."
            )
        }
        let details = serviceErrorDetails(serviceError)
        return error(details.code, details.message)
    }

    private func serviceErrorDetails(
        _ serviceError: PlainpostServiceClientError
    ) -> (code: String, message: String) {
        switch serviceError {
        case .vaultLocked:
            return (
                "VAULT_LOCKED",
                "Plainpost is locked. Unlock it explicitly before retrying."
            )
        case .authorizationCancelled:
            return (
                "AUTHORIZATION_CANCELLED",
                "Plainpost vault authorization was cancelled."
            )
        case .authorizationFailed:
            return (
                "AUTHORIZATION_FAILED",
                "Plainpost vault authorization failed."
            )
        case .vaultKeyMissing:
            return (
                "VAULT_KEY_MISSING",
                "The Plainpost Vault Key is missing. Open Plainpost and choose Start Over with Saved Sign-ins."
            )
        case .vaultKeyAmbiguous:
            return (
                "VAULT_KEY_AMBIGUOUS",
                "More than one Plainpost Vault Key matches."
            )
        case .ciphertextInvalid:
            return (
                "VAULT_CIPHERTEXT_INVALID",
                "The Plainpost credential vault is corrupt or invalid."
            )
        case .unsupportedVaultVersion(let version):
            return (
                "VAULT_VERSION_UNSUPPORTED",
                "The Plainpost credential vault version \(version) is unsupported."
            )
        case .clientUnauthorized:
            return (
                "CLIENT_UNAUTHORIZED",
                "This Plainpost client is not authorized for that operation."
            )
        case .invalidRequest:
            return (
                "VALIDATION_FAILED",
                "PlainpostService rejected the request."
            )
        case .operationFailed:
            return (
                "OPERATION_FAILED",
                "PlainpostService could not complete the operation."
            )
        case .accountDeletionCleanupPending:
            return (
                "ACCOUNT_DELETION_CLEANUP_PENDING",
                "The account was deleted; Plainpost will retry local audit cleanup."
            )
        case .accountDeletionCompensationFailed:
            return (
                "ACCOUNT_DELETION_COMPENSATION_FAILED",
                "Account deletion failed and credential restoration also failed."
            )
        case .nodeSession:
            return (
                "CLIENT_UNAUTHORIZED",
                "This Plainpost client is not authorized for that operation."
            )
        case .mailActionRefused(let refusal):
            return ("VALIDATION_FAILED", refusal.message)
        case .aiProviderFailed(let failure):
            return ("AI_PROVIDER_FAILED", failure.message)
        case .microsoftSetupFailed(let failure):
            return ("VALIDATION_FAILED", failure.error.localizedDescription)
        case .appPasswordSwitchFailed(let failure):
            return ("VALIDATION_FAILED", failure.message)
        case .deliveryUncertain:
            return ("DELIVERY_UNCERTAIN", "Delivery is uncertain. Check Sent mail before taking further action.")
        case .calendarBusy:
            return ("OPERATION_FAILED", "Calendar changes are still being saved. Try again in a moment.")
        case .storeCorrupt:
            return ("STORE_CORRUPT", "Plainpost's mail storage is damaged. Reset Mail Storage in the Plainpost app.")
        case .serviceUnavailable, .timedOut:
            return (
                "SERVICE_UNAVAILABLE",
                "PlainpostService is unavailable."
            )
        }
    }

    private func vaultAvailabilityJSON(
        _ availability: PlainpostVaultStatus.Availability
    ) -> String {
        switch availability {
        case .locked:
            "locked"
        case .unlocked:
            "unlocked"
        case .keyMissing:
            "key_missing"
        case .keyAmbiguous:
            "key_ambiguous"
        case .ciphertextInvalid:
            "ciphertext_invalid"
        case .unsupportedVersion(let version):
            "unsupported_version_\(version)"
        }
    }

    private func error(_ code: String, _ message: String) -> String {
        encode(["ok": false, "error": ["code": code, "message": message]])
    }

    private func encode(_ object: Any) -> String {
        let data = try! JSONSerialization.data(withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
        return String(decoding: data, as: UTF8.self) + "\n"
    }

    private var sendRequestHelp: String {
        """
        plainpost send request --draft <draft-id> --agent <agent-id> [--reason <text>] [--json]
        plainpost send request --account <account-id> --to <address> --subject <text> --body-file <path> [--from <address>] --agent <agent-id> [--reason <text>] [--json]

        Creates a pending send request for a draft, through Plainpost Service. This command requires local user approval before SMTP delivery. It never sends email directly.

        Drafts and send requests are Plainpost Service's: plainpost draft create/update/delete and send request/status/cancel report success only once the service confirmed the change. When Plainpost Service isn't reachable they fail and nothing is changed. send cancel says cancelled only when the request is; one already being sent isn't.
        """
    }
}

private struct MailSearchCLIOptions {
    let query: String
    let accountIDs: [AccountID]
    let mailboxIDs: [MailboxID]
    let mode: MailSearchMode
    let limit: Int
    let cursor: MailSearchCursor?
    let json: Bool
}

private let mailSearchHelp = """
Usage:
  plainpost mail search QUERY [--mode conversations|messages]
      [--account ACCOUNT_ID]... [--mailbox MAILBOX_ID]...
      [--limit 1...100] [--cursor CURSOR] [--json]

Search is local and reads the cached Plainpost index. Use AND, OR, NOT, minus, and parentheses to combine or exclude expressions. Quote phrases that must stay together.

Conversations are returned by default. Use --mode messages for individual messages. The default limit is 50 and the maximum is 100.

Pass repeated --account or --mailbox options to narrow the scope. A scope accepts at most 64 unique account IDs and 256 unique mailbox IDs; every ID is limited to 256 UTF-8 bytes. Pass the returned next cursor unchanged to continue paging. Cursors contain authenticated request and scope fingerprints rather than raw scope IDs and expire after 24 hours. If the index changes, a stale cursor must be replaced by starting the search again without --cursor.

QUERY may be empty only when at least one --account or --mailbox scope is present; that returns every non-trash message in the selected structural scope.

Start with people, subject, date, state, or mailbox filters before issuing a very broad body query.

\(MailSearchFieldRegistry.cliGuide)

Examples:
  plainpost mail search 'from:alice is:unread after:2026-07-01'
  plainpost mail search '(subject:budget OR filename:forecast) with:documents' --json
  plainpost mail search 'participants:"Alex Rivera"' --mode messages --limit 25
  plainpost mail search '' --account acc_personal --json
""" + "\n"

private enum MCPMailSearchInvocationError: Error {
    case invalidArguments
    case search(MailSearchError)

    var jsonRPCCode: Int {
        switch self {
        case .invalidArguments:
            -32602
        case .search(let error):
            switch error {
            case .invalidQuery, .unsupportedField, .unsupportedValue, .requestTooLarge,
                 .invalidCursor, .staleCursor:
                -32602
            case .rebuilding:
                -32001
            case .unavailable:
                -32002
            case .cancelled:
                -32800
            }
        }
    }

    var safeMessage: String {
        switch self {
        case .invalidArguments:
            "Invalid email.search arguments."
        case .search(let error):
            switch error {
            case .invalidQuery:
                "Mail search query is invalid."
            case .unsupportedField:
                "Mail search field is not supported."
            case .unsupportedValue:
                "Mail search value is not supported."
            case .requestTooLarge:
                "Mail search request is too large."
            case .invalidCursor:
                "Mail search cursor is invalid."
            case .staleCursor:
                "Mail search cursor is stale."
            case .rebuilding:
                "Mail search index is rebuilding."
            case .unavailable:
                "Mail search is unavailable."
            case .cancelled:
                "Mail search was cancelled."
            }
        }
    }
}

private extension PlainpostError {
    var code: String {
        switch self {
        case .permissionDenied:
            "PERMISSION_DENIED"
        case .validationFailed:
            "VALIDATION_FAILED"
        case .notFound:
            "MESSAGE_NOT_FOUND"
        }
    }

    var message: String {
        switch self {
        case .permissionDenied(let message), .validationFailed(let message), .notFound(let message):
            message
        }
    }
}

