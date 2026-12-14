@_exported import PlainpostXPCObjC
import PlainpostCore

public struct PlainpostVaultStatus: Equatable, Sendable {
    public enum Availability: Equatable, Sendable {
        case locked
        case unlocked
        case keyMissing
        case keyAmbiguous
        case ciphertextInvalid
        case unsupportedVersion(Int)
    }

    public let availability: Availability
    public let matchingKeyItemCount: Int

    public init(
        availability: Availability,
        matchingKeyItemCount: Int
    ) {
        self.availability = availability
        self.matchingKeyItemCount = matchingKeyItemCount
    }

    public init(dto: PlainpostVaultStatusDTO) throws {
        switch dto.availability {
        case .locked:
            availability = .locked
        case .unlocked:
            availability = .unlocked
        case .keyMissing:
            availability = .keyMissing
        case .keyAmbiguous:
            availability = .keyAmbiguous
        case .ciphertextInvalid:
            availability = .ciphertextInvalid
        case .unsupportedVersion:
            availability = .unsupportedVersion(dto.detail)
        @unknown default:
            throw PlainpostServiceClientError.serviceUnavailable
        }
        matchingKeyItemCount = dto.matchingKeyItemCount
    }
}

extension PlainpostServiceClientError: MailActionFailureDescribing {
    /// What the Mac app tells the person when its service failed a mail action this way.
    public var mailActionFailureKind: MailActionFailureKind? {
        switch self {
        case .timedOut: return .timedOut
        case .nodeSession(let failure):
            switch failure {
            case .unavailable, .transportFailure: return .nodeUnreachable
            // Sent, and maybe applied: never "couldn't reach".
            case .transportFailureAfterDispatch, .transportCancellationAfterDispatch, .applicationResultUncertain:
                return .mayHaveGoneThrough
            default: return nil
            }
        case .mailActionRefused(let refusal):
            return refusal.failureKind
        default: return nil
        }
    }

    public var mailActionDiagnosticCode: String { "\(self)" }
}

public enum PlainpostServiceClientError: Error, Equatable, Sendable {
    case vaultLocked
    case authorizationCancelled
    case authorizationFailed
    case vaultKeyMissing
    case vaultKeyAmbiguous
    case ciphertextInvalid
    case unsupportedVaultVersion(Int)
    case clientUnauthorized
    case serviceUnavailable
    case timedOut
    case invalidRequest
    case operationFailed
    case accountDeletionCleanupPending
    case accountDeletionCompensationFailed
    case nodeSession(PlainpostNodeSessionFailure)
    /// An archive or delete the service refused, with its reason.
    case mailActionRefused(MailActionRefusal)
    /// An AI request the provider refused or failed, with its reason.
    case aiProviderFailed(AIProviderFailure)
    /// Microsoft sign-in or setup the service refused, with its reason.
    case microsoftSetupFailed(MicrosoftSetupFailure)
    /// "Use an App Password" the service refused, with its reason.
    case appPasswordSwitchFailed(GoogleAppPasswordSwitchFailure)
    /// A send that may have gone out (the core's `sendUncertain`, `sentNotRecorded` or
    /// `alreadySubmitted`): the composer shows it as uncertain, never as failed (R4 M2).
    case deliveryUncertain
    /// Reset Mail Storage found calendar writes still under way and changed nothing (`MailStorageCalendarBusy`):
    /// the app offers Reset anyway (phase 7 decision 6).
    case calendarBusy
    /// The service's core found its mail storage damaged (`store_corrupt`, `MailStorageDamaged`; STO-5): the app
    /// offers Reset Mail Storage.
    case storeCorrupt

    /// `operationFailed`'s detail for `deliveryUncertain` (apart from the refusal, AI and
    /// Microsoft details).
    public static let deliveryUncertainDetail = 301
    /// `operationFailed`'s detail for `calendarBusy`.
    public static let calendarBusyDetail = 302
    /// `operationFailed`'s detail for `storeCorrupt`.
    public static let storeCorruptDetail = 303

    public init(dto: PlainpostXPCErrorDTO) {
        switch dto.code {
        case .vaultLocked:
            self = .vaultLocked
        case .authorizationCancelled:
            self = .authorizationCancelled
        case .authorizationFailed:
            self = .authorizationFailed
        case .vaultKeyMissing:
            self = .vaultKeyMissing
        case .vaultKeyAmbiguous:
            self = .vaultKeyAmbiguous
        case .ciphertextInvalid:
            self = .ciphertextInvalid
        case .unsupportedVaultVersion:
            self = .unsupportedVaultVersion(dto.detail)
        case .clientUnauthorized:
            self = .clientUnauthorized
        case .invalidRequest:
            self = .invalidRequest
        case .operationFailed:
            if dto.detail == Self.deliveryUncertainDetail {
                self = .deliveryUncertain
            } else if dto.detail == Self.calendarBusyDetail {
                self = .calendarBusy
            } else if dto.detail == Self.storeCorruptDetail {
                self = .storeCorrupt
                // The app's damaged-storage prompt follows its service's cores too.
                MailStorageDamageMonitor.shared.report()
            } else if let refusal = MailActionRefusal(rawValue: dto.detail) {
                self = .mailActionRefused(refusal)
            } else if let failure = AIProviderFailure(rawValue: dto.detail) {
                self = .aiProviderFailed(failure)
            } else if let failure = MicrosoftSetupFailure(rawValue: dto.detail) {
                self = .microsoftSetupFailed(failure)
            } else if let failure = GoogleAppPasswordSwitchFailure(rawValue: dto.detail) {
                self = .appPasswordSwitchFailed(failure)
            } else {
                self = .operationFailed
            }
        case .accountDeletionCleanupPending:
            self = .accountDeletionCleanupPending
        case .accountDeletionCompensationFailed:
            self = .accountDeletionCompensationFailed
        case .nodeSessionFailed:
            self = .nodeSession(PlainpostNodeSessionFailure(rawValue: dto.detail) ?? .unavailable)
        @unknown default:
            self = .operationFailed
        }
    }
}

public struct PlainpostBackgroundJobResult: Equatable, Sendable {
    public let recoveredJobCount: Int
    public let processedJobCount: Int

    public init(recoveredJobCount: Int, processedJobCount: Int) {
        self.recoveredJobCount = recoveredJobCount
        self.processedJobCount = processedJobCount
    }

    init(dto: PlainpostBackgroundJobResultDTO) throws {
        guard dto.schemaVersion == 1,
              dto.recoveredJobCount >= 0,
              dto.processedJobCount >= 0
        else {
            throw PlainpostServiceClientError.serviceUnavailable
        }
        recoveredJobCount = dto.recoveredJobCount
        processedJobCount = dto.processedJobCount
    }

    public func dto() throws -> PlainpostBackgroundJobResultDTO {
        guard let result = PlainpostBackgroundJobResultDTO(
            schemaVersion: 1,
            recoveredJobCount: recoveredJobCount,
            processedJobCount: processedJobCount
        ) else {
            throw PlainpostServiceClientError.operationFailed
        }
        return result
    }
}

public struct PlainpostDraftSyncResult: Equatable, Sendable {
    public let draftID: String
    public let mailbox: String
    public let serverDraftUID: Int?

    public init(
        draftID: String,
        mailbox: String,
        serverDraftUID: Int?
    ) {
        self.draftID = draftID
        self.mailbox = mailbox
        self.serverDraftUID = serverDraftUID
    }

    init(dto: PlainpostDraftSyncResultDTO) throws {
        guard dto.schemaVersion == 1 else {
            throw PlainpostServiceClientError.serviceUnavailable
        }
        draftID = dto.draftID
        mailbox = dto.mailbox
        serverDraftUID = dto.serverDraftUID == 0
            ? nil
            : dto.serverDraftUID
    }

    public func dto() throws -> PlainpostDraftSyncResultDTO {
        guard let result = PlainpostDraftSyncResultDTO(
            schemaVersion: 1,
            draftID: draftID,
            mailbox: mailbox,
            serverDraftUID: serverDraftUID ?? 0
        ) else {
            throw PlainpostServiceClientError.operationFailed
        }
        return result
    }
}

public protocol PlainpostServiceClientProtocol: Sendable {
    func status() async throws -> PlainpostVaultStatus
    func unlock(reason: String) async throws
    /// "Start Over with Saved Sign-ins" (app only): archives the saved
    /// sign-ins a lost vault key can no longer open, then unlocks a fresh
    /// vault. The service refuses unless the key is missing.
    func startOverAfterVaultKeyLoss(reason: String) async throws
    /// Reset Mail Storage (app only, R4-F4): the service's writer core starts its storage over, the
    /// storage update runs into it, and the held drafts and outbox come back. Throws when it didn't
    /// finish; the caller then restarts the service either way only on success.
    func resetMailStorage() async throws
    /// Reset Mail Storage's "Reset anyway" (app only): the same reset, not waiting for calendar writes under way
    /// (`calendarBusy` from `resetMailStorage()`); they are carried over as uncertain.
    func resetMailStorageAnyway() async throws
    func lock() async throws
    func processBackgroundJobs() async throws -> PlainpostBackgroundJobResult
    func syncDraftToServer(
        draftID: String,
        mailbox: String
    ) async throws -> PlainpostDraftSyncResult
    func perform(_ operation: PlainpostForegroundOperation) async throws
        -> PlainpostForegroundOperationResult
    /// Sends one Node session request through the service-owned broker.
    /// Only the app may call it; the service allowlists the route.
    func performNodeSessionRequest(
        _ request: PlainpostNodeSessionRequest
    ) async throws -> PlainpostNodeSessionResponse
    /// The Mac's accounts on its Sync Node (app only): move one to the Node, read the
    /// pending switches, check them now, or release every Node account.
    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply
    /// A trust action on the Mac's Node account (app only). The service holds the Node
    /// session, so the app has no Node transport of its own for these.
    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply
    /// The running service's bundle path and build stamp; nil when the
    /// service runs outside a bundle.
    func serviceIdentity() async throws -> PlainpostServiceBuildIdentity?
}

extension PlainpostServiceClientProtocol {
    public func startOverAfterVaultKeyLoss(reason: String) async throws {
        _ = reason
        throw PlainpostServiceClientError.operationFailed
    }

    public func resetMailStorage() async throws {
        throw PlainpostServiceClientError.operationFailed
    }

    public func resetMailStorageAnyway() async throws {
        throw PlainpostServiceClientError.operationFailed
    }

    public func processBackgroundJobs() async throws
        -> PlainpostBackgroundJobResult
    {
        throw PlainpostServiceClientError.operationFailed
    }

    public func syncDraftToServer(
        draftID: String,
        mailbox: String
    ) async throws -> PlainpostDraftSyncResult {
        _ = draftID
        _ = mailbox
        throw PlainpostServiceClientError.operationFailed
    }

    public func perform(_ operation: PlainpostForegroundOperation) async throws
        -> PlainpostForegroundOperationResult
    {
        _ = operation
        throw PlainpostServiceClientError.operationFailed
    }

    public func performNodeSessionRequest(
        _ request: PlainpostNodeSessionRequest
    ) async throws -> PlainpostNodeSessionResponse {
        _ = request
        throw PlainpostServiceClientError.operationFailed
    }

    public func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        _ = command
        throw PlainpostServiceClientError.operationFailed
    }

    public func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        _ = command
        throw PlainpostServiceClientError.operationFailed
    }

    public func serviceIdentity() async throws -> PlainpostServiceBuildIdentity? {
        throw PlainpostServiceClientError.operationFailed
    }
}

extension PlainpostVaultStatusDTO: @retroactive @unchecked Sendable {}
extension PlainpostXPCErrorDTO: @retroactive @unchecked Sendable {}
extension PlainpostBackgroundJobResultDTO: @retroactive @unchecked Sendable {}
extension PlainpostDraftSyncRequestDTO: @retroactive @unchecked Sendable {}
extension PlainpostDraftSyncResultDTO: @retroactive @unchecked Sendable {}
extension PlainpostForegroundOperationRequestDTO: @retroactive @unchecked Sendable {}
extension PlainpostForegroundOperationResultDTO: @retroactive @unchecked Sendable {}
