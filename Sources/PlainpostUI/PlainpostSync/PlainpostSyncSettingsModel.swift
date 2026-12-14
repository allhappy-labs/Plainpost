import Combine
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI

private let plainpostSyncSettingsLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sync")

/// Settings › Plainpost Sync (spec §6.1, §7.3, §7.5, §7.6): search inside messages (the default and
/// one override per mail account), Finish connecting accounts, Download my data and Erase.
///
/// Erase asks for Sign in with Apple, fetches a fresh erase authorization from this device's Node,
/// carries the Node's link deletion order when it has one, and leaves the erased Node once
/// Plainpost Sync took the erase. The journal keeps the erase across a relaunch until the key is
/// destroyed; the sync model keeps this model and follows the erase (`followErase()`), so it
/// finishes after the page went away (this device left its Node). Logs carry problem codes
/// only, never IDs or tokens.
@MainActor
public final class PlainpostSyncSettingsModel: ObservableObject {
    public enum EraseState: Equatable {
        case idle, confirming, working, finishingUp
        case done(revokeGmail: Bool, addAgain: [String])
        case failed(String)
    }

    public struct SearchRow: Identifiable, Equatable {
        /// The logical mailbox ID, base64url.
        public let id: String
        public let email: String
        public var override: NodeSyncSearchOverride

        public init(id: String, email: String, override: NodeSyncSearchOverride) {
            self.id = id
            self.email = email
            self.override = override
        }
    }

    /// The tenant is read every 5 s while it is being erased.
    static let erasePollInterval: Duration = .seconds(5)

    @Published public private(set) var bodyIndexDefault = false
    @Published public private(set) var searchRows: [SearchRow] = []
    @Published public private(set) var erase: EraseState
    @Published public private(set) var downloadMessage: String?
    /// The Node's `hosted.state` (`active`, `paused`, `suspended`…); nil until read.
    @Published public private(set) var hostedState: String?

    public let sync: PlainpostSyncModel
    private let accountsNeedingSignIn: @MainActor () async -> [String]
    private let nodeMailAccounts: @MainActor () -> [NodeMailAccount]
    private let now: () -> Date
    /// Bumped whenever an erase starts: a poll from an earlier one never acts on a newer one.
    private(set) var eraseGeneration = 0
    /// The generation the running poll belongs to.
    private var pollingGeneration: Int?
    /// The Erase button was pressed and `erase()` hasn't begun yet.
    private var eraseRequested = false

    public init(
        sync: PlainpostSyncModel,
        accountsNeedingSignIn: @escaping @MainActor () async -> [String],
        nodeMailAccounts: @escaping @MainActor () -> [NodeMailAccount],
        now: @escaping () -> Date = Date.init
    ) {
        self.sync = sync
        self.accountsNeedingSignIn = accountsNeedingSignIn
        self.nodeMailAccounts = nodeMailAccounts
        self.now = now
        // An erase from before a relaunch shows "Finishing up" only once the tenant confirms it
        // (`refreshErase`); a confirmation the person hasn't closed comes back.
        let saved = sync.dependencies.journal.load()
        erase = saved.eraseFinished == true ? .done(revokeGmail: !saved.appPasswordAccounts.isEmpty, addAgain: saved.addAgainAccounts) : .idle
        sync.adopt(self)
    }

    private var journal: any PlainpostSyncJournalStoring { sync.dependencies.journal }
    private var performer: any PlainpostNodeTrustPerforming { sync.page.dependencies.performer }

    /// The Node is hosted (it lists `hosted.v1`, so its status has a `hosted` member), an erase is
    /// underway, or its confirmation shows.
    public var showsPanel: Bool {
        if case .done = erase { return true }
        return sync.memberOfHostedNode || journal.load().erasingTenantID != nil
    }

    /// An erase is in the journal (being followed, or its last read failed).
    public var followsErase: Bool { journal.load().erasingTenantID != nil }

    /// "Finishing up" or the confirmation shows in place of the panel's rows.
    public var showsEraseProgress: Bool {
        if case .done = erase { return true }
        return erase == .finishingUp
    }

    /// An account didn't finish connecting in the checklist, or one is still synced from this
    /// device.
    public var offersFinishConnecting: Bool {
        guard let checklist = sync.checklist else { return false }
        return !checklist.unfinished.isEmpty || !checklist.moves.directAccounts.isEmpty
    }

    /// Reads the Node's hosted state for the status line; a Node that can't say keeps the last one.
    public func loadStatus() async {
        if let hosted = try? await sync.dependencies.hostedNodeState(), !hosted.isUnknown {
            hostedState = hosted.state
            await sync.applyLapse(hosted)
        }
    }

    // MARK: Search inside messages

    public func loadSearch() async {
        guard let settings = await searchSettings(.searchSettings) else { return }
        apply(settings)
    }

    /// The default for every account without an override.
    public func setDefault(_ on: Bool) async {
        guard let settings = await searchSettings(.updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: on, overrides: []))) else { return }
        apply(settings)
    }

    /// One account's override, sent alone with the default as the Node holds it now, so a default
    /// changed on another device isn't reverted (`.inherit` clears the override).
    public func setOverride(_ override: NodeSyncSearchOverride, for id: String) async {
        guard let current = await searchSettings(.searchSettings) else { return }
        apply(current)
        let account = PlainpostNodeSearchSettings.Account(
            logicalMailboxID: id, override: override.rawValue,
            bodyIndex: override == .inherit ? bodyIndexDefault : override == .on, rebuilding: false
        )
        let update = PlainpostNodeSearchSettingsUpdate(bodyIndex: bodyIndexDefault, overrides: [account])
        guard let settings = await searchSettings(.updateSearchSettings(update)) else { return }
        apply(settings)
    }

    private func searchSettings(_ command: PlainpostNodeTrustCommand) async -> PlainpostNodeSearchSettings? {
        let reply = try? await performer.performNodeTrustCommand(command)
        guard let reply, reply.failure == nil, case .searchSettings(let settings) = reply.outcome else {
            plainpostSyncSettingsLogger.error("hosted_search_settings_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
            return nil
        }
        return settings
    }

    /// Rows are the Node's accounts this device can name, labelled by their address.
    private func apply(_ settings: PlainpostNodeSearchSettings) {
        bodyIndexDefault = settings.bodyIndex
        var emails: [String: String] = [:]
        for account in nodeMailAccounts() {
            emails[AccountWireCodec.encodeBase64URL(account.logicalMailboxID.rawValue)] = account.providerIdentity
        }
        searchRows = settings.accounts.compactMap { account in
            guard let email = emails[account.logicalMailboxID] else { return nil }
            return SearchRow(id: account.logicalMailboxID, email: email, override: NodeSyncSearchOverride(rawValue: account.override) ?? .inherit)
        }
    }

    // MARK: Download my data

    /// Download my data is admin only (owner decision 2026-11-20): a member's device keeps the row, disabled, with
    /// `downloadAdminOnlyReason` under it.
    public var canDownloadData: Bool { sync.page.hasAdminActions }

    /// Why Download my data is off on this device (a member's); a Node's 403 shows the same words as `downloadMessage`.
    public var downloadAdminOnlyReason: String? { canDownloadData ? nil : NodeAccountCopy.downloadAdminOnly }

    /// The Node's export joined with Plainpost Sync's access audit; nil, with the failure words,
    /// when either can't be read.
    public func downloadData() async -> PlainpostSyncDataDownload? {
        downloadMessage = nil
        guard canDownloadData else {
            downloadMessage = NodeAccountCopy.downloadAdminOnly
            return nil
        }
        do {
            let reply = try await performer.performNodeTrustCommand(.dataExport)
            if reply.failure == .notAdmin {
                // The Node's 403: this device's role changed since the page last read it.
                plainpostSyncSettingsLogger.error("hosted_data_export_failed code=not_admin")
                downloadMessage = NodeAccountCopy.downloadAdminOnly
                return nil
            }
            guard reply.failure == nil, case .dataExport(let node) = reply.outcome else {
                plainpostSyncSettingsLogger.error("hosted_data_export_failed code=\(reply.failure?.rawValue ?? "none", privacy: .public)")
                throw HostedCentralError.untrusted
            }
            guard let central = sync.dependencies.central() else { throw HostedCentralError.notConfigured }
            let (audit, warningEmail) = try await signingInIfNeeded(central) {
                // Only this device's Plainpost Sync: never another Apple ID's audit.
                let status = try await central.status()
                guard let tenant = status.tenant, self.isThisDevicesTenant(tenant) else { throw HostedCentralError.untrusted }
                return (try await central.accessAudit(tenantID: tenant.id), status.email?.address)
            }
            return PlainpostSyncDataDownload(node: node, accessAudit: audit.document, downloadedAt: now(), warningEmail: warningEmail)
        } catch {
            plainpostSyncSettingsLogger.error("hosted_download_failed code=\(Self.code(error), privacy: .public)")
            downloadMessage = PlainpostSyncCopy.downloadFailed
            return nil
        }
    }

    // MARK: Erase

    /// Erase Plainpost Sync: the confirmation dialog shows.
    public func confirmErase() {
        switch erase {
        case .idle, .failed: erase = .confirming
        default: break
        }
    }

    /// The confirmation dialog closed without erasing. A dismissal that follows the Erase button
    /// (SwiftUI closes the dialog right after the action) doesn't cancel the erase it started.
    public func cancelErase() {
        if erase == .confirming, !eraseRequested { erase = .idle }
    }

    /// The dialog's Erase button: the erase starts from the open confirmation, and the dialog
    /// closing behind it can't cancel it.
    @discardableResult
    public func requestErase() -> Task<Void, Never> {
        eraseRequested = true
        return Task { await self.erase() }
    }

    /// After the confirmation (Rulings: Erase), or Erase again after a failure.
    public func erase() async {
        eraseRequested = false
        switch erase {
        case .confirming, .failed: break
        case .idle, .working, .finishingUp, .done: return
        }
        erase = .working
        eraseGeneration += 1
        guard let central = sync.dependencies.central() else {
            erase = .failed(PlainpostSyncCopy.unreachable)
            return
        }
        let tenant: HostedTenant
        do {
            // Always a fresh strong sign-in (spec §7.5 step 1): Apple or a passkey.
            try await signIn(central)
            guard let read = try await central.status().tenant, isThisDevicesTenant(read) else { throw HostedCentralError.untrusted }
            tenant = read
        } catch SignIn.cancelled {
            erase = .idle
            return
        } catch {
            plainpostSyncSettingsLogger.error("hosted_erase_failed step=prepare code=\(Self.code(error), privacy: .public)")
            erase = .failed(Self.message(for: error))
            return
        }

        // An earlier attempt whose answer was lost already started it: nothing to send again.
        if tenant.state == .erasing || tenant.state == .erased {
            plainpostSyncSettingsLogger.info("hosted_erase_already_underway")
            var saved = journal.load()
            if saved.erasingTenantID != tenant.id {
                saved.erasingTenantID = tenant.id
                saved.erasingNodeID = sync.dependencies.localNodeID()
                saved.endTurnOnForErase()
                saved.addAgainAccounts = await accountsNeedingSignIn()
                journal.save(saved)
            }
            await leaveErasedNode()
            erase = .finishingUp
            sync.followErase()
            return
        }

        var authorization: Data
        let order: NodeSignedDocumentV1?
        // A member device always gets one from its Node; without it nothing is sent.
        let asked = await eraseAuthorizationReply()
        guard case .eraseAuthorization(let fresh)? = asked?.outcome, asked?.failure == nil else {
            plainpostSyncSettingsLogger.error("hosted_erase_failed step=authorization")
            // Erase is admin only (trust v2): a member is told why.
            erase = .failed(asked?.failure == .notAdmin ? NodeAccountCopy.eraseAdminOnly : PlainpostSyncCopy.eraseFailed)
            return
        }
        authorization = fresh
        order = await deletionOrder()

        var saved = journal.load()
        saved.erasingTenantID = tenant.id
        saved.erasingNodeID = sync.dependencies.localNodeID()
        saved.endTurnOnForErase()
        saved.addAgainAccounts = await accountsNeedingSignIn()
        journal.save(saved)

        var retried = false
        while true {
            do {
                _ = try await central.eraseTenant(id: tenant.id, eraseAuthorization: authorization, deletionOrder: order)
                break
            } catch HostedCentralError.refused(let code) where !retried && (code == .eraseAuthorizationRequired || code == .eraseAuthorizationInvalid) {
                // A used or stale authorization: one fresh one, one retry.
                plainpostSyncSettingsLogger.info("hosted_erase_refused code=\(code.rawValue, privacy: .public)")
                retried = true
                if let fresh = await eraseAuthorization() {
                    authorization = fresh
                    continue
                }
                failErase(underway: .notErasing, error: HostedCentralError.untrusted)
                return
            } catch {
                // The answer may have been lost: status says whether the erase is underway.
                let underway = await eraseUnderway(central)
                guard underway == .erasing else {
                    failErase(underway: underway, error: error)
                    return
                }
                break
            }
        }
        plainpostSyncSettingsLogger.info("hosted_erase_accepted")
        await leaveErasedNode()
        erase = .finishingUp
        // Followed from the sync model: leaving the Node takes this page away.
        sync.followErase()
    }

    /// While the journal holds an erase (this launch or an earlier one): reads the tenant every 5 s.
    /// "Finishing up" shows only once the tenant says it is being erased; the confirmation once its
    /// key is destroyed. A tenant that isn't being erased, or isn't there, ends it. A read that
    /// fails before anything was confirmed shows a failure with Erase still offered; one that fails
    /// while "Finishing up" shows keeps reading. An erase started meanwhile stops this poll.
    public func refreshErase() async {
        let generation = eraseGeneration
        guard pollingGeneration != generation, erase != .working, let tenantID = journal.load().erasingTenantID else { return }
        guard let central = sync.dependencies.central() else {
            // The confirmation dialog the person opened stays; a shown confirmation too.
            switch erase {
            case .confirming, .done: break
            default: erase = .failed(PlainpostSyncCopy.unreachable)
            }
            return
        }
        pollingGeneration = generation
        defer { if pollingGeneration == generation { pollingGeneration = nil } }
        /// Whether this poll still speaks for the current erase.
        var current: Bool { generation == eraseGeneration && erase != .working && !Task.isCancelled }
        var checkedMembership = false
        while current {
            let read: Result<HostedTenant, Error>
            do {
                read = .success(try await central.tenant(id: tenantID))
            } catch {
                read = .failure(error)
            }
            guard current else { return }
            switch read {
            case .success(let tenant):
                switch tenant.state {
                case .erasing, .erased:
                    if !checkedMembership {
                        // An erase taken before a relaunch may not have left the Node yet.
                        checkedMembership = true
                        await sync.page.refresh()
                        guard current else { return }
                        if sync.page.state?.membership == .member, await holdsErasedNode(tenant) { await leaveErasedNode() }
                        guard current else { return }
                    }
                    if tenant.erase?.keyDestroyedAt != nil || tenant.state == .erased {
                        // The erase is done: a device that couldn't leave its Node earlier leaves it
                        // now, so it isn't left "in another Node" and Turn on can start again. A Node
                        // it joined since is another Node's membership, never touched here.
                        if await holdsErasedNode(tenant) {
                            await leaveErasedNode()
                            guard current else { return }
                        }
                        await finishErase()
                        return
                    }
                    // The tenant really is being erased: an open dialog closes into "Finishing up".
                    erase = .finishingUp
                case .provisioning, .ready, .failed:
                    plainpostSyncSettingsLogger.info("hosted_erase_not_underway")
                    endUnconfirmedErase()
                    return
                }
            case .failure(HostedCentralError.refused(.notFound)):
                // Plainpost Sync has no such tenant: there is no erase to follow.
                plainpostSyncSettingsLogger.info("hosted_erase_tenant_not_found")
                endUnconfirmedErase()
                return
            case .failure(let error):
                plainpostSyncSettingsLogger.error("hosted_erase_read_failed code=\(Self.code(error), privacy: .public)")
                let transient: Bool
                if let error = error as? HostedCentralError, case .unreachable = error { transient = true } else { transient = false }
                // Already confirmed underway: a network blip keeps "Finishing up" and reads again.
                guard erase == .finishingUp, transient else {
                    switch erase {
                    // The confirmation dialog the person opened stays; a shown confirmation too.
                    case .confirming, .done: break
                    default: erase = .failed(PlainpostSyncCopy.unreachable)
                    }
                    return
                }
            }
            do {
                try await sync.dependencies.sleep(Self.erasePollInterval)
            } catch {
                return
            }
        }
    }

    /// The confirmation was closed: the erase is over for this device. A turn-on started since
    /// (Turn on is offered once the erase is done) keeps its place.
    public func acknowledgeErase() {
        guard case .done = erase else { return }
        var saved = journal.load()
        saved.eraseFinished = nil
        saved.erasingTenantID = nil
        saved.erasingNodeID = nil
        saved.appPasswordAccounts = []
        saved.outlookAccounts = []
        saved.addAgainAccounts = []
        journal.save(saved)
        erase = .idle
    }

    /// The erase is done and this device connected an Outlook account. Microsoft has no way to
    /// revoke its tokens from here; they can't be read any more, and the person may also remove
    /// Plainpost Sync from their account's app permissions.
    public var offersMicrosoftPermissions: Bool {
        guard case .done = erase else { return false }
        return !journal.load().outlookAccounts.isEmpty
    }

    private enum Underway { case erasing, notErasing, unknown }

    private func eraseUnderway(_ central: any HostedCentralServing) async -> Underway {
        guard let status = try? await central.status() else { return .unknown }
        return status.account == .erasing || status.tenant?.state == .erasing || status.tenant?.state == .erased ? .erasing : .notErasing
    }

    /// The tenant Central named is this device's Node's (a member device signed in with another
    /// Apple ID must not act on that account's Plainpost Sync). A device that already left its
    /// erased Node has no Node to compare.
    private func isThisDevicesTenant(_ tenant: HostedTenant) -> Bool {
        guard let local = sync.dependencies.localNodeID() else { return tenant.state == .erasing || tenant.state == .erased }
        return tenant.nodeID == local
    }

    /// This device still holds the erased tenant's Node: only then does the erase end this
    /// device's membership. When Central names no Node, only the Node this device was in when the
    /// erase began (`erasingNodeID`) counts, and only while its status lists it as hosted; a Node
    /// joined or created since, a self-hosted one, one whose status can't be read, or an erase
    /// that didn't note its Node is kept.
    private func holdsErasedNode(_ tenant: HostedTenant) async -> Bool {
        await holdsErasedNode(nodeID: tenant.nodeID)
    }

    private func holdsErasedNode(nodeID: String?) async -> Bool {
        guard let local = sync.dependencies.localNodeID() else { return false }
        if let erased = nodeID { return erased == local }
        guard journal.load().erasingNodeID == local else { return false }
        return ((try? await sync.dependencies.hostedNodeState()) ?? nil) != nil
    }

    /// The erase didn't happen: the journal forgets it. When status couldn't be read the journal
    /// keeps it, and `refreshErase` finds out later.
    private func failErase(underway: Underway, error: Error) {
        plainpostSyncSettingsLogger.error("hosted_erase_failed step=erase code=\(Self.code(error), privacy: .public)")
        if underway == .notErasing { forgetErase() }
        erase = .failed(Self.message(for: error))
    }

    /// The erase is done: the confirmation shows, and stays across a relaunch until it is closed.
    /// Only the erase's fields change: a turn-on started since keeps its place (a new tenant's
    /// request starts its own search and accounts steps, `provision`). Hosted membership ended
    /// only when this device isn't in a hosted Node now (one it joined or created since keeps
    /// its words).
    private func finishErase() async {
        var saved = journal.load()
        erase = .done(revokeGmail: !saved.appPasswordAccounts.isEmpty, addAgain: saved.addAgainAccounts)
        saved.erasingTenantID = nil
        saved.erasingNodeID = nil
        saved.eraseFinished = true
        journal.save(saved)
        if await !inHostedNodeNow() { sync.hostedMembershipEnded.send() }
    }

    /// This device is a member of a Node whose status lists it as hosted.
    private func inHostedNodeNow() async -> Bool {
        guard sync.dependencies.localNodeID() != nil else { return false }
        return ((try? await sync.dependencies.hostedNodeState()) ?? nil) != nil
    }

    public enum TurnOnSettlement: Equatable { case settled, underway, unknown }

    /// Before a new tenant is made: an erase still in the journal is settled first, so its poll
    /// can never act on the new one. Erased (or not found): the erased Node is left (only per
    /// `holdsErasedNode`), the confirmation shows, and the turn-on goes on. Still erasing, or not
    /// readable: no new tenant yet, and the poll follows it.
    func settleBeforeTurnOn() async -> TurnOnSettlement {
        guard let tenantID = journal.load().erasingTenantID else { return .settled }
        guard let central = sync.dependencies.central() else { return .unknown }
        // A poll running now never acts on this erase again.
        eraseGeneration += 1
        let read: HostedTenant?
        do {
            read = try await central.tenant(id: tenantID)
        } catch HostedCentralError.refused(.notFound) {
            read = nil
        } catch {
            plainpostSyncSettingsLogger.error("hosted_erase_settle_failed code=\(Self.code(error), privacy: .public)")
            sync.followErase()
            return .unknown
        }
        if let read {
            switch read.state {
            case .erased:
                break
            case .erasing where read.erase?.keyDestroyedAt != nil:
                break
            case .erasing:
                erase = .finishingUp
                sync.followErase()
                return .underway
            case .provisioning, .ready, .failed:
                endUnconfirmedErase()
                return .settled
            }
        }
        if await holdsErasedNode(nodeID: read?.nodeID) { await leaveErasedNode() }
        await finishErase()
        return .settled
    }

    /// Central says no erase is underway: the journal forgets it and Erase is offered again.
    private func endUnconfirmedErase() {
        forgetErase()
        switch erase {
        case .finishingUp, .failed: erase = .idle
        default: break
        }
    }

    private func forgetErase() {
        var saved = journal.load()
        saved.erasingTenantID = nil
        saved.erasingNodeID = nil
        saved.addAgainAccounts = []
        journal.save(saved)
    }

    private func eraseAuthorizationReply() async -> PlainpostNodeTrustReply? {
        try? await performer.performNodeTrustCommand(.eraseAuthorization)
    }

    private func eraseAuthorization() async -> Data? {
        let reply = await eraseAuthorizationReply()
        guard let reply, reply.failure == nil, case .eraseAuthorization(let bytes) = reply.outcome else {
            plainpostSyncSettingsLogger.error("hosted_erase_authorization_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
            return nil
        }
        return bytes
    }

    /// The Node's link deletion order, or nil when it has no link (or can't say).
    private func deletionOrder() async -> NodeSignedDocumentV1? {
        guard let reply = try? await performer.performNodeTrustCommand(.linkDeletionOrder),
              case .linkDeletionOrder(_, let order) = reply.outcome
        else { return nil }
        return try? NodeSignedDocumentV1.decode(order)
    }

    /// This device's session ends and the Node's accounts are released.
    private func leaveErasedNode() async {
        let reply = try? await performer.performNodeTrustCommand(.leaveErasedHostedNode)
        if reply == nil || reply?.failure != nil {
            plainpostSyncSettingsLogger.error("hosted_leave_erased_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
        }
    }

    // MARK: Signing in

    private enum SignIn: Error { case cancelled }

    /// The shared sign-in sheet (`PlainpostSyncModel.requestSignIn`): a step-up is Apple or a passkey (an email
    /// code where that is the account's strong way in), on the account signed in now; closed without a session is
    /// `SignIn.cancelled`, another account `HostedSignInStopped` (review B1).
    private func signIn(_ central: any HostedCentralServing, purpose: HostedSignInModel.Purpose = .stepUp) async throws {
        switch await sync.requestSignIn(purpose) {
        case .signedIn: return
        case .cancelled: throw SignIn.cancelled
        case .otherAccount(let notice): throw HostedSignInStopped.otherAccount(notice: notice)
        }
    }

    /// A request that needs signing in (again, or recently) signs in once, on the account it started on, and is
    /// asked again (`HostedSignInGate`).
    private func signingInIfNeeded<T>(_ central: any HostedCentralServing, _ request: () async throws -> T) async throws -> T {
        let account = await sync.signInAccount()
        return try await HostedSignInGate.run(account: account, signIn: { [sync] purpose, account in await sync.requestSignIn(purpose, for: account) }, request)
    }

    // MARK: Helpers

    private static func message(for error: Error) -> String {
        if let notice = HostedSignInGate.notice(for: error) { return notice }
        if let error = error as? HostedCentralError, case .unreachable = error { return PlainpostSyncCopy.unreachable }
        return PlainpostSyncCopy.eraseFailed
    }

    /// A problem code for the log: never an ID or a token.
    private static func code(_ error: Error) -> String {
        switch error {
        case let error as HostedCentralError:
            switch error {
            case .notConfigured: return "not_configured"
            case .unreachable: return "unreachable"
            case .refused(let code): return code.rawValue
            case .signInRequired: return "sign_in_required"
            case .untrusted: return "untrusted"
            }
        case SignIn.cancelled: return "cancelled"
        case is CancellationError: return "cancelled"
        default: return "other"
        }
    }
}
