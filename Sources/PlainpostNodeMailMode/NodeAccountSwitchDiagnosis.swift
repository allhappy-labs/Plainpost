import Foundation
import os
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport

/// Why moving an account to the Sync Node, or switching it over, failed: a short code a user
/// can report, whether waiting is enough, and the plain words for the errors the switch itself
/// throws (the Node's own answers and the move's failures are worded by the app).
///
/// Codes and log lines name only the failed check or error case, never an address, a server
/// name or a secret.
public enum NodeAccountSwitchDiagnosis {
    public static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "sync-node-move")

    /// Where in the move an error happened, for the log.
    public enum Stage: String, Sendable {
        /// Giving the Node its own copy of the account.
        case give
        /// Reading whether the Node's copy is ready.
        case readiness
        /// Switching the local account over to the Node's copy.
        case switchOver = "switch"
    }

    /// A short, stable code for `error`: the failed check or the error's case.
    public static func code(for error: Error) -> String {
        switch error {
        case let refusal as NodeAttachAdmission.Refusal: return refusal.code
        case let refusal as VerifiedNodeAttachContextLoader.Refusal: return refusal.code
        case let error as AccountRuntimeError: return "account_runtime.\(error)"
        case let error as NodeMailModeStoreError: return "store.\(error)"
        case let error as NodeSessionBrokerError: return "session.\(error)"
        case let error as AccountMailSourceError: return "source.\(error)"
        case let error as NodeSyncError: return "node_value.\(error)"
        case let failure as NodeAccountMove.Failure:
            switch failure {
            case .identityMismatch: return "move.identity_mismatch"
            case .unsupportedPort(let server): return "move.unsupported_port.\(server.lowercased())"
            case .mailboxRoleMissing(let role): return "move.mailbox_role_missing.\(role.lowercased())"
            case .providerProblem(let reason): return "move.provider.\(reason.rawValue)"
            default: return "move.\(failure)"
            }
        case let error as NodeSyncClientError:
            switch error {
            case let .problem(category, reason):
                return "node.\(category.rawValue)" + (reason.map { ".\($0.rawValue)" } ?? "")
            default: return "node.\(error)"
            }
        case let error as PlainpostError:
            switch error {
            case .permissionDenied: return "plainpost.permission_denied"
            case .validationFailed: return "plainpost.validation_failed"
            case .notFound: return "plainpost.not_found"
            }
        case let error as CocoaError: return "file.\(error.code.rawValue)"
        case let error as POSIXError: return "posix.\(error.code.rawValue)"
        default: return "unexpected.\(String(describing: type(of: error)))"
        }
    }

    /// Whether the switch may succeed later without the user doing anything: the Node is
    /// still catching up, a send is still going out, the connection dropped or the iPhone is
    /// locked. Anything else stops automatic retries until the user moves the account again.
    public static func isTransient(_ error: Error) -> Bool {
        switch error {
        case NodeAttachAdmission.Refusal.sourceChanged, NodeAttachAdmission.Refusal.nodeAccountNotReady:
            return true
        case NodeMailModeStoreError.generationConflict, NodeMailModeStoreError.directSendUnresolved,
             NodeMailModeStoreError.nodeSendUnresolved, NodeMailModeStoreError.operationUnresolved:
            return true
        case AccountRuntimeError.secretUnavailable, AccountRuntimeError.transportFailure, AccountRuntimeError.cancelled:
            return true
        case NodeSessionBrokerError.unavailable, NodeSessionBrokerError.notAdmitted:
            return true
        case NodeAccountMove.Failure.nodeStillSyncing, NodeAccountMove.Failure.providerUnreachable,
             NodeAccountMove.Failure.nodeBusyWithAccount:
            return true
        case NodeSyncClientError.transport, NodeSyncClientError.transportAfterDispatch,
             NodeSyncClientError.cancelled, NodeSyncClientError.cancelledAfterDispatch,
             NodeSyncClientError.conflict, NodeSyncClientError.problem(.unavailable, _),
             NodeSyncClientError.problem(.conflict, _):
            return true
        case is CancellationError, is CocoaError, is POSIXError:
            // The database is unreadable while the iPhone is locked.
            return true
        default:
            return false
        }
    }

    /// Whether the message alone tells the user what to do. When it doesn't, the app shows
    /// the code too, so the failure can be reported.
    public static func isUserActionable(_ error: Error) -> Bool {
        switch error {
        case is NodeAttachAdmission.Refusal, is VerifiedNodeAttachContextLoader.Refusal,
             is AccountMailSourceError, is NodeSyncError, is PlainpostError, is CocoaError, is POSIXError:
            return false
        case AccountRuntimeError.secretUnavailable, AccountRuntimeError.transportFailure, AccountRuntimeError.cancelled:
            return true
        case is AccountRuntimeError:
            return false
        case NodeMailModeStoreError.generationConflict, NodeMailModeStoreError.directSendUnresolved,
             NodeMailModeStoreError.nodeSendUnresolved, NodeMailModeStoreError.operationUnresolved:
            return true
        case is NodeMailModeStoreError:
            return false
        case NodeSyncClientError.invalidResponse, NodeSyncClientError.problem(.unknown, _):
            return false
        case is NodeSessionBrokerError, is NodeAccountMove.Failure, is NodeSyncClientError:
            return true
        default:
            return false
        }
    }

    /// The code to show under a failed account's message, or nil when the message says
    /// enough.
    public static func reportCode(for error: Error) -> String? {
        isUserActionable(error) ? nil : code(for: error)
    }

    /// Plain words for the errors the switch throws: what happened and what to do. Nil for
    /// the Node's answers and the move's failures, which the app words itself.
    public static func message(for error: Error, email: String?) -> String? {
        let account = email ?? "this account"
        let subject = email ?? "This account"
        let w = PlainpostNodeWording.process
        let reconnect = "This iPhone’s connection to \(w.yourName) needs to be renewed. In Settings ▸ \(w.productName), check that it’s connected, then try again."
        switch error {
        case let refusal as NodeAttachAdmission.Refusal:
            switch refusal {
            case .sourceChanged:
                return "\(subject) changed while it was switching. Try again."
            case .nodeAccountNotReady:
                return "\(w.yourNameCapitalized) is still catching up with \(account). It switches once it’s ready."
            case .providerKind:
                return "\(w.yourNameCapitalized) has \(account) in a form this version of Plainpost can’t switch to. Update Plainpost, then try again."
            case .identityMismatch:
                return "\(w.yourNamePossessiveCapitalized) copy of \(account) is for a different address, so it stays on this iPhone."
            case .invalidMailboxes:
                return w.isHosted
                    ? "Plainpost Sync’s folder list for \(account) isn’t one Plainpost can use, so it stays on this iPhone. Update Plainpost, then try again."
                    : "Your server’s folder list for \(account) isn’t one Plainpost can use, so it stays on this iPhone. Update Plainpost and your server, then try again."
            }
        case let refusal as VerifiedNodeAttachContextLoader.Refusal:
            switch refusal {
            case .noMembership, .noDeviceIdentity, .noTrustCommit, .noTrustedNode:
                return w.isHosted
                    ? "This iPhone isn’t connected to Plainpost Sync. In Settings ▸ Plainpost Sync, turn it on or join with a code, then try again."
                    : "This iPhone isn’t connected to a server. In Settings ▸ Plainpost Sync, set one up or join with a code, then try again."
            case .storedSessionMismatch:
                return reconnect
            }
        case let error as AccountRuntimeError:
            switch error {
            case .secretUnavailable:
                return "This iPhone’s keychain wasn’t available. Unlock your iPhone, then try again."
            case .corruptSecret, .cryptographicFailure:
                return reconnect
            case .untrustedResponse:
                return "Plainpost couldn’t confirm \(w.yourNamePossessive) answer about \(account), so nothing was switched."
            case .transportFailure:
                return "The connection to \(w.yourName) dropped. Try again; nothing is moved twice."
            case .cancelled:
                return "The switch of \(account) was stopped before it finished. Try again."
            }
        case let error as NodeMailModeStoreError:
            switch error {
            case .generationConflict, .mirrorScopeChanged:
                return "\(subject) changed while it was switching. Try again."
            case .directSendUnresolved:
                return "A message from \(account) is still being sent from this iPhone. It switches once that’s done."
            case .nodeSendUnresolved:
                return "A message from \(account) is still being sent by \(w.yourName). It switches once that’s done."
            case .operationUnresolved:
                return "A change to \(account) is still being saved. It switches once that’s done."
            case .schemaUnavailable:
                return "This iPhone’s mail database couldn’t be updated, so \(account) stays on this iPhone. Quit and reopen Plainpost, then try again."
            case .accountExists, .messageIdentityMismatch, .mailIntentNotFound, .invalidMailIntent, .invalidMirrorPayload:
                return "This iPhone’s mail database didn’t accept the switch of \(account), so it stays on this iPhone."
            }
        case is AccountMailSourceError, is PlainpostError:
            return "\(subject) changed while it was switching, so it stays on this iPhone. Try again."
        case is CocoaError, is POSIXError:
            return "This iPhone’s mail couldn’t be opened. Unlock your iPhone, then try again."
        case is CancellationError:
            return "The switch of \(account) was stopped before it finished. Try again."
        default:
            return nil
        }
    }

    /// Logs a failed step with its code only.
    public static func log(_ stage: Stage, _ error: Error) {
        let code = code(for: error)
        let transient = isTransient(error)
        logger.error("move \(stage.rawValue, privacy: .public) failed: \(code, privacy: .public) transient=\(transient, privacy: .public)")
    }
}
