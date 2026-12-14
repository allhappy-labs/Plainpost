import Foundation
import os
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// The switch half of a move, through the writer core (phase 6 plan, decision 9; P6-sw): once the Node has its
/// own copy of the account (`ensureNodeHasAccount`), the core's `AttachNodeAccount` checks the admission, records
/// the pending switch and switches it now when the Node's copy is ready. This replaces the hosts' own
/// `NodePendingSwitchStore.record` + `NodePendingSwitchRunner.run(only:)` tail on both apps; the words stay here,
/// keyed by the core's problem code.
extension NodeAccountMove {
    /// How the switch half of a move ended.
    public enum AttachOutcome: Equatable, Sendable {
        /// The account is on the Node and this device switched to it.
        case moved
        /// The core recorded the switch; it runs once the Node's copy is ready (or the Node is reachable).
        case switchPending
        /// The switch stopped: plain words, and the code to report when the words alone don't say enough.
        case failed(message: String, code: String?)
    }

    /// The writer core as the switch half needs it. The bridge (`PlainpostCore`) lives where only executables,
    /// apps and test bundles link it (A8), so the host passes these in (`CoreNodeAccountAttach` builds them).
    public struct CoreAttach: Sendable {
        /// Submits a request to the writer core.
        public let submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
        /// The core's error code of a failed submit, nil for any other error.
        public let errorCode: @Sendable (Error) -> CoreAPIV1.CoreErrorCode?

        public init(
            submit: @escaping @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result,
            errorCode: @escaping @Sendable (Error) -> CoreAPIV1.CoreErrorCode?
        ) {
            self.submit = submit
            self.errorCode = errorCode
        }
    }

    /// Submits `AttachNodeAccount` for an account the Node now has, and words the answer. `nodeAccountID` names the
    /// membership whose Node got it (#76: the core runs a client per membership); `email` names the account in the
    /// words (nil: "this account").
    public static func attach(_ accountID: AccountID, email: String?, nodeAccountID: String, core: CoreAttach) async -> AttachOutcome {
        let answer: CoreAPIV1.Result
        do {
            answer = try await core.submit(.attachNodeAccount(.init(accountID: accountID.rawValue, nodeAccountID: nodeAccountID)))
        } catch {
            // That membership's Node side isn't there yet (its client not started): the switch waits, as one does
            // while the Node is away.
            let code = core.errorCode(error)
            if code == .nodeUnavailable { return .switchPending }
            NodeAccountSwitchDiagnosis.logger.error("move attach failed: core.\(code?.rawValue ?? "unexpected", privacy: .public)")
            return .failed(message: genericFailure(email: email), code: "core.\(code?.rawValue ?? "unexpected")")
        }
        guard case .attachNodeAccountResult(let result) = answer, result.accountID == accountID.rawValue else {
            NodeAccountSwitchDiagnosis.logger.error("move attach failed: core.unexpected_result")
            return .failed(message: genericFailure(email: email), code: "core.unexpected_result")
        }
        // A switch's source write logs its sourceChanged change (P6-e); the app's change replay ends the account's
        // Direct work and reloads the accounts from it, woken by the core's MailboxChanged.
        return outcome(of: result, email: email)
    }

    /// The outcome an `AttachNodeAccountResult` says.
    public static func outcome(of result: CoreAPIV1.AttachNodeAccountResult, email: String?) -> AttachOutcome {
        switch result.outcome {
        case .moved: return .moved
        case .switchPending: return .switchPending
        case .failed:
            guard let problem = result.problem else {
                return .failed(message: genericFailure(email: email), code: "core.unexpected_result")
            }
            return .failed(message: NodeAccountMoveMessages.message(for: problem, email: email),
                           code: problem.reportCode ? problem.code : nil)
        }
    }

    /// The general words for a switch that stopped without a problem to word.
    public static func genericFailureMessage(email: String?) -> String { genericFailure(email: email) }

    static func genericFailure(email: String?) -> String {
        "\(email ?? "This account") couldn’t be switched to \(PlainpostNodeWording.process.yourName). Try again in a moment."
    }
}

extension NodeAccountMoveMessages {
    /// What the app says for a switch the core stopped: the same words as the Swift switch said for the error the
    /// code names.
    public static func message(for problem: CoreAPIV1.NodeSwitchProblem, email: String?) -> String {
        switch problem.reason {
        case .missingOnNode: return NodePendingSwitchRunner.message(for: .missingOnNode)
        case .ambiguousOnNode: return NodePendingSwitchRunner.message(for: .ambiguousOnNode)
        case .keepsFailing: return NodePendingSwitchRunner.message(for: .keepsFailing)
        case .notOnDevice: return notOnDeviceMessage
        case .refused: return message(forCode: problem.code, email: email)
        }
    }

    /// An account the move named that this device no longer has.
    public static var notOnDeviceMessage: String { "This account is no longer on this \(ThisDevice.name)." }

    /// The words for a diagnosis code (`NodeAccountSwitchDiagnosis.code(for:)`, which the core's switcher
    /// reports unchanged): the words of the error it names, else the general ones.
    public static func message(forCode code: String, email: String?) -> String {
        guard let error = NodeAccountSwitchDiagnosis.error(forCode: code, email: email) else {
            return NodeAccountMove.genericFailure(email: email)
        }
        return message(for: error, email: email)
    }
}

extension NodeAccountSwitchDiagnosis {
    /// The error a diagnosis code names (the inverse of `code(for:)` for the codes the core's switcher reports),
    /// nil for one with no Swift error (`unexpected`, a lane custody refusal, an unknown code).
    public static func error(forCode code: String, email: String?) -> Error? {
        if let refusal = admissionRefusals[code] { return refusal }
        if let refusal = VerifiedNodeAttachContextLoader.Refusal.allCases.first(where: { $0.code == code }) { return refusal }
        let parts = code.split(separator: ".", maxSplits: 1).map(String.init)
        guard parts.count == 2 else { return nil }
        let (family, rest) = (parts[0], parts[1])
        switch family {
        case "session":
            return [NodeSessionBrokerError.unavailable, .notAdmitted, .noActiveSession, .noEnrolledNode, .pathNotAllowed]
                .first { "\($0)" == rest }
        case "switch":
            switch rest {
            case "account_not_on_node": return NodeAccountSwitch.Failure.accountNotOnNode(email: email ?? "this account")
            case "ambiguous_account": return NodeAccountSwitch.Failure.ambiguousAccount(email: email ?? "this account")
            default: return nil
            }
        case "store":
            return storeErrors.first { "\($0)" == rest }
        case "source":
            return rest == "invalidSource" ? AccountMailSourceError.invalidSource : nil
        case "host":
            // A locked keychain (Swift's secretUnavailable) or an unreadable database.
            switch rest {
            case "signInUnreadable": return AccountRuntimeError.secretUnavailable
            case "failed": return CocoaError(.fileReadUnknown)
            default: return nil
            }
        case "node":
            switch rest {
            case "notFound": return NodeSyncClientError.notFound
            case "conflict": return NodeSyncClientError.conflict
            case "invalidResponse": return NodeSyncClientError.invalidResponse
            case "transport": return NodeSyncClientError.transport
            case "transportAfterDispatch": return NodeSyncClientError.transportAfterDispatch
            case "cancelled": return NodeSyncClientError.cancelled
            default:
                let problem = rest.split(separator: ".", maxSplits: 1).map(String.init)
                guard let category = NodeSyncProblem(rawValue: problem[0]) else { return nil }
                return NodeSyncClientError.problem(category, reason: problem.count == 2 ? NodeSyncProblemReason(rawValue: problem[1]) : nil)
            }
        default:
            return nil
        }
    }

    private static let admissionRefusals: [String: NodeAttachAdmission.Refusal] = {
        var refusals: [NodeAttachAdmission.Refusal] = [.sourceChanged, .nodeAccountNotReady, .providerKind, .identityMismatch]
        refusals += NodeAttachAdmission.MailboxProblem.allCases.map { .invalidMailboxes($0) }
        return Dictionary(uniqueKeysWithValues: refusals.map { ($0.code, $0) })
    }()

    private static let storeErrors: [NodeMailModeStoreError] = [
        .schemaUnavailable, .generationConflict, .messageIdentityMismatch, .mailIntentNotFound, .invalidMailIntent,
        .mirrorScopeChanged, .directSendUnresolved, .nodeSendUnresolved, .operationUnresolved, .accountExists,
        .invalidMirrorPayload,
    ]
}
