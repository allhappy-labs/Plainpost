import Foundation
import PlainpostAccountProtocol

/// Additive `/v1/mail/*` routes. Reads retry like the legacy read routes.
/// Credential-bearing and provider-changing requests use `providerRequest`,
/// which dispatches exactly once, so a secret-bearing body is never replayed
/// automatically under new request signing.
public extension NodeSyncClient {
    func mailCapabilities() async throws -> NodeSyncMailCapabilities {
        let response = try await execute(method: "GET", path: "/v1/mail/capabilities", body: Data(), retryable: true)
        return try decoded(response, NodeSyncMailModeCodec.decodeMailCapabilities)
    }

    /// Every provider account of the session's Node account. Like
    /// `mailboxAssignments()`, it installs each account's authenticated
    /// authority epoch so mutations can be signed for any listed account.
    func mailAccounts() async throws -> NodeSyncMailAccountsResult {
        let response = try await execute(method: "GET", path: "/v1/mail/accounts", body: Data(), retryable: true)
        let result = try decoded(response, NodeSyncMailModeCodec.decodeMailAccountsResult)
        try installAuthorityEpochs(from: result.accounts.flatMap(\.assignments))
        return result
    }

    /// One message, only when it belongs to `logicalMailboxID`. The Node
    /// answers 404 (`notFound`) for a message of another provider account
    /// exactly as for an unknown one, so a scoped authority never shows or
    /// acts on another account's mail. Retries like the legacy read.
    func mailMessage(id: String, logicalMailboxID: LogicalMailboxID) async throws -> NodeSyncMessage {
        let request = try NodeSyncMessageRequest(messageID: id)
        let path = "/v1/mail/messages/" + (try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID)) + "/" + (try messagePathToken(request.messageID))
        let response = try await execute(method: "GET", path: path, body: Data(), retryable: true)
        return try decoded(response, NodeSyncCodec.decodeMessageResult).message
    }

    /// One attachment, only when its message belongs to `logicalMailboxID`;
    /// otherwise 404 (`notFound`), as for an unknown capability.
    func mailAttachment(id: String, logicalMailboxID: LogicalMailboxID, metadata: NodeSyncAttachment? = nil) async throws -> NodeSyncAttachmentDownload {
        let request = try NodeSyncAttachmentRequest(attachmentID: id)
        let prefix = "/v1/mail/attachments/" + (try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID)) + "/"
        return try await attachment(id: id, metadata: metadata, path: try pathSegment(prefix, request.attachmentID))
    }

    func importGoogleToken(_ request: NodeSyncGoogleTokenImportRequest) async throws -> NodeSyncProviderImportResult {
        let response = try await providerRequest(path: "/v1/mail/providers/google/import", body: NodeSyncMailModeCodec.encodeGoogleTokenImportRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderImportResult)
    }

    /// Whether the Node can take a Gmail account with its own Google
    /// authorization. The Desktop-app client ID to sign in with comes from the
    /// calendar Google availability. A Node that predates the route (404) is
    /// `.unavailable`.
    func googleProviderCapabilities() async throws -> NodeSyncGoogleProviderCapabilities {
        do {
            let response = try await execute(method: "GET", path: "/v1/mail/providers/google/capabilities", body: Data(), retryable: true)
            return try decoded(response, NodeSyncMailModeCodec.decodeGoogleProviderCapabilities)
        } catch NodeSyncClientError.notFound {
            return .unavailable
        }
    }

    /// Moves a Gmail account to the Node with the Node's own authorization:
    /// the Node redeems the single-use code with its Desktop-app client secret
    /// and keeps the refresh token, which never returns to the device. Sent
    /// exactly once. The Node answers an exact repeat of a request it already
    /// redeemed with the same result for a few minutes; otherwise a spent,
    /// expired or refused code, a grant without the https://mail.google.com/
    /// scope, or another Google account is `.problem(.unauthorized)`: sign in
    /// again. An account bound to another logical mailbox is `.conflict`, and
    /// a Node without its Desktop-app client and secret is
    /// `.problem(.unavailable)`.
    func authorizeGoogleProvider(_ request: NodeSyncGoogleAuthorizeRequest) async throws -> NodeSyncProviderImportResult {
        let response = try await providerRequest(path: "/v1/mail/providers/google/authorize", body: NodeSyncMailModeCodec.encodeGoogleAuthorizeRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderImportResult)
    }

    /// Whether the Node can take an Outlook account, and the client to sign in against. A
    /// Node that predates the route (404) is `.off`.
    func microsoftProviderCapabilities() async throws -> NodeSyncMicrosoftProviderCapabilities {
        do {
            let response = try await execute(method: "GET", path: "/v1/mail/providers/microsoft/capabilities", body: Data(), retryable: true)
            return try decoded(response, NodeSyncMailModeCodec.decodeMicrosoftProviderCapabilities)
        } catch NodeSyncClientError.notFound {
            return .off
        }
    }

    /// Moves an Outlook.com or Microsoft 365 account to the Node with the Node's own client:
    /// the Node redeems the single-use code and keeps every token. Sent exactly once. A sign-in
    /// for another address is `.problem(.conflict)` with reason `provider_sign_in_mismatch`;
    /// a spent or refused code, or an account that can't send, is `.problem(.unauthorized)`;
    /// a Node without its Microsoft client is `.problem(.unavailable)`.
    func authorizeMicrosoftProvider(_ request: NodeSyncMicrosoftAuthorizeRequest) async throws -> NodeSyncProviderImportResult {
        let response = try await providerRequest(path: "/v1/mail/providers/microsoft/authorize", body: NodeSyncMailModeCodec.encodeMicrosoftAuthorizeRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderImportResult)
    }

    func importIMAPProvider(_ request: NodeSyncIMAPProviderImportRequest) async throws -> NodeSyncProviderImportResult {
        let response = try await providerRequest(path: "/v1/mail/providers/imap/import", body: NodeSyncMailModeCodec.encodeIMAPProviderImportRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderImportResult)
    }

    /// Moves a Gmail account to the Node with a Google app password; served by
    /// every Node that lists `gmail_app_password.v1`. Sent exactly once. Google
    /// refusing the password is `.problem(.unauthorized)` with reason
    /// `provider_authentication`; role paths Gmail doesn't flag that way, or a
    /// logical mailbox holding another identity or an OAuth Gmail account, are
    /// `.conflict`.
    func importGmailAppPassword(_ request: NodeSyncGmailPasswordImportRequest) async throws -> NodeSyncProviderImportResult {
        let response = try await providerRequest(path: "/v1/mail/providers/gmail/password-import", body: NodeSyncMailModeCodec.encodeGmailPasswordImportRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderImportResult)
    }

    func removeProvider(_ request: NodeSyncProviderRemoveRequest) async throws -> NodeSyncProviderRemoveResult {
        let response = try await providerRequest(path: "/v1/mail/providers/remove", body: NodeSyncMailModeCodec.encodeProviderRemoveRequest(request))
        return try decoded(response, NodeSyncMailModeCodec.decodeProviderRemoveResult)
    }

    func mirrorCoordinates(messageIDs: [String]) async throws -> NodeSyncMirrorCoordinatesResult {
        let request = try NodeSyncMirrorCoordinatesRequest(messageIDs: messageIDs)
        let response = try await execute(method: "POST", path: "/v1/mail/mirror/coordinates", body: NodeSyncMailModeCodec.encodeMirrorCoordinatesRequest(request), retryable: true)
        return try decoded(response, NodeSyncMailModeCodec.decodeMirrorCoordinatesResult)
    }

    /// One account's snapshot page; the cursor is bound to that account.
    func mailSnapshot(_ request: NodeSyncAccountSnapshotRequest) async throws -> NodeSyncSnapshotPage {
        let response = try await execute(method: "POST", path: "/v1/mail/snapshot", body: NodeSyncMailModeCodec.encodeAccountSnapshotRequest(request), retryable: true)
        return try decoded(response, NodeSyncCodec.decodeSnapshotPage)
    }

    /// Changes of every account; each change carries its logical mailbox.
    /// Accounts still waiting for their first import are listed separately.
    /// On `stale_cursor`, recover in order: bootstrap with `after: ""`, then
    /// `mailSnapshot` every non-waiting account from `mailAccounts()`, then
    /// continue from the fresh cursor. Snapshotting only the account that
    /// finished its first import loses other accounts' changes.
    func mailDeltas(after cursor: String, limit: Int) async throws -> NodeSyncMailDeltaPage {
        guard (1...Int(NodeSyncLimits.maximumPageSize)).contains(limit) else { throw NodeSyncClientError.invalidResponse }
        let request = try NodeSyncDeltaRequest(after: cursor, limit: UInt16(limit))
        let response = try await execute(method: "POST", path: "/v1/mail/deltas", body: NodeSyncCodec.encodeDeltaRequest(request), retryable: true)
        return try decoded(response, NodeSyncMailModeCodec.decodeMailDeltaPage)
    }

    /// `mailDeltas`, held by the Node while the page is empty for up to
    /// `waitMilliseconds` (clamped to 25 s; nil or 0 is today's read). The Node
    /// answers as soon as a mail change commits for an account this device sees,
    /// so an empty page means nothing changed. Send a wait only to a Node that
    /// lists `NodeSyncCapabilities.mailDeltasWait`.
    ///
    /// The held read gives way to every other request of the session (see
    /// `NodeSessionYieldingRequestSending`): it then fails with
    /// `cancelledAfterDispatch` or `CancellationError`, and nothing was read.
    /// It is never retried on its own, nor without its wait: a Node that lists the
    /// capability and refuses the field fails the read (the capability check
    /// replaced that retry, the version handshake).
    func mailDeltas(after cursor: String, limit: Int, waitMilliseconds: Int?) async throws -> NodeSyncMailDeltaPage {
        guard (1...Int(NodeSyncLimits.maximumPageSize)).contains(limit) else { throw NodeSyncClientError.invalidResponse }
        let wait = waitMilliseconds.map { min(max($0, 0), NodeSyncMailModeCodec.maximumDeltaWaitMilliseconds) } ?? 0
        // The Node holds only a continued read: a bootstrap (empty cursor) answers at once.
        guard wait > 0, !cursor.isEmpty else { return try await mailDeltas(after: cursor, limit: limit) }
        let request = try NodeSyncDeltaRequest(after: cursor, limit: UInt16(limit))
        let body = try NodeSyncMailModeCodec.encodeMailDeltaRequest(request, waitMilliseconds: wait)
        let response = try await execute(method: "POST", path: "/v1/mail/deltas", body: body, retryable: false,
                                         cancellation: NodeHTTPTransportRequestCancellation(), yielding: true)
        return try decoded(response, NodeSyncMailModeCodec.decodeMailDeltaPage)
    }

    /// Whether this client can hold a long-poll without blocking the session:
    /// only a sender that lets other requests preempt it.
    var canLongPollMailDeltas: Bool { senderYields }

    /// Whether the Node holds `mailDeltas` (`NodeSyncCapabilities.mailDeltasWait`
    /// in `GET /v1/capabilities`). A Node without the route (404) has no
    /// long-poll. Any other failure throws: support is unknown, ask again later.
    func supportsMailDeltasWait() async throws -> Bool {
        do {
            return try await capabilities().features.contains(NodeSyncCapabilities.mailDeltasWait)
        } catch NodeSyncClientError.notFound {
            return false
        }
    }
}
