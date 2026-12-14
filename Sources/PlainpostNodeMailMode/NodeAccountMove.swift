import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostSecrets
import Security

/// Moving a Direct account to the Sync Node: what the move needs from the user, and the
/// Node's IMAP import for a password account. The Node gets its own credential: a password
/// account's saved password over the signed Node session (the Node seals it at rest), the
/// same for a Gmail account's app password (issue #50: Gmail is an app-password account on
/// every Node, as it is here), and for Outlook a sign-in the Node redeems itself. An Outlook
/// account signed in here still signs in again: the Node's Microsoft client is a different one.
public enum NodeAccountMove {
    public enum Requirement: Equatable, Sendable {
        /// The saved password goes to the Node.
        case password
        /// A Google sign-in for the Node: only an older Node that doesn't take Gmail app passwords.
        case googleSignIn
        /// A Google app password for the Node: the saved one, or one the user enters.
        case appPassword
        /// A Microsoft sign-in for the Node's own client.
        case microsoftSignIn
        /// The Node can't serve this account (an Outlook account, on a Node without its own
        /// Microsoft client).
        case unsupported
    }

    /// Why an account can't move as it is; each names what the user can do about it.
    public enum Failure: Error, Equatable, Sendable {
        /// No saved password on this device.
        case passwordMissing
        /// The SMTP password differs from the IMAP one; the Node keeps one per account.
        case separateSMTPPassword
        /// A port other than IMAP 993/143 or SMTP 465/587.
        case unsupportedPort(String)
        /// No local folder has this role ("Drafts", "Trash", "Sent" or "Inbox").
        case mailboxRoleMissing(String)
        /// An address or server name the Node can't take.
        case invalidAccount
        /// A Gmail account the Node doesn't have: it needs a Google sign-in for the Node.
        case googleSignInRequired
        /// An Outlook account on a Node without its own Microsoft client.
        case unsupportedProvider
        /// An Outlook account the Node doesn't have: it needs a Microsoft sign-in for the Node.
        case microsoftSignInRequired
        /// Microsoft refused the sign-in, or the Node couldn't use it (a spent code, or an
        /// account that can't send).
        case microsoftSignInRefused
        /// The user closed the Microsoft sign-in.
        case microsoftSignInCancelled
        /// Microsoft signed in to another account than this one.
        case microsoftSignInMismatch
        /// The organization has to approve the Node's Microsoft app first.
        case adminConsentRequired(tenant: String, clientID: String)
        /// The Node can't take a saved password (an older Sync Node).
        case nodeCannotImport
        /// The Node signed in as a different address than the account's.
        case identityMismatch(nodeIdentity: String)
        /// Google refused the Node's sign-in (a spent or expired code, or less than full
        /// Gmail access): sign in again.
        case googleSignInRefused
        /// The user closed the Google sign-in.
        case googleSignInCancelled
        /// The Node couldn't reach the account's mail server or Google.
        case providerUnreachable
        /// The Node has the account but is still syncing it for the first time.
        case nodeStillSyncing
        /// The Node has the account but can no longer sign in to it.
        case nodeNeedsSignIn
        /// The Node reports a state for its copy of the account that this app doesn't know
        /// (a newer Sync Node).
        case nodeAccountProblem
        /// The mail server refused the Node's sign-in with the saved password.
        case providerSignInRefused
        /// The Node couldn't take the account: the mail server answered something it can't use
        /// or hit one of its limits, or the Node is too old for the request.
        case nodeRefusedAccount
        /// The Node is changing this account already (another move or import of it).
        case nodeBusyWithAccount
        /// The Node holds as many mail accounts as it allows (`mailbox_limit_reached`): its cap,
        /// nil when its mail capabilities don't name one.
        case mailboxLimitReached(limit: Int?)
        /// The Node said why the mail provider (or its own setup) failed: a reason this app
        /// knows, never `.unknown`.
        case providerProblem(NodeSyncProblemReason)
        /// Sign In Again for an account that isn't Gmail: the Node needs a new password, which
        /// this app can't send it for an account already on the Node.
        case signInAgainNeedsGmail
        /// A Gmail account the Node takes with an app password, and this device has none to give
        /// it (an account still signed in with Google here, or Sign In Again): the user enters one.
        case appPasswordRequired
        /// Google refused the app password.
        case appPasswordRejected
        /// Not 16 letters.
        case appPasswordInvalid
    }

    /// The Node's refusal at its mailbox cap, naming the cap its mail capabilities report.
    static func mailboxLimitReached(_ client: NodeSyncClient) async -> Failure {
        .mailboxLimitReached(limit: try? await client.mailCapabilities().mailboxLimit)
    }

    /// How a Gmail account reaches the Node.
    public enum GmailMethod: Equatable, Sendable {
        case googleSignIn, appPassword
    }

    /// Gmail mail signs in with an app password on every Node that takes one (issue #50; every
    /// Node lists `gmail_app_password.v1`, self-hosted or hosted). Only an older Node without it
    /// is asked for Google sign-in, and keeps its refusal if it doesn't offer that either.
    public static func gmailMethod(client: NodeSyncClient) async throws -> GmailMethod {
        let features: [String]
        do { features = try await client.capabilities().features } catch NodeSyncClientError.notFound { features = [] }
        if features.contains(NodeSyncCapabilities.gmailAppPassword) { return .appPassword }
        _ = try await client.googleProviderCapabilities()
        return .googleSignIn
    }

    /// Keeps a Gmail app password the Node took on this device, as the account's IMAP and SMTP
    /// password with password sign-in, so this device can sync the account itself while its
    /// Node is away, as it does an IMAP account's (the core's `MayFallBack`).
    public typealias KeepAppPassword = @Sendable (_ password: String) async throws -> Void

    /// The Node took the app password (`outcome`), but this device couldn't keep it (`reason`), so it can't sync the
    /// account itself while its Node is away. Thrown after the Node's change, which stands: a move goes on to switch,
    /// and both apps say what didn't happen here (`message`) instead of only logging it (#102).
    public struct NotKeptHere: Error, Equatable, Sendable {
        public let outcome: Outcome
        public let message: String
        public let code: String?

        public init(outcome: Outcome, message: String, code: String? = nil) {
            self.outcome = outcome
            self.message = message
            self.code = code
        }

        init(outcome: Outcome, email: String, reason: any Error) {
            self.init(outcome: outcome, message: NodeAccountMoveMessages.notKeptHere(email: email, reason: reason),
                      code: NodeAccountSwitchDiagnosis.reportCode(for: reason))
        }
    }

    /// The hosts' `KeepAppPassword`: `MailProviderSignIn.installAppPassword`, the core registry's
    /// `UpdateAccount` on this device's store (opened when needed: the iPhone reads its store
    /// read-only elsewhere).
    public static func keepAppPassword(
        accountID: AccountID, store: @escaping @Sendable () throws -> SQLiteMailStore
    ) -> KeepAppPassword {
        { password in
            try await MailProviderSignIn.installAppPassword(password, accountID: accountID, store: try store())
        }
    }

    /// The Google sign-in a Gmail move needs: the Node's own OAuth client ID, and a browser
    /// sign-in that returns a one-time code for it. Only the Node redeems the code.
    public struct GoogleSignIn: Sendable {
        public let clientID: @Sendable () async throws -> String?
        public let authorize: @Sendable (_ clientID: String, _ loginHint: String) async throws -> GmailAuthorizationCode

        public init(
            clientID: @escaping @Sendable () async throws -> String?,
            authorize: @escaping @Sendable (_ clientID: String, _ loginHint: String) async throws -> GmailAuthorizationCode
        ) {
            self.clientID = clientID
            self.authorize = authorize
        }
    }

    /// The Microsoft sign-in an Outlook move needs: a browser sign-in against the Node's own
    /// client and the scopes it names, returning a one-time code only the Node can redeem.
    public struct MicrosoftSignIn: Sendable {
        public let authorize: @Sendable (_ clientID: String, _ loginHint: String, _ scopes: [String]) async throws -> MicrosoftAuthorizationCode

        public init(authorize: @escaping @Sendable (_ clientID: String, _ loginHint: String, _ scopes: [String]) async throws -> MicrosoftAuthorizationCode) {
            self.authorize = authorize
        }
    }

    public enum Outcome: Equatable, Sendable {
        /// The Node already serves the account.
        case alreadyOnNode
        /// The Node now has the account, from its saved password.
        case imported
        /// The Node had the account but couldn't sign in to it; it now has a new credential
        /// for the same logical mailbox.
        case credentialReplaced
    }

    /// Makes sure the Node has its own copy of the account before the app switches it over:
    /// one the Node already serves is used as it is; a password account's saved password
    /// goes to the Node, and so does a Gmail account's saved app password. A Gmail account
    /// without one here (still signed in with Google) is `appPasswordRequired` until the user
    /// enters one (`appPassword`), which `keepAppPassword` then keeps on this device. A
    /// Microsoft account needs its sign-in for the Node.
    ///
    /// One the Node serves but can no longer sign in to (`authentication_required`) gets a
    /// new credential under its existing logical mailbox: the saved password or app password.
    /// The Node replaces the credential of the same logical mailbox and identity (a Gmail
    /// account it holds with Google sign-in switches to the app password in place); a new
    /// logical mailbox for an account it serves would be a conflict.
    public static func ensureNodeHasAccount(
        _ account: Account,
        method: AccountAuthenticationMethod,
        mailboxes: [Mailbox],
        credentials: any CredentialVault,
        client: NodeSyncClient,
        google: GoogleSignIn? = nil,
        appPassword: String? = nil,
        microsoft: MicrosoftSignIn? = nil,
        keepAppPassword: KeepAppPassword? = nil,
        newLogicalMailboxID: @Sendable () -> LogicalMailboxID = NodeAccountMove.randomLogicalMailboxID
    ) async throws -> Outcome {
        let identity = account.email.rawValue.lowercased()
        func nodeCopy() async throws -> NodeMailAccount? {
            try await NodeMailAccountCatalog.load(client).accounts.first {
                $0.providerIdentity.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == identity
            }
        }
        // An account the Node can't sign in to keeps its logical mailbox; only an account the
        // Node lacks gets a new one.
        let replacing: LogicalMailboxID?
        switch try await nodeCopy() {
        case let copy? where copy.state == .authenticationRequired: replacing = copy.logicalMailboxID
        case .some: return .alreadyOnNode
        case nil: replacing = nil
        }
        let logicalMailboxID = replacing ?? newLogicalMailboxID()
        let success: Outcome = replacing == nil ? .imported : .credentialReplaced
        // After a conflict: the Node has the account now (another import landed first), and
        // for a replacement, it can sign in to it again.
        func settledElsewhere() async throws -> Bool {
            guard let copy = try await nodeCopy() else { return false }
            return replacing == nil || copy.state != .authenticationRequired
        }
        let gmail: GmailMethod = (isGmail(account) || method == .googleOAuth) && method != .microsoftOAuth
            ? try await gmailMethod(client: client) : .googleSignIn
        // A Node that predates the route answers off.
        let offersMicrosoft = method == .microsoftOAuth ? try await client.microsoftProviderCapabilities().authorize : false
        switch requirement(account: account, method: method, gmail: gmail, microsoft: offersMicrosoft) {
        case .unsupported: throw Failure.unsupportedProvider
        case .microsoftSignIn:
            guard let microsoft else { throw Failure.microsoftSignInRequired }
            return try await giveNodeMicrosoftSignIn(identity: identity, microsoft: microsoft, client: client,
                                                     logicalMailboxID: logicalMailboxID, success: success,
                                                     settledElsewhere: settledElsewhere)
        case .appPassword:
            if let appPassword {
                return try await giveNodeAppPassword(
                    appPassword, account: account, mailboxes: mailboxes, client: client, logicalMailboxID: logicalMailboxID,
                    success: success, settledElsewhere: settledElsewhere, keep: keepAppPassword)
            }
            // An account on an app password here sends the one it has, as an IMAP account sends its password.
            let saved = method == .password ? try await credentials.load(MailCredentialKeys.imapPassword(account.id))
                .flatMap { String(data: $0, encoding: .utf8) }.map(appPasswordLetters) : nil
            guard let saved, isAppPassword(saved) else { throw Failure.appPasswordRequired }
            return try await giveNodeAppPassword(
                saved, account: account, mailboxes: mailboxes, client: client, logicalMailboxID: logicalMailboxID,
                success: success, settledElsewhere: settledElsewhere, keep: nil)
        case .googleSignIn:
            guard let google else { throw Failure.googleSignInRequired }
            return try await giveNodeGoogleSignIn(identity: identity, google: google, client: client,
                                                  logicalMailboxID: logicalMailboxID, success: success,
                                                  settledElsewhere: settledElsewhere)
        case .password: break
        }
        guard try await client.mailCapabilities().imapImport else { throw Failure.nodeCannotImport }
        func saved(_ key: CredentialRecordKey) async throws -> String? {
            try await credentials.load(key).flatMap { String(data: $0, encoding: .utf8) }
        }
        let request = try imapImportRequest(
            account: account, mailboxes: mailboxes,
            imapPassword: try await saved(MailCredentialKeys.imapPassword(account.id)),
            smtpPassword: try await saved(MailCredentialKeys.smtpPassword(account.id)),
            logicalMailboxID: logicalMailboxID
        )
        do {
            let result = try await client.importIMAPProvider(request)
            guard result.providerIdentity.lowercased() == identity else {
                throw Failure.identityMismatch(nodeIdentity: result.providerIdentity)
            }
            return success
        } catch NodeSyncClientError.problem(_, reason: .providerAuthentication?) {
            throw Failure.providerSignInRefused
        } catch NodeSyncClientError.problem(_, reason: .mailboxLimitReached?) {
            throw await mailboxLimitReached(client)
        } catch let NodeSyncClientError.problem(category, reason?) where category != .conflict && reason.known != nil {
            throw Failure.providerProblem(reason)
        } catch NodeSyncClientError.problem(.unavailable, _) {
            throw Failure.providerUnreachable
        } catch NodeSyncClientError.problem(.unauthorized, _) {
            // On this route the Node reports the mail server's refusal of its sign-in.
            throw Failure.providerSignInRefused
        } catch NodeSyncClientError.problem(.invalidRequest, _) {
            // A request the Node can't use or a provider limit (`resource_limit`), not a password.
            throw Failure.nodeRefusedAccount
        } catch NodeSyncClientError.conflict, NodeSyncClientError.problem(.conflict, _) {
            // Another import of this address landed first (a retry after a lost reply).
            guard try await settledElsewhere() else { throw Failure.nodeBusyWithAccount }
            return .alreadyOnNode
        }
    }

    /// Sign In Again for a Gmail account already on the Node that the Node can no longer sign
    /// in to (its app password was revoked, or its Google grant expired): the user enters a
    /// Gmail app password (`appPassword`; without one, `appPasswordRequired`) and the Node
    /// imports it under the account's own logical mailbox, the replacement
    /// `ensureNodeHasAccount` makes for a move. A Gmail account the Node holds with Google
    /// sign-in switches to the app password in place. The Node checks that Gmail opens as the
    /// account's address; on success it replaces the credential, clears the account's sign-in
    /// block and syncs it again, and `keepAppPassword` keeps the password on this device. Only
    /// an older Node without Gmail app passwords is given a Google sign-in (`google`) instead.
    ///
    /// An account the Node can sign in to is left as it is (`.alreadyOnNode`); one the Node
    /// doesn't list is `NodeAccountSwitch.Failure.accountNotOnNode`.
    ///
    /// An Outlook account (the Node lists it as generic; this device's own account says it is
    /// Outlook) does the same with a Microsoft sign-in.
    public static func signNodeInAgain(
        _ account: Account,
        mailboxes: [Mailbox] = [],
        client: NodeSyncClient,
        google: GoogleSignIn? = nil,
        appPassword: String? = nil,
        microsoft: MicrosoftSignIn? = nil,
        keepAppPassword: KeepAppPassword? = nil
    ) async throws -> Outcome {
        let identity = account.email.rawValue.lowercased()
        guard let copy = try await NodeMailAccountCatalog.load(client).accounts.first(where: {
            $0.providerIdentity.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == identity
        }) else { throw NodeAccountSwitch.Failure.accountNotOnNode(email: account.email.rawValue) }
        guard copy.state == .authenticationRequired else { return .alreadyOnNode }
        // A re-read finds the Node signed in again (another device's sign-in landed first).
        func settledElsewhere() async throws -> Bool {
            try await NodeMailAccountCatalog.load(client).accounts.first {
                $0.logicalMailboxID == copy.logicalMailboxID
            }.map { $0.state != .authenticationRequired } ?? false
        }
        if copy.providerKind != "gmail", isOutlook(account), let microsoft {
            return try await giveNodeMicrosoftSignIn(
                identity: identity, microsoft: microsoft, client: client, logicalMailboxID: copy.logicalMailboxID,
                success: .credentialReplaced, settledElsewhere: settledElsewhere
            )
        }
        guard copy.providerKind == "gmail" else { throw Failure.signInAgainNeedsGmail }
        if try await gmailMethod(client: client) == .appPassword {
            guard let appPassword else { throw Failure.appPasswordRequired }
            return try await giveNodeAppPassword(
                appPassword, account: account, mailboxes: mailboxes, client: client,
                logicalMailboxID: copy.logicalMailboxID, success: .credentialReplaced,
                settledElsewhere: settledElsewhere, keep: keepAppPassword)
        }
        guard let google else { throw Failure.googleSignInRequired }
        return try await giveNodeGoogleSignIn(
            identity: identity, google: google, client: client, logicalMailboxID: copy.logicalMailboxID,
            success: .credentialReplaced, settledElsewhere: settledElsewhere
        )
    }

    /// What a move needs on a Node that takes Gmail app passwords (every current Node).
    public static func requirement(account: Account, method: AccountAuthenticationMethod) -> Requirement {
        requirement(account: account, method: method, gmail: .appPassword)
    }

    public static func requirement(account: Account, method: AccountAuthenticationMethod, gmail: GmailMethod, microsoft: Bool = false) -> Requirement {
        let google: Requirement = gmail == .appPassword ? .appPassword : .googleSignIn
        switch method {
        case .microsoftOAuth: return microsoft ? .microsoftSignIn : .unsupported
        case .googleOAuth: return google
        case .password: return isGmail(account) ? google : .password
        }
    }

    static func isGmail(_ account: Account) -> Bool {
        ["imap.gmail.com", "imap.googlemail.com"].contains(account.imapHost.lowercased())
    }

    /// This device's account signs in at Microsoft. A device that only learned the account from
    /// the Node's list doesn't have its server name, so it can't tell.
    public static func isOutlook(_ account: Account) -> Bool {
        account.imapHost.lowercased() == MailProviderProfile.microsoft.imapHost
    }

    /// The account's folders by role, as the Node takes them.
    public static func rolePaths(account: Account, mailboxes: [Mailbox]) throws -> NodeSyncMailboxRolePaths {
        let own = mailboxes.filter { $0.accountID == account.id }
        func special(_ use: String) -> String? {
            own.first { $0.specialUse?.caseInsensitiveCompare(use) == .orderedSame }?.path
        }
        guard let inbox = special("\\Inbox") ?? own.first(where: { $0.path.uppercased() == "INBOX" })?.path else {
            throw Failure.mailboxRoleMissing("Inbox")
        }
        guard let sent = special("\\Sent") ?? own.first(where: { $0.path == account.sentMailbox })?.path else {
            throw Failure.mailboxRoleMissing("Sent")
        }
        guard let drafts = special("\\Drafts") else { throw Failure.mailboxRoleMissing("Drafts") }
        guard let trash = special("\\Trash") else { throw Failure.mailboxRoleMissing("Trash") }
        return try NodeSyncMailboxRolePaths(archive: special("\\Archive"), drafts: drafts, inbox: inbox, sent: sent, trash: trash)
    }

    /// The Node's import for a Gmail account with a Google app password (16 letters; spaces are
    /// dropped).
    public static func gmailAppPasswordRequest(
        account: Account, mailboxes: [Mailbox], password: String, logicalMailboxID: LogicalMailboxID
    ) throws -> NodeSyncGmailPasswordImportRequest {
        let letters = appPasswordLetters(password)
        guard isAppPassword(letters) else { throw Failure.appPasswordInvalid }
        let roles = try rolePaths(account: account, mailboxes: mailboxes)
        do {
            return try NodeSyncGmailPasswordImportRequest(
                expectedProviderIdentity: account.email.rawValue.lowercased(),
                logicalMailboxID: logicalMailboxID, password: letters, roles: roles)
        } catch {
            throw Failure.invalidAccount
        }
    }

    /// A Google app password as typed or saved, without its spaces.
    static func appPasswordLetters(_ password: String) -> String { password.filter { !$0.isWhitespace } }

    /// 16 lowercase letters, as Google shows an app password.
    static func isAppPassword(_ letters: String) -> Bool {
        letters.utf8.count == 16 && letters.utf8.allSatisfy { (97...122).contains($0) }
    }

    /// The Node's import for a password account: its servers, login, folder roles and saved
    /// password, under `logicalMailboxID`.
    public static func imapImportRequest(
        account: Account,
        mailboxes: [Mailbox],
        imapPassword: String?,
        smtpPassword: String?,
        logicalMailboxID: LogicalMailboxID
    ) throws -> NodeSyncIMAPProviderImportRequest {
        guard let password = imapPassword, !password.isEmpty else { throw Failure.passwordMissing }
        if let smtpPassword, !smtpPassword.isEmpty, smtpPassword != password { throw Failure.separateSMTPPassword }
        let imapSecurity: String
        switch account.imapPort {
        case 993: imapSecurity = "implicit_tls"
        case 143: imapSecurity = "starttls"
        default: throw Failure.unsupportedPort("IMAP")
        }
        let smtpSecurity: String
        switch account.smtpPort {
        case 465: smtpSecurity = "implicit_tls"
        case 587: smtpSecurity = "starttls"
        default: throw Failure.unsupportedPort("SMTP")
        }
        let roles = try rolePaths(account: account, mailboxes: mailboxes)
        do {
            return try NodeSyncIMAPProviderImportRequest(
                expectedProviderIdentity: account.email.rawValue.lowercased(),
                imap: NodeSyncMailEndpoint(host: account.imapHost.lowercased(), port: account.imapPort, security: imapSecurity),
                logicalMailboxID: logicalMailboxID,
                password: password,
                roles: roles,
                smtp: NodeSyncMailEndpoint(host: account.smtpHost.lowercased(), port: UInt16(account.smtpPort), security: smtpSecurity),
                username: account.username
            )
        } catch {
            throw Failure.invalidAccount
        }
    }

    /// A Gmail account with a Google app password: the Node checks it with Gmail and imports the
    /// account under `logicalMailboxID` (replacing the credential of an account it holds there,
    /// a Google sign-in included). Once the Node took a password the user entered, `keep` keeps
    /// it on this device, for an account whose Gmail servers this device knows (one it synced
    /// itself); a failure there leaves the Node's import as it is.
    private static func giveNodeAppPassword(
        _ password: String, account: Account, mailboxes: [Mailbox], client: NodeSyncClient,
        logicalMailboxID: LogicalMailboxID, success: Outcome, settledElsewhere: () async throws -> Bool,
        keep: KeepAppPassword?
    ) async throws -> Outcome {
        let identity = account.email.rawValue.lowercased()
        let request = try gmailAppPasswordRequest(
            account: account, mailboxes: mailboxes, password: password, logicalMailboxID: logicalMailboxID)
        do {
            let result = try await client.importGmailAppPassword(request)
            guard result.providerIdentity.lowercased() == identity else {
                throw Failure.identityMismatch(nodeIdentity: result.providerIdentity)
            }
        } catch NodeSyncClientError.problem(_, reason: .providerAuthentication?) {
            throw Failure.appPasswordRejected
        } catch NodeSyncClientError.problem(.unauthorized, _) {
            throw Failure.appPasswordRejected
        } catch NodeSyncClientError.problem(_, reason: .mailboxLimitReached?) {
            throw await mailboxLimitReached(client)
        } catch NodeSyncClientError.problem(_, reason: .providerSignInMismatch?) {
            // The Node holds this address as another account (another logical mailbox).
            throw Failure.providerProblem(.providerSignInMismatch)
        } catch let NodeSyncClientError.problem(category, reason?) where category != .conflict && reason.known != nil {
            throw Failure.providerProblem(reason)
        } catch NodeSyncClientError.problem(.unavailable, _) {
            throw Failure.providerUnreachable
        } catch NodeSyncClientError.problem(.invalidRequest, _) {
            throw Failure.nodeRefusedAccount
        } catch NodeSyncClientError.conflict, NodeSyncClientError.problem(.conflict, _) {
            guard try await settledElsewhere() else { throw Failure.nodeBusyWithAccount }
            return .alreadyOnNode
        }
        // The Node took it as a Gmail account, so it is kept as one, with Gmail's servers when this device knows
        // the account only through the Node (#102).
        if let keep {
            do { try await keep(request.password) } catch {
                NodeAccountSwitchDiagnosis.log(.give, error)
                throw NotKeptHere(outcome: success, email: account.email.rawValue, reason: error)
            }
        }
        return success
    }

    /// A Gmail account on an older Node without app passwords: the user signs in to Google
    /// with the Node's client, and the Node redeems the code itself and imports the account.
    private static func giveNodeGoogleSignIn(
        identity: String, google: GoogleSignIn, client: NodeSyncClient, logicalMailboxID: LogicalMailboxID,
        success: Outcome, settledElsewhere: () async throws -> Bool
    ) async throws -> Outcome {
        guard try await client.googleProviderCapabilities().googleAuthorize,
              let clientID = try await google.clientID() else { throw Failure.nodeCannotImport }
        let code: GmailAuthorizationCode
        do {
            code = try await google.authorize(clientID, identity)
        } catch GmailOAuthAuthorizer.Error.cancelled {
            throw Failure.googleSignInCancelled
        } catch GmailOAuthAuthorizer.Error.denied {
            throw Failure.googleSignInRefused
        }
        let request: NodeSyncGoogleAuthorizeRequest
        do {
            request = try NodeSyncGoogleAuthorizeRequest(
                authorizationCode: code.code, codeVerifier: code.verifier, expectedProviderIdentity: identity,
                logicalMailboxID: logicalMailboxID, redirectURI: code.redirectURI
            )
        } catch {
            throw Failure.invalidAccount
        }
        do {
            let result = try await client.authorizeGoogleProvider(request)
            guard result.providerIdentity.lowercased() == identity else {
                throw Failure.identityMismatch(nodeIdentity: result.providerIdentity)
            }
            return success
        } catch NodeSyncClientError.problem(_, reason: .providerAuthentication?) {
            throw Failure.googleSignInRefused
        } catch NodeSyncClientError.problem(_, reason: .mailboxLimitReached?) {
            throw await mailboxLimitReached(client)
        } catch let NodeSyncClientError.problem(category, reason?) where category != .conflict && reason.known != nil {
            throw Failure.providerProblem(reason)
        } catch NodeSyncClientError.problem(.unauthorized, _) {
            // On this route the Node reports Google's refusal; the session itself was admitted.
            throw Failure.googleSignInRefused
        } catch NodeSyncClientError.problem(.unavailable, _) {
            throw Failure.providerUnreachable
        } catch NodeSyncClientError.problem(.invalidRequest, _) {
            throw Failure.nodeRefusedAccount
        } catch NodeSyncClientError.conflict, NodeSyncClientError.problem(.conflict, _) {
            guard try await settledElsewhere() else { throw Failure.nodeBusyWithAccount }
            return .alreadyOnNode
        }
    }

    /// An Outlook account: the user signs in to Microsoft with the Node's client, and the Node
    /// redeems the code itself, proves the login and imports the account.
    private static func giveNodeMicrosoftSignIn(
        identity: String, microsoft: MicrosoftSignIn, client: NodeSyncClient, logicalMailboxID: LogicalMailboxID,
        success: Outcome, settledElsewhere: () async throws -> Bool
    ) async throws -> Outcome {
        let capabilities = try await client.microsoftProviderCapabilities()
        guard capabilities.authorize, let clientID = capabilities.clientID else { throw Failure.unsupportedProvider }
        let code: MicrosoftAuthorizationCode
        do {
            code = try await microsoft.authorize(clientID, identity, capabilities.scopes)
        } catch let blocked as MicrosoftConsentBlocked {
            let domain = identity.split(separator: "@").last.map(String.init) ?? identity
            throw Failure.adminConsentRequired(tenant: blocked.tenant ?? domain, clientID: clientID)
        } catch GmailOAuthAuthorizer.Error.cancelled {
            throw Failure.microsoftSignInCancelled
        } catch GmailOAuthAuthorizer.Error.denied {
            throw Failure.microsoftSignInRefused
        } catch is MicrosoftAuthorizationRefused {
            throw Failure.microsoftSignInRefused
        }
        let request: NodeSyncMicrosoftAuthorizeRequest
        do {
            request = try NodeSyncMicrosoftAuthorizeRequest(
                authorizationCode: code.code, codeVerifier: code.verifier, expectedProviderIdentity: identity,
                logicalMailboxID: logicalMailboxID, redirectURI: code.redirectURI
            )
        } catch {
            throw Failure.invalidAccount
        }
        do {
            let result = try await client.authorizeMicrosoftProvider(request)
            guard result.providerIdentity.lowercased() == identity else {
                throw Failure.identityMismatch(nodeIdentity: result.providerIdentity)
            }
            return success
        } catch NodeSyncClientError.problem(_, reason: .providerSignInMismatch?) {
            throw Failure.microsoftSignInMismatch
        } catch NodeSyncClientError.problem(_, reason: .providerAuthentication?) {
            throw Failure.microsoftSignInRefused
        } catch NodeSyncClientError.problem(_, reason: .mailboxLimitReached?) {
            throw await mailboxLimitReached(client)
        } catch let NodeSyncClientError.problem(category, reason?) where category != .conflict && reason.known != nil {
            throw Failure.providerProblem(reason)
        } catch NodeSyncClientError.problem(.unauthorized, _) {
            throw Failure.microsoftSignInRefused
        } catch NodeSyncClientError.problem(.unavailable, _) {
            throw Failure.providerUnreachable
        } catch NodeSyncClientError.problem(.invalidRequest, _) {
            throw Failure.nodeRefusedAccount
        } catch NodeSyncClientError.conflict, NodeSyncClientError.problem(.conflict, _) {
            guard try await settledElsewhere() else { throw Failure.nodeBusyWithAccount }
            return .alreadyOnNode
        }
    }

    /// Waits for the Node's copy of the account to be ready to switch to: after an import the
    /// Node syncs it for the first time. A copy that can't sign in fails at once; one still
    /// syncing after `attempts` reads fails as still syncing, and moving it again later finds
    /// it on the Node without another sign-in.
    public static func waitUntilReady(
        identity: String,
        client: NodeSyncClient,
        attempts: Int = 20,
        pause: @Sendable () async throws -> Void = { try await Task.sleep(for: .seconds(3)) }
    ) async throws {
        let address = identity.lowercased()
        for attempt in 1...max(attempts, 1) {
            let state = try await NodeMailAccountCatalog.load(client).accounts.first {
                $0.providerIdentity.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() == address
            }?.state
            switch state {
            case .ready: return
            case .authenticationRequired: throw Failure.nodeNeedsSignIn
            // A state a newer Node added: not ready, and waiting won't tell this app more.
            case .unknown: throw Failure.nodeAccountProblem
            case .degraded, nil:
                if attempt < attempts { try await pause() }
            }
        }
        throw Failure.nodeStillSyncing
    }

    /// A new logical mailbox for an account the Node doesn't have yet: 32 random bytes.
    public static func randomLogicalMailboxID() -> LogicalMailboxID {
        var bytes = [UInt8](repeating: 0, count: 32)
        repeat {
            guard SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes) == errSecSuccess else { continue }
        } while bytes.allSatisfy { $0 == 0 }
        return LogicalMailboxID(rawValue: Data(bytes))!
    }
}
