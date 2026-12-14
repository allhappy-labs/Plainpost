import Combine
import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI

/// P1-6 Task 10: Settings › Plainpost Sync — search overrides, Download my data and Erase.
@MainActor
final class PlainpostSyncSettingsModelTests: XCTestCase {
    nonisolated private static let nodeID = "11111111-1111-4111-8111-111111111111"
    nonisolated private static let authorization = Data(#"{"kind":"node-account.erase-authorization.v1","payload":"YQ","signature":"Yg"}"#.utf8)
    nonisolated private static let secondAuthorization = Data(#"{"kind":"node-account.erase-authorization.v1","payload":"Yw","signature":"ZA"}"#.utf8)
    nonisolated private static let exportBytes = Data(#"{"kind":"node-account.data-export.v1","mail":{"z":1,"a":[2]}}"#.utf8)
    nonisolated private static let auditBytes = Data(#"{"events":[],"kind":"hosted.access-audit.v1"}"#.utf8)

    nonisolated private static func tenant(_ state: HostedTenant.State, keyDestroyedAt: Date? = nil, nodeID: String? = PlainpostSyncSettingsModelTests.nodeID) -> HostedTenant {
        let erase = state == .erasing || state == .erased ? HostedTenant.Erase(phase: "deleting", keyDestroyedAt: keyDestroyedAt, purgedAt: nil) : nil
        return HostedTenant(id: "t-1", state: state, step: nil, failure: nil, origin: nil, nodeID: nodeID, bootstrap: nil, erase: erase, eraseScheduledAt: nil, createdAt: Date(timeIntervalSince1970: 0))
    }

    nonisolated private static func status(_ account: HostedAccountState = .active, _ tenant: HostedTenant? = PlainpostSyncSettingsModelTests.tenant(.ready)) -> HostedStatus {
        HostedStatus(account: account, entitlements: [], tenant: tenant, trialEndsAt: nil, renewsAt: nil)
    }

    nonisolated private static func order() throws -> NodeSignedDocumentV1 {
        try NodeSignedDocumentV1(kind: CentralLinkKind.deletionOrder, payload: Data("order".utf8), signature: Data(repeating: 1, count: 64))
    }

    nonisolated private static let uuid = UUID(uuidString: "00000000-0000-4000-8000-000000000009")!
    nonisolated private static func mailbox(_ byte: UInt8) -> LogicalMailboxID { LogicalMailboxID(rawValue: Data(repeating: byte, count: 32))! }
    nonisolated private static func mailboxID(_ byte: UInt8) -> String { AccountWireCodec.encodeBase64URL(Data(repeating: byte, count: 32)) }

    // MARK: Fakes

    private final class Central: HostedCentralServing, @unchecked Sendable {
        var calls: [String] = []
        var statuses: [Result<HostedStatus, HostedCentralError>] = [.success(PlainpostSyncSettingsModelTests.status())]
        var tenants: [Result<HostedTenant, HostedCentralError>] = [.success(PlainpostSyncSettingsModelTests.tenant(.erasing))]
        var eraseAnswers: [Result<HostedTenant, HostedCentralError>] = [.success(PlainpostSyncSettingsModelTests.tenant(.erasing))]
        var audit: Result<HostedAccessAudit, HostedCentralError> = .success(HostedAccessAudit(events: [], document: PlainpostSyncSettingsModelTests.auditBytes))
        private(set) var erases: [(id: String, authorization: Data?, order: NodeSignedDocumentV1?)] = []
        private(set) var audits: [String] = []

        private func next<T>(_ queue: inout [Result<T, HostedCentralError>]) throws -> T {
            guard let first = queue.first else { throw HostedCentralError.untrusted }
            if queue.count > 1 { queue.removeFirst() }
            return try first.get()
        }

        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge {
            calls.append("begin")
            return HostedSessionChallenge(challengeID: "ch", nonce: Data(repeating: 7, count: 32), expiresAt: Date().addingTimeInterval(300))
        }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession {
            calls.append("finish")
            return HostedSession(sessionToken: "s", expiresAt: Date().addingTimeInterval(3600), refreshToken: "r", refreshExpiresAt: Date().addingTimeInterval(86400), strongAuthAt: Date(), accountID: "a")
        }
        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
        func status() async throws -> HostedStatus { calls.append("status"); return try next(&statuses) }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { calls.append("createTenant"); throw HostedCentralError.untrusted }
        /// The next tenant read waits until this stream yields.
        var tenantGate: AsyncStream<Void>?
        func tenant(id: String) async throws -> HostedTenant {
            calls.append("tenant")
            if let gate = tenantGate {
                tenantGate = nil
                for await _ in gate { break }
            }
            return try next(&tenants)
        }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant {
            calls.append("eraseTenant")
            erases.append((id, eraseAuthorization, deletionOrder))
            return try next(&eraseAnswers)
        }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit {
            calls.append("accessAudit")
            audits.append(tenantID)
            return try audit.get()
        }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}
    }

    private final class Performer: PlainpostNodeTrustPerforming, @unchecked Sendable {
        var state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [])
        var authorizations: [Data] = [PlainpostSyncSettingsModelTests.authorization]
        var order: Data?
        var exportFailure: PlainpostNodeTrustFailure?
        var settings = PlainpostNodeSearchSettings(bodyIndex: false, accounts: [])
        /// Leaving the erased Node fails this many times first (its session can't be ended yet).
        var leaveFailures = 0
        /// Called when this device leaves its erased Node, as the membership ends.
        var onLeave: () -> Void = {}
        private(set) var commands: [PlainpostNodeTrustCommand] = []

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            commands.append(command)
            switch command {
            case .eraseAuthorization:
                guard !authorizations.isEmpty else { return PlainpostNodeTrustReply(state: state, failure: .unavailable) }
                return PlainpostNodeTrustReply(state: state, outcome: .eraseAuthorization(authorizations.removeFirst()))
            case .linkDeletionOrder:
                guard let order else { return PlainpostNodeTrustReply(state: state) }
                return PlainpostNodeTrustReply(state: state, outcome: .linkDeletionOrder(origin: "https://plainpost-api.example.com", order: order))
            case .leaveErasedHostedNode:
                if leaveFailures > 0 {
                    leaveFailures -= 1
                    return PlainpostNodeTrustReply(state: state, failure: .unavailable)
                }
                state = PlainpostNodeAccountState()
                onLeave()
                return PlainpostNodeTrustReply(state: state, outcome: .erased)
            case .dataExport:
                if let exportFailure { return PlainpostNodeTrustReply(state: state, failure: exportFailure) }
                return PlainpostNodeTrustReply(state: state, outcome: .dataExport(PlainpostSyncSettingsModelTests.exportBytes))
            case .searchSettings:
                return PlainpostNodeTrustReply(state: state, outcome: .searchSettings(settings))
            case .updateSearchSettings(let update):
                var accounts = settings.accounts
                for change in update.overrides {
                    accounts = accounts.map { $0.logicalMailboxID == change.logicalMailboxID ? .init(logicalMailboxID: $0.logicalMailboxID, override: change.override, bodyIndex: change.bodyIndex, rebuilding: false) : $0 }
                }
                settings = PlainpostNodeSearchSettings(bodyIndex: update.bodyIndex, accounts: accounts)
                return PlainpostNodeTrustReply(state: state, outcome: .searchSettings(settings))
            default:
                return PlainpostNodeTrustReply(state: state)
            }
        }

        var names: [String] { commands.map(\.description) }
    }

    private struct Authenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }

    private final class Journal: PlainpostSyncJournalStoring, @unchecked Sendable {
        var value = PlainpostSyncJournal()
        func load() -> PlainpostSyncJournal { value }
        func save(_ journal: PlainpostSyncJournal) { value = journal }
    }

    private final class Device: @unchecked Sendable {
        var applePrompts = 0
        var appleCancels = false
        var sleeps: [Duration] = []
        var sleepThrows = false
        var nodeID: String? = PlainpostSyncSettingsModelTests.nodeID
        var hosted: NodeSyncHostedState? = try? NodeSyncHostedState(state: "active")
    }

    private struct Harness {
        let model: PlainpostSyncSettingsModel
        let sync: PlainpostSyncModel
        let central: Central
        let performer: Performer
        let journal: Journal
        let device: Device
        let signIn: AppleSignInDriver
    }

    private func harness(journal: Journal = Journal(), accounts: [SyncNodeAccountMoveModel.Account]? = nil, nodeAccounts: [NodeMailAccount] = [], hasCentral: Bool = true, now: Date = Date(timeIntervalSince1970: 1_800_000_000)) -> Harness {
        let central = Central()
        let performer = Performer()
        let device = Device()
        let page = NodeAccountPageModel(dependencies: .init(performer: performer, authenticator: Authenticator(), deviceLabel: "Mac", profileStore: PlainpostSyncTurnOnPreview.PreviewProfileStore()))
        let moves = accounts.map { accounts in
            let moves = SyncNodeAccountMoveModel { _ in .appPasswordRequired }
            moves.refresh(directAccounts: accounts)
            return moves
        }
        let sync = PlainpostSyncModel(page: page, dependencies: .init(
            central: { hasCentral ? central : nil },
            centralOrigin: { nil },
            appleSignIn: { _ in
                device.applePrompts += 1
                if device.appleCancels { throw CancellationError() }
                return "apple.token"
            },
            linkVerify: { _ in throw HostedCentralError.untrusted },
            localNodeID: { device.nodeID },
            hostedNodeState: { device.hosted },
            journal: journal,
            platform: .macos,
            turnOnOffered: true,
            sleep: { duration in
                try Task.checkCancellation()
                device.sleeps.append(duration)
                if device.sleepThrows { throw CancellationError() }
            },
            moves: moves
        ))
        let model = PlainpostSyncSettingsModel(sync: sync, accountsNeedingSignIn: { ["only@node.example"] }, nodeMailAccounts: { nodeAccounts }, now: { now })
        // The background erase poll ends with the test.
        addTeardownBlock { @MainActor in sync.eraseFollowing?.cancel() }
        return Harness(model: model, sync: sync, central: central, performer: performer, journal: journal, device: device, signIn: AppleSignInDriver(sync))
    }

    private func confirmAndErase(_ h: Harness) async {
        h.model.confirmErase()
        await h.model.erase()
    }

    private func erased(_ h: Harness) -> [(id: String, authorization: Data?, order: NodeSignedDocumentV1?)] { h.central.erases }

    // MARK: Erase

    func testEraseSignsInAgainCarriesTheOrderAndLeavesTheNode() async throws {
        let h = harness()
        h.performer.order = try Self.order().encoded
        h.model.confirmErase()
        XCTAssertEqual(h.model.erase, .confirming)
        await h.model.erase()

        XCTAssertEqual(h.device.applePrompts, 1, "one Apple prompt")
        XCTAssertEqual(Array(h.central.calls.prefix(2)), ["begin", "finish"])
        XCTAssertEqual(erased(h).count, 1)
        XCTAssertEqual(erased(h).first?.id, "t-1")
        XCTAssertEqual(erased(h).first?.order?.encoded, try Self.order().encoded, "the order bytes from .linkDeletionOrder")
        let names = h.performer.names
        XCTAssertEqual(names, ["eraseAuthorization", "linkDeletionOrder", "leaveErasedHostedNode"])
        XCTAssertEqual(h.model.erase, .finishingUp)
        XCTAssertEqual(PlainpostSyncCopy.eraseFinishing, "Finishing up: returning snoozed mail to your inbox.")
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
        XCTAssertTrue(h.model.showsPanel)
    }

    func testEraseCarriesAFreshAuthorizationFromTheNode() async throws {
        let h = harness()
        h.performer.authorizations = [Self.authorization, Self.secondAuthorization]
        h.central.eraseAnswers = [.failure(.refused(.eraseAuthorizationInvalid)), .success(Self.tenant(.erasing))]
        await confirmAndErase(h)

        let names = h.performer.names
        XCTAssertEqual(names.first, "eraseAuthorization", "asked of the Node before any erase")
        XCTAssertEqual(names.filter { $0 == "eraseAuthorization" }.count, 2, "a refused authorization fetches one new one")
        XCTAssertEqual(erased(h).map(\.authorization), [Self.authorization, Self.secondAuthorization], "one retry with the fresh bytes")
        XCTAssertEqual(h.model.erase, .finishingUp)
    }

    func testASecondRefusedAuthorizationFails() async {
        let h = harness()
        h.performer.authorizations = [Self.authorization, Self.secondAuthorization]
        h.central.eraseAnswers = [.failure(.refused(.eraseAuthorizationRequired))]
        h.central.statuses = [.success(Self.status())]
        await confirmAndErase(h)

        XCTAssertEqual(erased(h).count, 2, "one retry only")
        XCTAssertEqual(h.model.erase, .failed("Erasing didn’t finish. Try again."))
        XCTAssertFalse(h.performer.names.contains("leaveErasedHostedNode"))
        XCTAssertNil(h.journal.value.erasingTenantID, "an erase that didn't happen is forgotten")
    }

    func testEraseWithoutALinkSendsNoOrder() async {
        let h = harness()
        await confirmAndErase(h)

        XCTAssertEqual(erased(h).count, 1)
        XCTAssertEqual(erased(h).first?.authorization, Self.authorization)
        XCTAssertNil(erased(h).first?.order ?? nil, "no deletionOrder")
        XCTAssertFalse(h.performer.names.contains { $0 == "linkChallenge" || $0 == "installLink" || $0 == "turnOffNotifications" })
        XCTAssertEqual(h.performer.names.last, "leaveErasedHostedNode")
    }

    func testANodeWithoutAnAuthorizationSendsNoErase() async {
        let h = harness()
        h.performer.authorizations = []
        await confirmAndErase(h)

        XCTAssertTrue(erased(h).isEmpty)
        XCTAssertEqual(h.model.erase, .failed(PlainpostSyncCopy.eraseFailed))
    }

    func testASuspendedAccountCanStillErase() async {
        let h = harness()
        h.central.statuses = [.success(Self.status(.suspended))]
        await confirmAndErase(h)

        XCTAssertEqual(erased(h).count, 1)
        XCTAssertEqual(h.model.erase, .finishingUp)
    }

    func testAnEraseWhoseAnswerWasLostContinuesWhenStatusSaysErasing() async {
        let h = harness()
        h.central.eraseAnswers = [.failure(.unreachable(retryAfter: nil))]
        h.central.statuses = [.success(Self.status()), .success(Self.status(.erasing, Self.tenant(.erasing)))]
        await confirmAndErase(h)

        XCTAssertEqual(erased(h).count, 1, "never sent again")
        XCTAssertEqual(h.performer.names.last, "leaveErasedHostedNode")
        XCTAssertEqual(h.model.erase, .finishingUp)
    }

    func testAnUnreachableEraseSaysSo() async {
        let h = harness()
        h.central.eraseAnswers = [.failure(.unreachable(retryAfter: nil))]
        h.central.statuses = [.success(Self.status()), .success(Self.status())]
        await confirmAndErase(h)

        XCTAssertEqual(h.model.erase, .failed("Couldn’t reach Plainpost Sync."))
        XCTAssertNil(h.journal.value.erasingTenantID)
    }

    func testACancelledSignInErasesNothing() async {
        let h = harness()
        h.device.appleCancels = true
        await confirmAndErase(h)

        XCTAssertEqual(h.model.erase, .idle)
        XCTAssertTrue(erased(h).isEmpty)
        XCTAssertTrue(h.performer.commands.isEmpty)
    }

    /// A finished erase ends hosted membership, so the app's remembered hosted wording goes too.
    func testAFinishedEraseEndsTheHostedWording() async throws {
        let h = harness()
        h.performer.onLeave = { [device = h.device] in
            device.nodeID = nil
            device.hosted = nil
        }
        let suite = "PlainpostSyncSettingsModelTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set(true, forKey: NodeWordingStore.hostedKey)
        let store = NodeWordingStore()
        store.follow(h.model.sync, persistingIn: defaults)
        XCTAssertEqual(store.wording, .hosted)
        await confirmAndErase(h)
        h.central.tenants = [.success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertEqual(store.wording, .selfHost)
        XCTAssertNil(defaults.object(forKey: NodeWordingStore.hostedKey))
    }

    /// Once an erase is done this device holds no Node, so Turn on opens (after a relaunch too,
    /// when nothing remembers the Node was hosted), also when leaving the erased Node failed
    /// while the erase was underway.
    func testTurnOnOpensOnceAnEraseIsDone() async {
        for failures in [0, 2] {
            let h = harness()
            h.performer.leaveFailures = failures
            h.performer.onLeave = { [device = h.device] in device.nodeID = nil }
            await confirmAndErase(h)
            h.central.tenants = [.success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
            await h.model.refreshErase()
            XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]), "failures: \(failures)")
            XCTAssertNil(h.device.nodeID, "the erased Node is left (failures: \(failures))")
            // A relaunch: the erased Node's status can't say it was hosted.
            h.device.hosted = nil
            await h.sync.resumeIfNeeded()
            h.sync.present(.settings)
            XCTAssertEqual(h.sync.presentedEntry, .settings, "failures: \(failures)")
        }
    }

    /// A device that left the erased Node and joined another one meanwhile keeps that new
    /// membership: the poll finishes the erase without leaving anything.
    func testAFinishedEraseNeverLeavesANodeJoinedSince() async {
        let h = harness()
        h.performer.onLeave = { [device = h.device] in device.nodeID = nil }
        await confirmAndErase(h)
        XCTAssertNil(h.device.nodeID)
        // Joined another Node with a code before the poll read the erase as done.
        h.device.nodeID = "22222222-2222-4222-8222-222222222222"
        h.performer.state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [])
        let leavesBefore = h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count
        h.central.tenants = [.success(Self.tenant(.erasing)), .success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertEqual(h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count, leavesBefore, "the new Node's membership is kept")
        XCTAssertEqual(h.device.nodeID, "22222222-2222-4222-8222-222222222222")
    }

    /// Central names no Node for the erased tenant and the local Node is self-hosted (its status
    /// lists no hosted state): its membership is kept, and the erase still finishes.
    func testAnEraseWithoutANodeIDNeverLeavesASelfHostedNode() async {
        let h = harness()
        await confirmAndErase(h)
        let leavesBefore = h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count
        h.device.hosted = nil
        h.central.tenants = [.success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100), nodeID: nil))]
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertEqual(h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count, leavesBefore, "the self-hosted Node is kept")
        XCTAssertEqual(h.device.nodeID, Self.nodeID)

        // The same, with the local Node's status listing it as hosted: that Node is left.
        let hosted = harness()
        await confirmAndErase(hosted)
        let before = hosted.performer.names.filter { $0 == "leaveErasedHostedNode" }.count
        hosted.central.tenants = [.success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100), nodeID: nil))]
        await hosted.model.refreshErase()
        XCTAssertEqual(hosted.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertGreaterThan(hosted.performer.names.filter { $0 == "leaveErasedHostedNode" }.count, before)
    }

    func testTheConfirmationShowsOnceTheKeyIsDestroyed() async {
        let h = harness()
        await confirmAndErase(h)
        h.central.tenants = [.success(Self.tenant(.erasing)), .success(Self.tenant(.erasing)), .success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await h.model.refreshErase()

        XCTAssertEqual(h.central.calls.filter { $0 == "tenant" }.count, 3)
        XCTAssertEqual(h.device.sleeps, [.seconds(5), .seconds(5)], "every 5 s")
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertEqual(PlainpostSyncCopy.eraseDone, "Your messages are deleted now. Backup copies are deleted within 30 days.")
        XCTAssertNil(h.journal.value.erasingTenantID)
        XCTAssertTrue(h.model.showsPanel, "the confirmation stays")

        // m6: the confirmation comes back after a relaunch until it is closed.
        let relaunched = harness(journal: h.journal)
        XCTAssertEqual(relaunched.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        relaunched.model.acknowledgeErase()
        XCTAssertEqual(relaunched.model.erase, .idle)
        XCTAssertEqual(relaunched.journal.value, PlainpostSyncJournal(), "a later Turn on starts from the beginning")
    }

    func testAfterEraseTheGmailRevokeLinkAndAccountsToAddAgainShow() async {
        let journal = Journal()
        journal.value.appPasswordAccounts = ["oleg@gmail.example"]
        let h = harness(journal: journal)
        await confirmAndErase(h)
        h.central.tenants = [.success(Self.tenant(.erased, keyDestroyedAt: Date()))]
        await h.model.refreshErase()

        XCTAssertEqual(h.model.erase, .done(revokeGmail: true, addAgain: ["only@node.example"]))
        XCTAssertEqual(PlainpostSyncCopy.revokeAppPassword, "Revoke the Gmail app password")
        XCTAssertEqual(PlainpostSyncCopy.addAgain(email: "only@node.example"), "Add only@node.example again to read it here.")
    }

    func testEraseConfirmationLinksToMicrosoftPermissions() async {
        let journal = Journal()
        journal.value.outlookAccounts = ["ada@outlook.example"]
        let h = harness(journal: journal)
        XCTAssertFalse(h.model.offersMicrosoftPermissions, "only once the erase is done")
        await confirmAndErase(h)
        h.central.tenants = [.success(Self.tenant(.erased, keyDestroyedAt: Date()))]
        await h.model.refreshErase()
        XCTAssertTrue(h.model.offersMicrosoftPermissions)
        XCTAssertEqual(PlainpostSyncCopy.microsoftPermissionsPersonal, "Review app permissions for a personal Microsoft account")
        XCTAssertEqual(PlainpostSyncCopy.microsoftPermissionsWork, "Review app permissions for a work or school account")
        XCTAssertEqual(PlainpostSyncCopy.microsoftPermissionsPersonalURL.host, "account.live.com")
        XCTAssertEqual(PlainpostSyncCopy.microsoftPermissionsWorkURL.host, "myapplications.microsoft.com")
        h.model.acknowledgeErase()
        XCTAssertTrue(journal.value.outlookAccounts.isEmpty)
        XCTAssertFalse(h.model.offersMicrosoftPermissions)
    }

    func testEraseProgressSurvivesARelaunch() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        journal.value.addAgainAccounts = ["only@node.example"]
        let h = harness(journal: journal)
        h.device.hosted = nil
        XCTAssertTrue(h.model.showsPanel)
        XCTAssertEqual(h.model.erase, .idle, "not \"Finishing up\" before the tenant confirms it")

        h.central.tenants = [.success(Self.tenant(.erasing)), .success(Self.tenant(.erasing, keyDestroyedAt: Date()))]
        await h.model.refreshErase()
        XCTAssertEqual(h.central.calls.filter { $0 == "tenant" }.count, 2)
        XCTAssertTrue(h.performer.names.contains("leaveErasedHostedNode"), "a Node not yet left is left")
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
    }

    func testAnEraseThatNeverReachedPlainpostSyncEndsAfterARelaunch() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal)
        h.central.tenants = [.success(Self.tenant(.ready))]
        await h.model.refreshErase()

        XCTAssertEqual(h.model.erase, .idle)
        XCTAssertNil(h.journal.value.erasingTenantID)
        XCTAssertFalse(h.performer.names.contains("leaveErasedHostedNode"))
    }

    /// C1 end to end: erase from Settings, the device leaves its Node and the page (with its
    /// panel) goes away; the sync model still finishes the erase. A relaunch then opens no flow
    /// and creates no tenant; Turn on, when tapped, does.
    func testAnEraseFinishesWithoutTheSettingsPageAndNeverTurnsOnByItself() async throws {
        let journal = Journal()
        // The turn-on this device made, ended at Ready long ago.
        journal.value = PlainpostSyncJournal(clientRequestID: UUID(), searchAnswered: true, accountsOffered: true)
        let h = harness(journal: journal)
        h.performer.onLeave = { [device = h.device] in
            device.nodeID = nil
            device.hosted = nil
        }
        h.central.tenants = [.success(Self.tenant(.erasing)), .success(Self.tenant(.erased, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await confirmAndErase(h)
        XCTAssertEqual(h.model.erase, .finishingUp)
        XCTAssertNil(h.device.nodeID, "left the erased Node: the page shows no panel now")

        // Nothing on the page calls the settings model again: the sync model's poll finishes.
        let follow = try XCTUnwrap(h.sync.eraseFollowing, "Erase starts the poll")
        await follow.value
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertNil(h.journal.value.erasingTenantID, "cleared on done")
        XCTAssertTrue(h.sync.settingsModel() === h.model, "the next Settings page shows the same confirmation")

        // A relaunch: the hosted session is still stored and Central says the tenant is erased.
        let relaunched = harness(journal: h.journal)
        relaunched.device.nodeID = nil
        relaunched.device.hosted = nil
        relaunched.central.statuses = [.success(Self.status(.active, Self.tenant(.erased)))]
        await relaunched.sync.resumeIfNeeded()
        await relaunched.sync.resumeIfNeeded() // a foreground
        XCTAssertNil(relaunched.sync.presentedEntry, "no flow opens")
        XCTAssertNil(relaunched.sync.eraseFollowing)
        XCTAssertFalse(relaunched.central.calls.contains("createTenant"))
        XCTAssertEqual(relaunched.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]), "the confirmation comes back")

        // Turn on, tapped.
        relaunched.sync.present(.settings)
        XCTAssertEqual(relaunched.sync.presentedEntry, .settings)
        await relaunched.sync.turnOn()
        XCTAssertEqual(relaunched.central.calls.filter { $0 == "createTenant" }.count, 1, "the tap creates the tenant")
        // Closing the old confirmation keeps the new turn-on's place.
        relaunched.model.acknowledgeErase()
        XCTAssertTrue(relaunched.journal.value.started)
        XCTAssertNil(relaunched.journal.value.eraseFinished)
    }

    /// C1: an erase journal from before this fix (never finished, the device already left its
    /// Node) is followed at launch: never the turn-on flow nor "Finishing up" in a sheet.
    func testALaunchWithAnUnfinishedEraseFollowsItWithoutTheFlow() async throws {
        let journal = Journal()
        // (Its turn-on had ended at Ready, as in the review's chain.)
        journal.value = PlainpostSyncJournal(erasingTenantID: "t-1", addAgainAccounts: ["only@node.example"])
        let h = harness(journal: journal)
        h.device.nodeID = nil
        h.device.hosted = nil
        h.central.statuses = [.success(Self.status(.active, Self.tenant(.erased)))]
        h.central.tenants = [.success(Self.tenant(.erased, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await h.sync.resumeIfNeeded()
        XCTAssertNil(h.sync.presentedEntry, "never the flow for an erase")
        let follow = try XCTUnwrap(h.sync.eraseFollowing)
        await follow.value
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertNil(h.journal.value.erasingTenantID)
        XCTAssertFalse(h.journal.value.started)
        await h.sync.resumeIfNeeded()
        XCTAssertNil(h.sync.presentedEntry)
        XCTAssertFalse(h.central.calls.contains("createTenant"))
        XCTAssertFalse(h.central.calls.contains("status"), "the resume asked Central for no route")
    }

    // MARK: Final review, round 2

    /// N1: a journal the previous build saved (no `dismissed`, no `erasingNodeID`) still decodes,
    /// with its erase and its confirmation.
    func testAJournalFromThePreviousBuildStillDecodes() throws {
        let suite = "PlainpostSyncJournalDecode.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let old = #"{"accountsOffered":true,"addAgainAccounts":["b@x.example"],"appPasswordAccounts":["a@x.example"],"eraseFinished":true,"erasingTenantID":"t-1","searchAnswered":true,"started":false}"#
        defaults.set(Data(old.utf8), forKey: UserDefaultsPlainpostSyncJournalStore.key)
        let journal = UserDefaultsPlainpostSyncJournalStore(defaults: defaults).load()
        XCTAssertEqual(journal, PlainpostSyncJournal(searchAnswered: true, accountsOffered: true, erasingTenantID: "t-1",
                                                     appPasswordAccounts: ["a@x.example"], addAgainAccounts: ["b@x.example"], eraseFinished: true))
        XCTAssertFalse(journal.dismissed)
        XCTAssertNil(journal.erasingNodeID)
    }

    /// N2: the journal still holds T1 (its poll's read in flight) when Turn on is tapped: T1 is
    /// settled first (confirmation shown, erase fields cleared), then T2 is asked for. T1's stale
    /// poll, finishing after, touches nothing of T2's.
    func testTurnOnSettlesAnEraseStillInTheJournalAndItsStalePollLeavesTheNewTurnOnAlone() async throws {
        let journal = Journal()
        journal.value = PlainpostSyncJournal(erasingTenantID: "t-1", erasingNodeID: Self.nodeID, addAgainAccounts: ["only@node.example"])
        let h = harness(journal: journal)
        h.device.nodeID = nil
        h.device.hosted = nil
        var ended = 0
        let subscription = h.sync.hostedMembershipEnded.sink { ended += 1 }
        defer { subscription.cancel() }
        let (gate, open) = AsyncStream<Void>.makeStream()
        h.central.tenantGate = gate
        h.central.tenants = [.success(Self.tenant(.erased, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100), nodeID: nil))]
        await h.sync.resumeIfNeeded()
        let stale = try XCTUnwrap(h.sync.eraseFollowing)
        for _ in 0 ..< 500 where !h.central.calls.contains("tenant") { try await Task.sleep(for: .milliseconds(2)) }
        XCTAssertTrue(h.central.calls.contains("tenant"), "the stale poll is reading")

        h.central.statuses = [.success(Self.status(.active, Self.tenant(.erased, nodeID: nil)))]
        h.sync.present(.settings)
        await h.sync.turnOn()
        let calls = h.central.calls
        let settle = try XCTUnwrap(calls.lastIndex(of: "tenant"))
        let create = try XCTUnwrap(calls.firstIndex(of: "createTenant"))
        XCTAssertLessThan(settle, create, "T1 is settled before T2 is asked for")
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]), "the confirmation shows")
        XCTAssertNil(h.journal.value.erasingTenantID)
        XCTAssertEqual(h.journal.value.eraseFinished, true)
        let request = try XCTUnwrap(h.journal.value.clientRequestID, "T2's request")
        XCTAssertTrue(h.journal.value.started)
        XCTAssertEqual(ended, 1, "no hosted Node now: the words go back")

        // T2's genesis made this device a member of T2's hosted Node; then T1's stale read lands.
        h.device.nodeID = "22222222-2222-4222-8222-222222222222"
        h.device.hosted = try NodeSyncHostedState(state: "active")
        h.performer.state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [])
        let leaves = h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count
        open.yield()
        open.finish()
        await stale.value
        XCTAssertEqual(h.journal.value.clientRequestID, request, "T2's journal survives")
        XCTAssertTrue(h.journal.value.started)
        XCTAssertEqual(h.performer.names.filter { $0 == "leaveErasedHostedNode" }.count, leaves, "T2's Node is kept")
        XCTAssertEqual(ended, 1, "T2's hosted words are kept")
    }

    /// N2 (b, c): a T1 poll that does finish after T2 began (a journal from an older build):
    /// only the erase fields change, the Node joined since is never left (Central names no Node
    /// and it isn't the one noted at the erase), and the hosted words stay.
    func testAFinishedEraseKeepsATurnOnStartedSinceAndItsNode() async throws {
        let journal = Journal()
        journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid, started: true, searchAnswered: true, erasingTenantID: "t-1",
                                             erasingNodeID: Self.nodeID, addAgainAccounts: ["only@node.example"])
        let h = harness(journal: journal)
        h.device.nodeID = "22222222-2222-4222-8222-222222222222"
        h.performer.state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [])
        var ended = 0
        let subscription = h.sync.hostedMembershipEnded.sink { ended += 1 }
        defer { subscription.cancel() }
        h.central.tenants = [.success(Self.tenant(.erased, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100), nodeID: nil))]
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        XCTAssertFalse(h.performer.names.contains("leaveErasedHostedNode"), "a Node joined since is never left")
        XCTAssertEqual(h.journal.value, PlainpostSyncJournal(clientRequestID: Self.uuid, started: true, searchAnswered: true,
                                                             addAgainAccounts: ["only@node.example"], eraseFinished: true))
        XCTAssertEqual(ended, 0, "this device is in a hosted Node now")
    }

    /// N5: a stale poll whose read is still in flight never holds back the poll of a new erase.
    func testANewEraseIsFollowedWhileAStaleReadIsInFlight() async throws {
        let journal = Journal()
        journal.value.erasingTenantID = "t-0"
        let h = harness(journal: journal)
        let (gate, open) = AsyncStream<Void>.makeStream()
        h.central.tenantGate = gate
        h.central.tenants = [.success(Self.tenant(.erasing, keyDestroyedAt: Date(timeIntervalSince1970: 1_800_000_100)))]
        await h.sync.resumeIfNeeded()
        let stale = try XCTUnwrap(h.sync.eraseFollowing)
        for _ in 0 ..< 500 where !h.central.calls.contains("tenant") { try await Task.sleep(for: .milliseconds(2)) }

        await confirmAndErase(h)
        let fresh = try XCTUnwrap(h.sync.eraseFollowing)
        XCTAssertNotEqual(fresh, stale, "the new erase's poll starts at once")
        await fresh.value
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
        open.yield()
        open.finish()
        await stale.value
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]), "the stale poll acts on nothing")
    }

    // MARK: Download my data

    func testDownloadMyDataJoinsTheNodeExportAndTheAccessAudit() async throws {
        let h = harness()
        let download = await h.model.downloadData()
        let document = try XCTUnwrap(download)

        XCTAssertEqual(PlainpostSyncDataDownload.filename, "Plainpost Sync data.json")
        let members = try NodeAccountRawJSON.members(document.data)
        XCTAssertEqual(members.keys.sorted(), ["accessAudit", "downloadedAt", "kind", "node"])
        XCTAssertEqual(members["node"], Self.exportBytes, "node bytes embedded unchanged")
        XCTAssertEqual(members["accessAudit"], Self.auditBytes, "audit bytes embedded unchanged")
        XCTAssertEqual(members["kind"], Data(#""plainpost-sync.data-download.v1""#.utf8))
        XCTAssertEqual(members["downloadedAt"], Data(#""2027-01-15T08:00:00Z""#.utf8))
        let text = String(decoding: document.data, as: UTF8.self)
        XCTAssertTrue(text.hasPrefix(#"{"accessAudit":"#), "canonical: members in byte order")
        XCTAssertEqual(h.central.audits, ["t-1"])
        XCTAssertNil(h.model.downloadMessage)
    }

    func testAFailedDownloadSaysSo() async {
        let h = harness()
        h.performer.exportFailure = .unavailable
        let download = await h.model.downloadData()

        XCTAssertNil(download)
        XCTAssertEqual(h.model.downloadMessage, "Couldn’t download your data. Try again.")
        XCTAssertTrue(h.central.audits.isEmpty)
    }

    /// Owner decision 2026-11-20: account data export is admin only. A member's device offers it disabled with the
    /// reason and sends nothing; an admin's offers it. One shared model: both apps.
    func testDownloadMyDataIsAdminOnly() async {
        let h = harness()
        XCTAssertTrue(h.model.canDownloadData, "an older service names no role: as before")
        h.performer.state.role = "member"
        await h.sync.page.load()
        XCTAssertFalse(h.model.canDownloadData)
        XCTAssertEqual(h.model.downloadAdminOnlyReason, "Only an admin can download this account’s data. Ask an admin to do it.")
        let download = await h.model.downloadData()
        XCTAssertNil(download)
        XCTAssertEqual(h.model.downloadMessage, NodeAccountCopy.downloadAdminOnly)
        XCTAssertFalse(h.performer.commands.contains(.dataExport), "nothing a member may not do is sent")
        XCTAssertTrue(h.central.audits.isEmpty)

        h.performer.state.role = "admin"
        await h.sync.page.load()
        XCTAssertTrue(h.model.canDownloadData)
        XCTAssertNil(h.model.downloadAdminOnlyReason)
        let admin = await h.model.downloadData()
        XCTAssertNotNil(admin)
    }

    /// The Node refuses a member's export (403, the service's `notAdmin`): the same reason, not "try again".
    func testANodesRefusalOfAMembersDownloadSaysWhy() async {
        let h = harness()
        h.performer.exportFailure = .notAdmin
        let download = await h.model.downloadData()
        XCTAssertNil(download)
        XCTAssertEqual(h.model.downloadMessage, NodeAccountCopy.downloadAdminOnly)
        XCTAssertTrue(h.central.audits.isEmpty)
    }

    func testAFailedAccessAuditFailsTheDownload() async {
        let h = harness()
        h.central.audit = .failure(.unreachable(retryAfter: nil))
        let download = await h.model.downloadData()

        XCTAssertNil(download)
        XCTAssertEqual(h.model.downloadMessage, PlainpostSyncCopy.downloadFailed)
    }

    // MARK: Search

    func testPerAccountSearchOverridesAreSentOneAtATime() async {
        let accounts = [
            NodeMailAccount(logicalMailboxID: Self.mailbox(1), providerIdentity: "ada@icloud.example", providerKind: "generic", isPrimary: true, state: .ready, mailboxes: []),
            NodeMailAccount(logicalMailboxID: Self.mailbox(2), providerIdentity: "oleg@gmail.example", providerKind: "gmail", isPrimary: false, state: .ready, mailboxes: []),
        ]
        let h = harness(nodeAccounts: accounts)
        h.performer.settings = PlainpostNodeSearchSettings(bodyIndex: true, accounts: [
            .init(logicalMailboxID: Self.mailboxID(1), override: "inherit", bodyIndex: true, rebuilding: false),
            .init(logicalMailboxID: Self.mailboxID(2), override: "off", bodyIndex: false, rebuilding: false),
        ])
        await h.model.loadSearch()
        XCTAssertTrue(h.model.bodyIndexDefault)
        XCTAssertEqual(h.model.searchRows, [
            .init(id: Self.mailboxID(1), email: "ada@icloud.example", override: .inherit),
            .init(id: Self.mailboxID(2), email: "oleg@gmail.example", override: .off),
        ], "rows labelled by providerIdentity")

        // Another device turned the default off meanwhile: the override doesn't revert it.
        h.performer.settings = PlainpostNodeSearchSettings(bodyIndex: false, accounts: h.performer.settings.accounts)
        await h.model.setOverride(.on, for: Self.mailboxID(2))
        let updates = h.performer.commands.compactMap { command -> PlainpostNodeSearchSettingsUpdate? in
            if case .updateSearchSettings(let update) = command { return update }
            return nil
        }
        XCTAssertEqual(updates.count, 1)
        XCTAssertEqual(updates.first?.bodyIndex, false, "the default as the Node holds it now")
        XCTAssertEqual(updates.first?.overrides.map(\.logicalMailboxID), [Self.mailboxID(2)], "one account")
        XCTAssertEqual(updates.first?.overrides.map(\.override), ["on"])
        XCTAssertEqual(h.model.searchRows.last?.override, .on)

        await h.model.setDefault(true)
        XCTAssertEqual(h.performer.commands.last, .updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [])))
        XCTAssertTrue(h.model.bodyIndexDefault)
    }

    // MARK: Finish connecting accounts

    func testFinishConnectingAccountsShowsWhileAnAccountIsLeft() {
        XCTAssertFalse(harness().model.offersFinishConnecting, "no move model")
        XCTAssertFalse(harness(accounts: []).model.offersFinishConnecting, "nothing left")
        let gmail = SyncNodeAccountMoveModel.Account(id: AccountID("a-gmail"), email: "oleg@gmail.example", kind: .gmail)
        XCTAssertTrue(harness(accounts: [gmail]).model.offersFinishConnecting, "an account still synced from this device")
        let outlook = SyncNodeAccountMoveModel.Account(id: AccountID("a-outlook"), email: "ada@outlook.example", kind: .outlook)
        XCTAssertTrue(harness(accounts: [outlook]).model.offersFinishConnecting, "Outlook moves too")

        let h = harness(accounts: [gmail])
        h.sync.checklist?.leaveOnDevice(gmail.id)
        XCTAssertFalse(h.sync.checklist?.unfinished.isEmpty ?? true)
        XCTAssertTrue(h.model.offersFinishConnecting, "a row left unfinished")
    }

    func testThePanelShowsOnAHostedNode() async {
        let h = harness()
        XCTAssertFalse(h.model.showsPanel, "not yet read")
        await h.sync.resumeIfNeeded()
        XCTAssertTrue(h.model.showsPanel)

        let own = harness()
        own.device.hosted = nil
        await own.sync.resumeIfNeeded()
        XCTAssertFalse(own.model.showsPanel, "a self-hosted Node")
    }

    // MARK: Fix round 1

    /// I1: a poll that started before an erase never acts on it.
    func testAStalePollNeverUndoesAnEraseStartedAfterIt() async throws {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"   // an earlier attempt whose outcome is unknown
        let h = harness(journal: journal)
        let (gate, open) = AsyncStream<Void>.makeStream()
        h.central.tenantGate = gate
        h.central.tenants = [.success(Self.tenant(.ready))]
        let poll = Task { await h.model.refreshErase() }
        for _ in 0 ..< 500 where !h.central.calls.contains("tenant") { try await Task.sleep(for: .milliseconds(2)) }
        XCTAssertTrue(h.central.calls.contains("tenant"), "the poll is reading")

        await confirmAndErase(h)
        XCTAssertEqual(h.model.erase, .finishingUp)
        // The new erase's own poll (the sync model's) is held back: this is about the stale one.
        h.sync.eraseFollowing?.cancel()
        open.yield()
        open.finish()
        await poll.value

        XCTAssertEqual(h.model.erase, .finishingUp, "the stale poll's \"ready\" doesn't end the new erase")
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
        XCTAssertEqual(h.journal.value.addAgainAccounts, ["only@node.example"])
    }

    /// I2: after a relaunch, a tenant that can't be read shows a failure with Erase still offered.
    func testARelaunchThatCantReadTheTenantSaysSoAndKeepsErase() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal)
        h.central.tenants = [.failure(.unreachable(retryAfter: nil))]
        await h.model.refreshErase()

        XCTAssertEqual(h.model.erase, .failed("Couldn’t reach Plainpost Sync."))
        XCTAssertEqual(h.central.calls.filter { $0 == "tenant" }.count, 1, "no silent loop")
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1", "kept until Central answers")
        h.model.confirmErase()
        XCTAssertEqual(h.model.erase, .confirming, "Erase is reachable")
    }

    /// n1: a status poll never closes the confirmation dialog the person opened, except to say the
    /// tenant really is being erased.
    /// I1: the dialog closes right after its Erase button; that dismissal must not cancel the erase.
    func testTheDialogClosingAfterTheEraseButtonDoesNotCancelTheErase() async {
        let h = harness()
        h.model.confirmErase()
        let task = h.model.requestErase()
        h.model.cancelErase() // SwiftUI's dismissal, before the deferred erase runs
        await task.value
        XCTAssertEqual(h.model.erase, .finishingUp)
        XCTAssertEqual(erased(h).count, 1)
    }

    func testClosingTheDialogWithoutEraseCancels() {
        let h = harness()
        h.model.confirmErase()
        h.model.cancelErase()
        XCTAssertEqual(h.model.erase, .idle)
    }

    func testAPollWithoutCentralLeavesAnOpenConfirmation() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal, hasCentral: false)
        h.model.confirmErase()
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .confirming, "the dialog stays")
    }

    func testAPollThatSeesTheTenantErasingClosesTheDialogIntoFinishingUp() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal)
        h.device.sleepThrows = true
        h.central.tenants = [.success(Self.tenant(.erasing))]
        h.model.confirmErase()
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .finishingUp)
    }

    func testAPollThatCantReadTheTenantLeavesAnOpenConfirmation() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal)
        h.central.tenants = [.failure(.unreachable(retryAfter: nil))]
        h.model.confirmErase()
        await h.model.refreshErase()
        XCTAssertEqual(h.model.erase, .confirming)
    }

    func testARelaunchThatNeedsSignInSaysSo() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        let h = harness(journal: journal)
        h.central.tenants = [.failure(.signInRequired)]
        await h.model.refreshErase()

        XCTAssertEqual(h.model.erase, .failed(PlainpostSyncCopy.unreachable))
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
    }

    func testATenantPlainpostSyncDoesntKnowEndsTheErase() async {
        let journal = Journal()
        journal.value.erasingTenantID = "t-1"
        journal.value.addAgainAccounts = ["only@node.example"]
        let h = harness(journal: journal)
        h.central.tenants = [.failure(.refused(.notFound))]
        await h.model.refreshErase()

        XCTAssertEqual(h.model.erase, .idle)
        XCTAssertNil(h.journal.value.erasingTenantID)
        XCTAssertEqual(h.journal.value.addAgainAccounts, [])
    }

    func testANetworkBlipWhileFinishingUpKeepsReading() async {
        let h = harness()
        await confirmAndErase(h)
        h.central.tenants = [.success(Self.tenant(.erasing)), .failure(.unreachable(retryAfter: nil)), .success(Self.tenant(.erasing, keyDestroyedAt: Date()))]
        await h.model.refreshErase()

        XCTAssertEqual(h.central.calls.filter { $0 == "tenant" }.count, 3)
        XCTAssertEqual(h.model.erase, .done(revokeGmail: false, addAgain: ["only@node.example"]))
    }

    /// m8: a lost answer whose status can't be read either keeps the erase in the journal.
    func testAnEraseWithUnknownOutcomeIsKeptForLater() async {
        let h = harness()
        h.central.eraseAnswers = [.failure(.unreachable(retryAfter: nil))]
        h.central.statuses = [.success(Self.status()), .failure(.unreachable(retryAfter: nil))]
        await confirmAndErase(h)

        XCTAssertEqual(h.model.erase, .failed(PlainpostSyncCopy.unreachable))
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
        XCTAssertFalse(h.performer.names.contains("leaveErasedHostedNode"))
    }

    /// m1: Erase again after an attempt that had in fact been taken goes straight to Finishing up.
    func testErasingAgainWhenItIsAlreadyUnderwayContinuesIt() async {
        let h = harness()
        h.central.statuses = [.success(Self.status(.erasing, Self.tenant(.erasing)))]
        await confirmAndErase(h)

        XCTAssertTrue(erased(h).isEmpty, "nothing sent again")
        XCTAssertEqual(h.performer.names, ["leaveErasedHostedNode"])
        XCTAssertEqual(h.model.erase, .finishingUp)
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
    }

    /// m2: another Apple ID's Plainpost Sync is never erased or downloaded from this device.
    func testAnotherAccountsTenantIsNeverUsed() async {
        let h = harness()
        h.central.statuses = [.success(Self.status(.active, Self.tenant(.ready, nodeID: "22222222-2222-4222-8222-222222222222")))]
        await confirmAndErase(h)
        XCTAssertTrue(erased(h).isEmpty)
        XCTAssertFalse(h.performer.names.contains("eraseAuthorization"))
        XCTAssertEqual(h.model.erase, .failed(PlainpostSyncCopy.eraseFailed))

        let download = await h.model.downloadData()
        XCTAssertNil(download)
        XCTAssertTrue(h.central.audits.isEmpty, "no other account's audit")
        XCTAssertEqual(h.model.downloadMessage, PlainpostSyncCopy.downloadFailed)
    }

    /// m5: the model erases only after the confirmation.
    func testEraseNeedsTheConfirmation() async {
        let h = harness()
        await h.model.erase()
        XCTAssertEqual(h.model.erase, .idle)
        XCTAssertTrue(h.central.calls.isEmpty)
    }
}
