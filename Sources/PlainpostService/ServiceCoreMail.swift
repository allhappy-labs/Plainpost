import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes

/// The Mac's mail on the service's writer core (phase 4 plan, P4-f2; spec A5): the shared
/// `CoreMailEngine` with the service's scheduling. The core keeps an IDLE watch on every
/// registered account's INBOX (`Config.syncIdle`, which replaced Swift's IDLE supervisor) and syncs on
/// every change; `ServiceMailMonitor` keeps its 5-minute pass (`SyncNow{background}`) and its
/// pass after an account change; the user's refresh is `SyncNow`, history `HistoricalSync`.
enum ServiceCoreMail {
    /// The change-log consumer of the Mac's writer-side replayer: it runs the Swift follow-ups,
    /// queues the new-mail alerts (`mac_new_mail_events`) and trims the log, and its acknowledged
    /// seq pins the log. The app process follows the same log through its reader core as consumer
    /// `mac-app` (`MacCoreChangeFollower`: no follow-ups, never pins the log), on the events the
    /// service forwards.
    static let consumer = "mac-service"

    /// The engine on the service's writer core. DEBUG, a service run against the mail fixture
    /// (`PLAINPOST_SERVICE_MAIL_FIXTURE=1`): the fixture's TLS servers on loopback ports, whose
    /// certificates (`PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR`, `…_SMTP_ANCHOR`) the core trusts.
    static func engine(core: PlainpostCore, bundle: Bundle) -> CoreMailEngine {
        #if DEBUG
        let environment = ProcessInfo.processInfo.environment
        if environment["PLAINPOST_SERVICE_MAIL_FIXTURE"] == "1" {
            for key in ["PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR", "PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR"] {
                guard let anchor = environment[key].flatMap({ Data(base64Encoded: $0) }) else { continue }
                try? core.debugTrustCertificate(der: anchor)
            }
            // The fixture's TLS on loopback ports: setup names each server's security (CR-6).
            MailFixtureTransport.tlsOnLoopback = true
        }
        #endif
        // The accounts and the build's OAuth clients are the core's (CR-6: `Config.oauthClients` at open).
        return CoreMailEngine(core: core, consumer: consumer)
    }

    /// The runtime's `coreApprovalDecision` (P4-f2): an `approved-delivery` or `deny-send` job a
    /// Direct account queued before the switch is decided on the core, so nothing runs the Swift
    /// SMTP path or writes the moved tables through the attach. Deny is `DenySend` (the store
    /// routes it; its audit row stays the app DB's); delivery is `DeliverApprovedSend` under the
    /// job's browser-reply key when it has one (so a browser retry finds its receipt in the core),
    /// else the core's `approved-delivery:<request>`. Answers false for a Node-backed account's
    /// request and one whose delivery is already journaled: the runtime hands those to the router.
    static func approvalDecision(
        core: PlainpostCore, store: SQLiteMailStore
    ) -> @Sendable (PlainpostDurableJob, PlainpostApprovalDecisionInput) async throws -> Bool {
        { job, input in
            guard store.coreMailWriter != nil, let request = try? store.sendRequest(id: input.requestID) else { return false }
            let draft = try? store.draft(id: request.draftID)
            if let accountID = draft?.accountID, (try? store.mailSource(accountID: accountID))?.kind == .nodeBacked {
                return false
            }
            if let operationID = request.deliveryOperationID, (try? store.mailIntent(operationID: operationID)) != nil {
                return false
            }
            switch job.kind {
            case .denySend:
                _ = try store.updateSendRequest(id: input.requestID, status: .denied, approvedBy: input.actorID, approvedDraftHash: nil)
                return true
            case .approvedDelivery:
                let sentMailbox = draft.flatMap { draft in store.accounts.first { $0.id == draft.accountID }?.sentMailbox }
                do {
                    _ = try await core.deliverApprovedSend(.init(
                        requestID: input.requestID.rawValue, actorID: input.actorID,
                        idempotencyKey: job.idempotencyKey.hasPrefix("browser-send:") ? job.idempotencyKey : nil,
                        sentMailbox: sentMailbox?.isEmpty == false ? sentMailbox : nil))
                } catch PlainpostCore.CoreError.failed(let code, let message) {
                    switch code {
                    // It may have gone out: the job is marked uncertain, never resent.
                    case .sendUncertain, .sentNotRecorded: throw SMTPClientError.deliveryUncertain
                    case .mailRefused: throw PlainpostError.validationFailed(message)
                    case .notFound: throw PlainpostError.notFound(message)
                    // STO-5: the store is damaged; the app offers Reset Mail Storage.
                    case .storeCorrupt: throw MailStorageDamaged(detail: message)
                    default: throw PlainpostCore.CoreError.failed(code: code, message: message)
                    }
                }
                return true
            default:
                return false
            }
        }
    }

    /// Account setup's IMAP check on the core (`VerifyIMAP`).
    static func setupVerifier(_ engine: CoreMailEngine) -> AccountSetupIMAPVerifier {
        { host, port, username, authentication in
            try await engine.verifyIMAP(host: host, port: port, username: username, authentication: authentication)
        }
    }

}

/// The monitor's account reconcile over the core: the accounts are registered again (the core
/// starts or stops their IDLE watches) and the core resumes; `stop` (vault lockdown, service
/// shutdown) checkpoints it, which ends every watch and pass within a second.
struct CoreIdleSupervisor: IMAPIdleSupervising {
    let engine: CoreMailEngine
    let store: SQLiteMailStore

    func reconcileAccounts() async {
        await engine.prepare(store: store)
        engine.core.lifecycle(.foreground)
    }

    func stop() async {
        engine.core.lifecycle(.suspending)
    }
}

/// The monitor without a mail engine (the core didn't open): nothing is watched.
struct NoMailEngineIdleSupervisor: IMAPIdleSupervising {
    func reconcileAccounts() async {}
    func stop() async {}
}

/// Account setup's first sync on the core (`SyncNow`; the account is registered first).
struct CoreSetupInboxSyncer: AccountInboxSyncOrchestrating {
    let engine: CoreMailEngine

    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        try await engine.syncNow(accountID: account.id, background: false)
        return IMAPSyncResult(syncedMessageCount: 0)
    }
}
