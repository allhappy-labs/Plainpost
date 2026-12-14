import Foundation
import PlainpostCore
import PlainpostSecrets
import PlainpostServiceIPC

public typealias PlainpostForegroundOperationHandler =
    @Sendable (PlainpostForegroundOperation) async throws -> PlainpostForegroundOperationResult
public typealias PlainpostBackgroundJobHandler =
    @Sendable () async throws -> PlainpostBackgroundJobResult
public typealias PlainpostDraftSyncHandler =
    @Sendable (String, String) async throws -> PlainpostDraftSyncResult
/// The core channel (Spec A5, P4-f2): one admitted core-api-v1 request envelope for the service's writer core
/// (`submit` false: `call`), answering the core's response envelope. The composition passes its writer core's
/// raw round trip; a thrown error is a transport failure (a core refusal is a response).
/// Reset Mail Storage on the service's writer core (R4-F4; `MailStorageReset` in the composition).
/// `force`: Reset anyway (the core's `ResetStore{force}`, phase 7 decision 6).
public typealias PlainpostMailStorageResetHandler = @Sendable (_ force: Bool) async throws -> Void

public typealias PlainpostCoreRequestHandler =
    @Sendable (_ envelope: Data, _ submit: Bool) async throws -> Data

/// The service's Node routes as seen by the XPC listener: the app's Node session requests go through the writer
/// core's lane (P6-h2). The composition maps lane failures to `PlainpostServiceClientError.nodeSession`.
public struct PlainpostNodeSessionHandlers: Sendable {
    public let perform: @Sendable (PlainpostNodeSessionRequest) async throws -> PlainpostNodeSessionResponse
    /// The Mac's accounts on its Sync Node; nil refuses every account command.
    public let accounts: (@Sendable (PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply)?
    /// The Mac's Node-account trust actions; nil refuses every trust command.
    public let trust: (@Sendable (PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply)?

    public init(
        perform: @escaping @Sendable (PlainpostNodeSessionRequest) async throws -> PlainpostNodeSessionResponse,
        accounts: (@Sendable (PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply)? = nil,
        trust: (@Sendable (PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply)? = nil
    ) {
        self.perform = perform
        self.accounts = accounts
        self.trust = trust
    }
}

public final class PlainpostServiceListener:
    NSObject,
    NSXPCListenerDelegate
{
    private let lifecycleCoordinator:
        PlainpostServiceLifecycleCoordinator
    private let performForegroundOperation: PlainpostForegroundOperationHandler?
    private let processBackgroundJobs: PlainpostBackgroundJobHandler?
    private let syncDraftToServer: PlainpostDraftSyncHandler?
    private let nodeSession: PlainpostNodeSessionHandlers?
    private let performCoreRequest: PlainpostCoreRequestHandler?
    /// Where the app's Node attachment downloads may land (`PlainpostCoreRequestPolicy.nodeAttachmentsDirectory`);
    /// nil refuses every `NodeAttachmentFetch`.
    private let nodeAttachmentsDirectory: URL?
    /// This Mac's Node account, stamped on the app's Node traffic over the core channel (P6-h2); nil leaves it.
    private let nodeAccountID: (@Sendable () -> String?)?
    /// Every live membership's Node account (#76): app traffic that names one keeps it, else it gets `nodeAccountID`.
    private let liveNodeAccountIDs: (@Sendable () -> Set<String>)?
    private let resetMailStorage: PlainpostMailStorageResetHandler?
    private let capabilityForConnection: @Sendable (NSXPCConnection) -> PlainpostClientCapability?
    /// Captured when the service starts, so a reinstall that replaces the
    /// files underneath it cannot make a stale process look current.
    private let serviceIdentity = PlainpostServiceBuildIdentity.of(bundleURL: Bundle.main.bundleURL)

    public init(
        lifecycleCoordinator: PlainpostServiceLifecycleCoordinator,
        performForegroundOperation: PlainpostForegroundOperationHandler? = nil,
        processBackgroundJobs: PlainpostBackgroundJobHandler? = nil,
        syncDraftToServer: PlainpostDraftSyncHandler? = nil,
        nodeSession: PlainpostNodeSessionHandlers? = nil,
        performCoreRequest: PlainpostCoreRequestHandler? = nil,
        nodeAttachmentsDirectory: URL? = nil,
        nodeAccountID: (@Sendable () -> String?)? = nil,
        liveNodeAccountIDs: (@Sendable () -> Set<String>)? = nil,
        resetMailStorage: PlainpostMailStorageResetHandler? = nil
    ) {
        let validator = PlainpostClientValidator()
        self.nodeAccountID = nodeAccountID
        self.liveNodeAccountIDs = liveNodeAccountIDs
        self.performCoreRequest = performCoreRequest
        self.nodeAttachmentsDirectory = nodeAttachmentsDirectory
        self.resetMailStorage = resetMailStorage
        self.lifecycleCoordinator = lifecycleCoordinator
        self.performForegroundOperation = performForegroundOperation
        self.processBackgroundJobs = processBackgroundJobs
        self.syncDraftToServer = syncDraftToServer
        self.nodeSession = nodeSession
        capabilityForConnection = { validator.capability(for: $0) }
    }

    init(
        lifecycleCoordinator: PlainpostServiceLifecycleCoordinator,
        performForegroundOperation: PlainpostForegroundOperationHandler? = nil,
        processBackgroundJobs: PlainpostBackgroundJobHandler? = nil,
        syncDraftToServer: PlainpostDraftSyncHandler? = nil,
        nodeSession: PlainpostNodeSessionHandlers? = nil,
        performCoreRequest: PlainpostCoreRequestHandler? = nil,
        nodeAttachmentsDirectory: URL? = nil,
        nodeAccountID: (@Sendable () -> String?)? = nil,
        liveNodeAccountIDs: (@Sendable () -> Set<String>)? = nil,
        resetMailStorage: PlainpostMailStorageResetHandler? = nil,
        capabilityForConnection: @escaping @Sendable (NSXPCConnection) -> PlainpostClientCapability?
    ) {
        self.nodeAccountID = nodeAccountID
        self.liveNodeAccountIDs = liveNodeAccountIDs
        self.performCoreRequest = performCoreRequest
        self.nodeAttachmentsDirectory = nodeAttachmentsDirectory
        self.resetMailStorage = resetMailStorage
        self.lifecycleCoordinator = lifecycleCoordinator
        self.performForegroundOperation = performForegroundOperation
        self.processBackgroundJobs = processBackgroundJobs
        self.syncDraftToServer = syncDraftToServer
        self.nodeSession = nodeSession
        self.capabilityForConnection = capabilityForConnection
    }

    func exportedService(
        for capability: PlainpostClientCapability
    ) -> PlainpostServiceExport {
        PlainpostServiceExport(
            capability: capability, lifecycleCoordinator: lifecycleCoordinator,
            performForegroundOperation: performForegroundOperation,
            processBackgroundJobs: processBackgroundJobs,
            syncDraftToServer: syncDraftToServer,
            nodeSession: nodeSession,
            performCoreRequest: performCoreRequest,
            nodeAttachmentsDirectory: nodeAttachmentsDirectory,
            nodeAccountID: nodeAccountID,
            liveNodeAccountIDs: liveNodeAccountIDs,
            resetMailStorage: resetMailStorage,
            serviceIdentity: serviceIdentity)
    }

    public func listener(
        _ listener: NSXPCListener,
        shouldAcceptNewConnection connection: NSXPCConnection
    ) -> Bool {
        guard let capability = capabilityForConnection(connection) else {
            connection.invalidate()
            return false
        }
        let export = exportedService(for: capability)
        connection.exportedInterface = PlainpostServiceXPCInterface.make()
        connection.exportedObject = export
        // A connection that goes away cancels its tagged core requests: nobody waits for their answers (P6-u4).
        connection.invalidationHandler = { [weak export] in export?.cancelAllCoreOperations() }
        connection.activate()
        return true
    }
}

final class PlainpostServiceExport:
    NSObject,
    PlainpostServiceXPCProtocol,
    @unchecked Sendable
{
    private let capability: PlainpostClientCapability
    private let lifecycleCoordinator:
        PlainpostServiceLifecycleCoordinator
    private let performForegroundOperation: PlainpostForegroundOperationHandler?
    private let processBackgroundJobs: PlainpostBackgroundJobHandler?
    private let syncDraftToServer: PlainpostDraftSyncHandler?
    private let nodeSession: PlainpostNodeSessionHandlers?
    private let performCoreRequest: PlainpostCoreRequestHandler?
    /// Where the app's Node attachment downloads may land (`PlainpostCoreRequestPolicy.nodeAttachmentsDirectory`);
    /// nil refuses every `NodeAttachmentFetch`.
    private let nodeAttachmentsDirectory: URL?
    private let nodeAccountID: (@Sendable () -> String?)?
    /// Every live membership's Node account (#76): app traffic that names one keeps it, else it gets `nodeAccountID`.
    private let liveNodeAccountIDs: (@Sendable () -> Set<String>)?
    private let resetMailStorage: PlainpostMailStorageResetHandler?
    private let serviceIdentity: PlainpostServiceBuildIdentity?
    /// This connection's tagged core requests (P6-u4): one export per connection, so never another's.
    private let coreOperations = PlainpostCoreOperations()

    init(
        capability: PlainpostClientCapability,
        lifecycleCoordinator: PlainpostServiceLifecycleCoordinator,
        performForegroundOperation: PlainpostForegroundOperationHandler?,
        processBackgroundJobs: PlainpostBackgroundJobHandler?,
        syncDraftToServer: PlainpostDraftSyncHandler?,
        nodeSession: PlainpostNodeSessionHandlers?,
        performCoreRequest: PlainpostCoreRequestHandler?,
        nodeAttachmentsDirectory: URL?,
        nodeAccountID: (@Sendable () -> String?)?,
        liveNodeAccountIDs: (@Sendable () -> Set<String>)?,
        resetMailStorage: PlainpostMailStorageResetHandler?,
        serviceIdentity: PlainpostServiceBuildIdentity?
    ) {
        self.nodeAccountID = nodeAccountID
        self.liveNodeAccountIDs = liveNodeAccountIDs
        self.serviceIdentity = serviceIdentity
        self.resetMailStorage = resetMailStorage
        self.performCoreRequest = performCoreRequest
        self.nodeAttachmentsDirectory = nodeAttachmentsDirectory
        self.capability = capability
        self.lifecycleCoordinator = lifecycleCoordinator
        self.performForegroundOperation = performForegroundOperation
        self.processBackgroundJobs = processBackgroundJobs
        self.syncDraftToServer = syncDraftToServer
        self.nodeSession = nodeSession
    }

    func status(
        reply: @escaping (
            PlainpostVaultStatusDTO?,
            PlainpostXPCErrorDTO?
        ) -> Void
    ) {
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                let status = try await lifecycleCoordinator.status()
                reply.value(
                    PlainpostServiceErrorMapper.dto(from: status),
                    nil
                )
            } catch {
                reply.value(
                    nil,
                    PlainpostServiceErrorMapper.dto(from: error)
                )
            }
        }
    }

    func unlock(
        reason: String,
        reply: @escaping (PlainpostXPCErrorDTO?) -> Void
    ) {
        guard capability == .app || capability == .cli else {
            reply(
                PlainpostServiceErrorMapper.dto(
                    from: CredentialVaultError.locked
                )
            )
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                try await lifecycleCoordinator.unlock(
                    prompt: reason,
                    capability: capability
                )
                reply.value(nil)
            } catch {
                reply.value(PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    func lock(reply: @escaping (PlainpostXPCErrorDTO?) -> Void) {
        guard capability == .app || capability == .cli else {
            reply(
                PlainpostServiceErrorMapper.dto(
                    from: CredentialVaultError.clientUnauthorized
                )
            )
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            await lifecycleCoordinator.lock()
            reply.value(nil)
        }
    }

    func processBackgroundJobs(
        reply: @escaping (
            PlainpostBackgroundJobResultDTO?,
            PlainpostXPCErrorDTO?
        ) -> Void
    ) {
        guard capability == .agent else {
            reply(
                nil,
                PlainpostServiceErrorMapper.dto(
                    from: CredentialVaultError.clientUnauthorized
                )
            )
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                try await requireUnlockedVault()
                guard let processBackgroundJobs else {
                    throw PlainpostServiceClientError.operationFailed
                }
                reply.value(
                    try await processBackgroundJobs().dto(),
                    nil
                )
            } catch {
                reply.value(
                    nil,
                    PlainpostServiceErrorMapper.dto(from: error)
                )
            }
        }
    }

    func syncDraftToServer(
        _ request: PlainpostDraftSyncRequestDTO,
        reply: @escaping (
            PlainpostDraftSyncResultDTO?,
            PlainpostXPCErrorDTO?
        ) -> Void
    ) {
        guard capability == .cli else {
            reply(
                nil,
                PlainpostServiceErrorMapper.dto(
                    from: CredentialVaultError.clientUnauthorized
                )
            )
            return
        }
        guard request.schemaVersion == 1,
              Self.isValidStableID(request.draftID),
              Self.isValidStableID(request.mailbox)
        else {
            reply(
                nil,
                PlainpostServiceErrorMapper.dto(
                    from: PlainpostServiceClientError.invalidRequest
                )
            )
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                try await requireUnlockedVault()
                guard let syncDraftToServer else {
                    throw PlainpostServiceClientError.operationFailed
                }
                let result = try await syncDraftToServer(
                    request.draftID,
                    request.mailbox
                )
                guard result.draftID == request.draftID else {
                    throw PlainpostServiceClientError.operationFailed
                }
                reply.value(try result.dto(), nil)
            } catch {
                reply.value(
                    nil,
                    PlainpostServiceErrorMapper.dto(from: error)
                )
            }
        }
    }

    func performForegroundOperation(
        _ request: PlainpostForegroundOperationRequestDTO,
        reply: @escaping (PlainpostForegroundOperationResultDTO?, PlainpostXPCErrorDTO?) -> Void
    ) {
        let operation: PlainpostForegroundOperation
        do {
            operation = try PlainpostForegroundOperation(
                requestDTO: request
            )
        } catch {
            reply(
                nil,
                PlainpostServiceErrorMapper.dto(
                    from: PlainpostServiceClientError.invalidRequest
                )
            )
            return
        }
        guard Self.allows(operation, for: capability) else {
            reply(
                nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                let status = try await lifecycleCoordinator.status()
                guard status.availability == .unlocked else {
                    reply.value(
                        nil,
                        PlainpostServiceErrorMapper.dto(from: Self.error(for: status.availability)))
                    return
                }
                guard let performForegroundOperation else {
                    throw PlainpostServiceClientError.operationFailed
                }
                let result = try await performForegroundOperation(operation)
                guard result.isSemanticallyCorrelated(with: operation) else {
                    throw PlainpostServiceClientError.operationFailed
                }
                reply.value(try result.responseDTO(), nil)
            } catch { reply.value(nil, PlainpostServiceErrorMapper.dto(from: error)) }
        }
    }

    /// Node session calls need no unlocked vault: the broker signs with the
    /// shared device identity and never reads vault-held credentials.
    func performNodeSessionRequest(
        _ requestDTO: PlainpostNodeSessionRequestDTO,
        reply: @escaping (PlainpostNodeSessionResponseDTO?, PlainpostXPCErrorDTO?) -> Void
    ) {
        guard PlainpostClientValidator.permits(.performNodeSessionRequest, for: capability) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        let request: PlainpostNodeSessionRequest
        do {
            request = try PlainpostNodeSessionRequest(dto: requestDTO)
        } catch {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.invalidRequest))
            return
        }
        guard let nodeSession else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.nodeSession(.unavailable)))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                let response = try await nodeSession.perform(request)
                reply.value(try response.dto(), nil)
            } catch {
                reply.value(nil, PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    /// The Mac's accounts on its Sync Node (app only). A move reads the vault and fails
    /// while it's locked; the other commands need no unlocked vault.
    func performNodeAccountCommand(_ command: Data, reply: @escaping (Data?, PlainpostXPCErrorDTO?) -> Void) {
        guard PlainpostClientValidator.permits(.performNodeAccountCommand, for: capability) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        guard let accounts = nodeSession?.accounts,
              let decoded = try? PlainpostNodeAccountCommand.decode(command) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.operationFailed))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                reply.value(try await accounts(decoded).encoded(), nil)
            } catch {
                reply.value(nil, PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    /// One write for the service's writer core (app only, P4-f2). The policy admits only the app's write
    /// commands, in their own mode, within the size bounds (`PlainpostCoreRequestPolicy`); a service without a
    /// writer core answers "unavailable". The core's answer, refusals included, goes back as its response
    /// envelope, bounded too.
    func performCoreRequest(_ envelope: Data, submit: Bool, reply: @escaping (Data?, PlainpostXPCErrorDTO?) -> Void) {
        guard let run = admittedCoreRequest(envelope, submit: submit, reply: reply) else { return }
        Task { await run() }
    }

    /// `performCoreRequest` tagged with this connection's `operationID` (P6-u4): the running request is kept in this
    /// connection's operations until it answers, so `cancelCoreRequest` can cancel it. Its task's cancellation reaches
    /// the writer core's submit (`PlainpostCore.submitRaw`: `CancelSubmit`), which ends the page and its lane wait.
    func performCoreRequest(
        _ envelope: Data, submit: Bool, operationID: UInt64, reply: @escaping (Data?, PlainpostXPCErrorDTO?) -> Void
    ) {
        let refusal = UnsafeServiceReply(reply)
        guard let run = admittedCoreRequest(envelope, submit: submit, reply: reply) else { return }
        guard coreOperations.start(operationID, run) else {
            refusal.value(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.operationFailed))
            return
        }
    }

    /// Cancels this connection's tagged core request (app only, P6-u4); unknown and finished IDs are a no-op.
    func cancelCoreRequest(operationID: UInt64) {
        guard PlainpostClientValidator.permits(.cancelCoreRequest, for: capability) else { return }
        coreOperations.cancel(operationID)
    }

    /// The connection went away: its tagged core requests have nobody to answer (P6-u4).
    func cancelAllCoreOperations() {
        coreOperations.cancelAll()
    }

    /// How many tagged core requests this connection is running (tests).
    var runningCoreOperationCount: Int { coreOperations.count }

    /// The admitted request's run, which answers `reply`; nil when it was refused (and answered).
    private func admittedCoreRequest(
        _ envelope: Data, submit: Bool, reply: @escaping (Data?, PlainpostXPCErrorDTO?) -> Void
    ) -> (@Sendable () async -> Void)? {
        guard PlainpostClientValidator.permits(.performCoreRequest, for: capability) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return nil
        }
        let admitted: Data
        do {
            // Re-encoded from what the policy checked, never the app's bytes; a Node proxy is the app's whatever its
            // payload says, an attachment lands only in the Node attachments directory (P6-h0; decision 3).
            admitted = try PlainpostCoreRequestPolicy.forwardedEnvelope(
                envelope, mode: submit ? .submit : .call, nodeAttachmentsDirectory: nodeAttachmentsDirectory,
                nodeAccountID: nodeAccountID?(), liveNodeAccountIDs: liveNodeAccountIDs?() ?? [], capability: capability)
        } catch {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.invalidRequest))
            return nil
        }
        guard let performCoreRequest else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.serviceUnavailable))
            return nil
        }
        let reply = UnsafeServiceReply(reply)
        let signedGrant = PlainpostCoreRequestPolicy.signedGrant(in: admitted)
        return {
            do {
                if let signedGrant {
                    // A grant binds its kind of client (Local API review N4): an MCP grant signs only as MCP, a
                    // browser grant only as the extension. Read before the core runs anything; fail closed.
                    guard try await Self.grantsLet(signedGrant, read: performCoreRequest) else {
                        reply.value(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.invalidRequest))
                        return
                    }
                }
                let response = try await performCoreRequest(admitted, submit)
                guard !response.isEmpty, response.count <= PlainpostCoreRequestPolicy.maximumResponseSize else {
                    reply.value(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.operationFailed))
                    return
                }
                reply.value(response, nil)
            } catch {
                reply.value(nil, PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    /// Whether the core's grants let `signed`'s actor sign under its grant (`PlainpostCoreRequestPolicy.signedGrantMatches`).
    /// Grants that can't be read refuse.
    private static func grantsLet(
        _ signed: (grantID: String, kind: AgentClientKind?), read: PlainpostCoreRequestHandler
    ) async throws -> Bool {
        let response = try await read(try PlainpostCoreRequestPolicy.agentGrantsRead(), false)
        guard let matches = PlainpostCoreRequestPolicy.signedGrantMatches(
            signed.grantID, kind: signed.kind, grantsResponse: response) else {
            throw PlainpostServiceClientError.operationFailed
        }
        return matches
    }

    /// A trust action on the Mac's Node account (app only). It needs no unlocked vault: the
    /// trust state and the Node session live in the shared Keychain group.
    func performNodeTrustCommand(_ command: Data, reply: @escaping (Data?, PlainpostXPCErrorDTO?) -> Void) {
        guard PlainpostClientValidator.permits(.performNodeTrustCommand, for: capability) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        guard let trust = nodeSession?.trust,
              let decoded = try? PlainpostNodeTrustCommand.decode(command) else {
            reply(nil, PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.operationFailed))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                reply.value(try await trust(decoded).encoded(), nil)
            } catch {
                reply.value(nil, PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    /// The service bundle path and build stamp only: no account, vault or
    /// user data. Needs no unlocked vault; only the app may read it.
    func serviceIdentity(reply: @escaping (String?, String?, PlainpostXPCErrorDTO?) -> Void) {
        guard PlainpostClientValidator.permits(.serviceIdentity, for: capability) else {
            reply(nil, nil, PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        reply(serviceIdentity?.bundlePath, serviceIdentity?.buildStamp, nil)
    }

    func startOverAfterVaultKeyLoss(
        reason: String,
        reply: @escaping (PlainpostXPCErrorDTO?) -> Void
    ) {
        guard PlainpostClientValidator.permits(.startOverAfterVaultKeyLoss, for: capability) else {
            reply(PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                try await lifecycleCoordinator.startOverAfterVaultKeyLoss(
                    prompt: reason,
                    capability: capability
                )
                reply.value(nil)
            } catch {
                reply.value(PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    /// Needs no unlocked vault: a core that didn't open, or a storage update that is blocked, shows
    /// before any unlock. Only the app may ask.
    func resetMailStorage(reply: @escaping (PlainpostXPCErrorDTO?) -> Void) {
        runMailStorageReset(.resetMailStorage, force: false, reply: reply)
    }

    /// Reset anyway (phase 7 decision 6): the same reset with the core's `force`. Only the app may ask.
    func resetMailStorageAnyway(reply: @escaping (PlainpostXPCErrorDTO?) -> Void) {
        runMailStorageReset(.resetMailStorageAnyway, force: true, reply: reply)
    }

    private func runMailStorageReset(_ method: PlainpostServiceMethod, force: Bool, reply: @escaping (PlainpostXPCErrorDTO?) -> Void) {
        guard PlainpostClientValidator.permits(method, for: capability) else {
            reply(PlainpostServiceErrorMapper.dto(from: CredentialVaultError.clientUnauthorized))
            return
        }
        guard let resetMailStorage else {
            reply(PlainpostServiceErrorMapper.dto(from: PlainpostServiceClientError.serviceUnavailable))
            return
        }
        let reply = UnsafeServiceReply(reply)
        Task {
            do {
                try await resetMailStorage(force)
                reply.value(nil)
            } catch {
                reply.value(PlainpostServiceErrorMapper.dto(from: error))
            }
        }
    }

    private func requireUnlockedVault() async throws {
        let status = try await lifecycleCoordinator.status()
        guard status.availability == .unlocked else {
            throw Self.error(for: status.availability)
        }
    }

    /// Whether `capability` may run `operation`. Only the app erases mail and changes read state through a service
    /// operation (issue #19; agent-actions slice 8): the CLI's mail changes, its MCP server's included, are
    /// `PerformAction`s on the core channel, so no mail operation is the CLI's.
    static func allows(
        _ operation: PlainpostForegroundOperation,
        for capability: PlainpostClientCapability
    ) -> Bool {
        allows(operation.kind, for: capability)
    }

    private static func allows(
        _ kind: PlainpostForegroundOperationKind,
        for capability: PlainpostClientCapability
    ) -> Bool {
        if capability == .app {
            return true
        }
        guard capability == .cli else {
            return false
        }
        switch kind {
        case .inboxSync, .historicalSync,
             .accountAdd, .accountTest, .replaceAccountCredentials:
            return true
        case .archive, .delete, .markRead, .markUnread, .addLabel, .removeLabel,
             .AI, .translateMessage, .approveSend, .denySend,
             .deliverDirectDraft, .deliverBrowserReply, .deleteAccount,
             .googleAccountAdd, .replaceGoogleAccountCredential, .uploadNodeDraft,
             .labelCommand, .journalArchiveBatch, .dispatchArchiveBatch,
             .microsoftAccountAdd, .replaceMicrosoftAccountCredential, .switchGoogleAccountToAppPassword:
            return false
        @unknown default:
            return false
        }
    }

    private static func isValidStableID(_ value: String) -> Bool {
        !value.isEmpty
            && value.utf8.count <= 1_024
            && value == value.trimmingCharacters(
                in: .whitespacesAndNewlines
            )
            && value.unicodeScalars.allSatisfy {
                !CharacterSet.controlCharacters.contains($0)
            }
    }

    private static func error(for availability: PlainpostVaultStatus.Availability)
        -> CredentialVaultError
    {
        switch availability {
        case .locked:
            return .locked
        case .unlocked:
            preconditionFailure("Unlocked availability has no vault error")
        case .keyMissing:
            return .keyMissing
        case .keyAmbiguous:
            return .keyAmbiguous
        case .ciphertextInvalid:
            return .ciphertextInvalid
        case let .unsupportedVersion(version):
            return .unsupportedVersion(version)
        }
    }
}

private struct UnsafeServiceReply<Value>: @unchecked Sendable {
    let value: Value

    init(_ value: Value) {
        self.value = value
    }
}

/// One connection's tagged core requests (P6-u4): operation ID → its running task, until it answers. Bounded, so an
/// app can't pile up abandoned requests on the writer core's lane through one connection.
final class PlainpostCoreOperations: @unchecked Sendable {
    /// More than the app runs at once (a search page per window); past it a tagged request is refused.
    static let limit = 32

    private let lock = NSLock()
    private var running: [UInt64: (token: UUID, task: Task<Void, Never>)] = [:]

    var count: Int { lock.withLock { running.count } }

    /// Starts `run` as `operationID`'s task; false (nothing runs) when that ID is already running or the bound is met.
    func start(_ operationID: UInt64, _ run: @escaping @Sendable () async -> Void) -> Bool {
        lock.withLock {
            guard running[operationID] == nil, running.count < Self.limit else { return false }
            let token = UUID()
            // The task removes itself under the lock, so never before it is recorded here.
            let task = Task { [weak self] in
                await run()
                self?.finish(operationID, token: token)
            }
            running[operationID] = (token, task)
            return true
        }
    }

    func cancel(_ operationID: UInt64) {
        lock.withLock { running[operationID]?.task }?.cancel()
    }

    func cancelAll() {
        for task in lock.withLock({ running.values.map(\.task) }) { task.cancel() }
    }

    private func finish(_ operationID: UInt64, token: UUID) {
        lock.withLock {
            if running[operationID]?.token == token { running.removeValue(forKey: operationID) }
        }
    }
}
