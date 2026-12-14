import AuthenticationServices
import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI
import SwiftUI

/// P1-6 Task 7: turning on Plainpost Sync, from Sign in with Apple to a linked Node, its resume after
/// a relaunch, the second device, start over, and every failure row of spec §6.5.
@MainActor
final class PlainpostSyncModelTests: XCTestCase {
    // MARK: Fixtures

    nonisolated private static let file = #"{"capability":"paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU","capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","canonicalOrigin":"https://t-7f3a.eu.plainpost.dev:443","kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}"# + "\n"
    nonisolated private static let profile = try! SyncNodeBootstrapProfile.decode(Data(file.utf8))
    nonisolated private static let nodeID = "11111111-1111-4111-8111-111111111111"
    nonisolated private static let erasesAt = Date(timeIntervalSince1970: 1_800_000_000)

    nonisolated private static func tenant(_ state: HostedTenant.State, bootstrap: Bool = false, nodeID: String? = PlainpostSyncModelTests.nodeID, failure: HostedTenant.Failure? = nil, schedule: Date? = nil) -> HostedTenant {
        HostedTenant(id: "t-1", state: state, step: nil, failure: failure, origin: nil, nodeID: nodeID, bootstrap: bootstrap ? profile : nil, erase: nil, eraseScheduledAt: schedule, createdAt: Date(timeIntervalSince1970: 0))
    }

    nonisolated private static func status(_ account: HostedAccountState = .trial, _ tenant: HostedTenant?) -> HostedStatus {
        HostedStatus(account: account, entitlements: [], tenant: tenant, trialEndsAt: nil, renewsAt: nil)
    }

    nonisolated private static func session(_ token: String, signedInAgo: TimeInterval = 0) -> HostedSession {
        HostedSession(sessionToken: token, expiresAt: Date().addingTimeInterval(3600), refreshToken: "refresh-\(token)", refreshExpiresAt: Date().addingTimeInterval(86400 * 30), strongAuthAt: Date().addingTimeInterval(-signedInAgo), accountID: "acct-1")
    }

    nonisolated private static func uuid(_ n: Int) -> UUID { UUID(uuidString: String(format: "00000000-0000-4000-8000-%012d", n))! }

    // MARK: Fakes

    /// Central, scripted per call. A queue's last answer repeats.
    private final class FakeHostedCentral: HostedCentralServing, @unchecked Sendable {
        var calls: [String] = []
        var stored = true
        var current = PlainpostSyncModelTests.session("tok-1")
        var issued = 1
        var statuses: [Result<HostedStatus, HostedCentralError>] = []
        var finishes: [Result<Void, HostedCentralError>] = [.success(())]
        var creates: [Result<HostedTenant, HostedCentralError>] = [.success(PlainpostSyncModelTests.tenant(.provisioning, bootstrap: true))]
        var tenants: [Result<HostedTenant, HostedCentralError>] = []
        var redeems: [Result<HostedStatus, HostedCentralError>] = []
        var eraseAnswer = PlainpostSyncModelTests.tenant(.erased)
        var startOverAnswer = PlainpostSyncModelTests.tenant(.ready, schedule: PlainpostSyncModelTests.erasesAt)
        private(set) var requestIDs: [UUID] = []
        private(set) var erases: [(id: String, authorization: Data?, order: NodeSignedDocumentV1?)] = []
        private(set) var startOvers: [String] = []

        var registered: [String] = []
        var registerAnswer: HostedStatus?
        /// Holds every post at Central until the test opens it.
        var registerGate: Gate?
        func registerApple(signedTransaction: String) async throws -> HostedStatus {
            registered.append(signedTransaction)
            await registerGate?.wait()
            guard let registerAnswer else { throw HostedCentralError.unreachable(retryAfter: nil) }
            return registerAnswer
        }

        private func next<T>(_ queue: inout [Result<T, HostedCentralError>]) throws -> T {
            guard let first = queue.first else { throw HostedCentralError.untrusted }
            if queue.count > 1 { queue.removeFirst() }
            return try first.get()
        }

        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge {
            calls.append("begin")
            return HostedSessionChallenge(challengeID: "ch-\(calls.count)", nonce: Data(repeating: 7, count: 32), expiresAt: Date().addingTimeInterval(300))
        }

        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession {
            calls.append("finish")
            try next(&finishes)
            issued += 1
            current = PlainpostSyncModelTests.session("tok-\(issued)")
            stored = true
            return current
        }

        func hasSession() async -> Bool { calls.append("hasSession"); return stored }
        func session() async throws -> HostedSession { calls.append("session"); return current }
        /// Sends nothing (the client reads its Keychain), so it isn't a call.
        func signedInSession() async -> HostedSession? { stored ? current : nil }
        func status() async throws -> HostedStatus { calls.append("status"); return try next(&statuses) }
        func redeemInvite(_ code: String) async throws -> HostedStatus { calls.append("redeem"); return try next(&redeems) }

        func createTenant(clientRequestID: UUID) async throws -> HostedTenant {
            calls.append("createTenant")
            requestIDs.append(clientRequestID)
            return try next(&creates)
        }

        func tenant(id: String) async throws -> HostedTenant { calls.append("tenant"); return try next(&tenants) }

        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant {
            calls.append("eraseTenant")
            erases.append((id, eraseAuthorization, deletionOrder))
            return eraseAnswer
        }

        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { calls.append("accessAudit"); throw HostedCentralError.untrusted }

        func startOver(tenantID: String) async throws -> HostedTenant {
            calls.append("startOver")
            startOvers.append(tenantID)
            return startOverAnswer
        }

        func signOut() async { calls.append("signOut") }

        var emailBegins: [String] = []
        func beginEmail(address: String) async throws -> HostedEmail {
            calls.append("beginEmail")
            emailBegins.append(address)
            return HostedEmail(state: .pending, address: nil, pendingAddress: address)
        }

        func verifyEmail(code: String) async throws -> HostedEmail {
            calls.append("verifyEmail")
            return HostedEmail(state: .verified, address: emailBegins.last, pendingAddress: nil)
        }
    }

    /// What this device holds: its Node membership and its Node's `hosted` status.
    private final class Device: @unchecked Sendable {
        var nodeID: String?
        var hosted: NodeSyncHostedState?
        /// Thrown by the Node's status read.
        var hostedError: Error?
        var applePrompts = 0
        var appleErrors: [Error] = []
        var sleeps: [Duration] = []
        var requests = 0
    }

    /// The Node-account trust performer (`NodeAccountNotificationsPageTests` pattern).
    private final class Performer: PlainpostNodeTrustPerforming, @unchecked Sendable {
        let device: Device
        var state = PlainpostNodeAccountState.none
        var setUpFailure: PlainpostNodeTrustFailure?
        var cancelFailure: PlainpostNodeTrustFailure?
        /// The setup reached the Node but its answer was lost: a failure here, with the setup pending.
        var loseSetUpAnswer = false
        var resumeFailure: PlainpostNodeTrustFailure?
        var notificationsFailure: PlainpostNodeTrustFailure?
        /// Thrown by the link-state read (a cancelled task).
        var notificationsError: Error?
        var searchFailure: PlainpostNodeTrustFailure?
        var linked = false
        var challenge = Data()
        private(set) var commands: [PlainpostNodeTrustCommand] = []

        /// False: this account already holds a key, so the flow doesn't offer one.
        var offersRecoveryKey = false

        init(device: Device) { self.device = device }

        func member() {
            state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [.init(id: "6f000000-0000-4000-8000-000000000002", platform: "ios", label: "iPhone", isThisDevice: true)], hasRecoveryKey: !offersRecoveryKey)
            device.nodeID = PlainpostSyncModelTests.nodeID
        }

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            commands.append(command)
            switch command {
            case .setUp:
                if loseSetUpAnswer {
                    state = PlainpostNodeAccountState(setUpPending: true)
                    return PlainpostNodeTrustReply(state: state, failure: .unavailable)
                }
                if let setUpFailure { return PlainpostNodeTrustReply(state: state, failure: setUpFailure) }
                member()
                return PlainpostNodeTrustReply(state: state, outcome: .setUp)
            case .resumeSetUp:
                if let resumeFailure { return PlainpostNodeTrustReply(state: state, failure: resumeFailure) }
                member()
                return PlainpostNodeTrustReply(state: state, outcome: .setUp)
            case .notificationsState:
                if let notificationsError { throw notificationsError }
                if let notificationsFailure { return PlainpostNodeTrustReply(state: state, failure: notificationsFailure) }
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(PlainpostNodeNotifications(available: true, state: linked ? .on : .off)))
            case .linkChallenge:
                return PlainpostNodeTrustReply(state: state, outcome: .linkChallenge(challenge))
            case .installLink:
                linked = true
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(PlainpostNodeNotifications(available: true, state: .on, features: ["push"])))
            case .updateSearchSettings:
                return PlainpostNodeTrustReply(state: state, failure: searchFailure)
            case .cancelEraseSchedule:
                if let cancelFailure { return PlainpostNodeTrustReply(state: state, failure: cancelFailure) }
                return PlainpostNodeTrustReply(state: state, outcome: .eraseScheduleCancelled(true))
            default:
                return PlainpostNodeTrustReply(state: state)
            }
        }

        var setUps: Int { commands.filter { if case .setUp = $0 { return true } else { return false } }.count }
        var resumes: Int { commands.filter { $0 == .resumeSetUp }.count }
        var searchUpdates: [PlainpostNodeSearchSettingsUpdate] {
            commands.compactMap { if case .updateSearchSettings(let update) = $0 { return update } else { return nil } }
        }
        func sent(_ name: String) -> Bool { commands.contains { $0.description.hasPrefix(name) } }
    }

    private struct Authenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }

    private final class Journal: PlainpostSyncJournalStoring, @unchecked Sendable {
        var value = PlainpostSyncJournal()
        func load() -> PlainpostSyncJournal { value }
        func save(_ journal: PlainpostSyncJournal) { value = journal }
    }

    /// Central's link route for a hosted session: it records the Authorization header.
    private final class LinkCentral: AccountHTTPTransport, @unchecked Sendable {
        let key = P256.Signing.PrivateKey()
        private(set) var authorizations: [String] = []
        /// Answered 429 with this `Retry-After` first, once each.
        var busy: [String] = []

        var manifests: [AccountBootstrapManifest] {
            [try! AccountBootstrapManifest(rootKeyID: "root", manifestVersion: PositiveUInt64(1), notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", previousManifestDigest: nil, keys: [
                try! AccountBootstrapKey(keyID: "pagination-test", purpose: .trustPagination, publicKey: key.publicKey.x963Representation, notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", status: .active),
            ], rootSignature: Data(repeating: 1, count: 64))]
        }

        func send(_ request: URLRequest) async throws -> AccountHTTPResponse {
            authorizations.append(request.value(forHTTPHeaderField: "Authorization") ?? "")
            if !busy.isEmpty {
                return AccountHTTPResponse(statusCode: 429, headers: ["Retry-After": busy.removeFirst()], body: Data())
            }
            let fields = try NodeAccountRawJSON.exact(request.httpBody!, ["challenge", "kind"])
            let challenge = try CentralLinkChallengeV1.decode(NodeSignedDocumentV1.decode(fields["challenge"]!).payload)
            let payload = CentralLinkDocumentV1(accountID: challenge.accountID, challengeNonce: challenge.nonce, linkID: "4c1e0000-0000-4000-8000-00000000000a", mapped: false, nodeID: challenge.nodeID, nodeSigningKeyDigest: Data(SHA256.hash(data: challenge.nodeSigningPublicKey))).encoded
            let unsigned = try CentralDocumentV1(issuedAt: Date(), kind: CentralLinkKind.linkDocument, payload: payload, serverKeyID: "pagination-test", signature: Data(repeating: 1, count: 64))
            let document = try CentralDocumentV1(issuedAt: unsigned.issuedAt, kind: unsigned.kind, payload: payload, serverKeyID: "pagination-test", signature: AccountDeviceIdentity.normalizedLowS(key.signature(for: unsigned.transcript).rawRepresentation))
            let sealed = NodeAccountJSON.data([
                ("ciphertext", NodeAccountJSON.base64URL(Data(repeating: 3, count: 48))),
                ("credentialExpiresAt", NodeAccountJSON.string("2030-01-01T00:00:00Z")),
                ("ephemeralPublicKey", NodeAccountJSON.base64URL(P256.KeyAgreement.PrivateKey().publicKey.x963Representation)),
                ("nonce", NodeAccountJSON.base64URL(Data(repeating: 4, count: 12))),
            ])
            return AccountHTTPResponse(statusCode: 200, headers: [:], body: NodeAccountJSON.data([("kind", NodeAccountJSON.string(CentralLinkKind.linkResult)), ("link", NodeAccountJSON.raw(document.encoded)), ("sealedCredential", NodeAccountJSON.raw(sealed))]))
        }
    }

    nonisolated private static func challengeWire() throws -> Data {
        let node = P256.Signing.PrivateKey()
        let challenge = CentralLinkChallengeV1(accountID: try PlainpostAccountID("6f000000-0000-4000-8000-000000000001"), expiresAt: Date().addingTimeInterval(600), nodeAgreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation, nodeID: try AccountDeviceID(PlainpostSyncModelTests.nodeID), nodeSigningPublicKey: node.publicKey.x963Representation, nonce: Data(repeating: 8, count: 32))
        let document = try NodeSignedDocumentV1(kind: CentralLinkKind.challenge, payload: challenge.encoded, signature: AccountDeviceIdentity.normalizedLowS(node.signature(for: NodeAccountTranscript.document(kind: CentralLinkKind.challenge, payload: challenge.encoded)).rawRepresentation))
        return NodeAccountJSON.data([("challenge", NodeAccountJSON.raw(document.encoded)), ("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult))])
    }

    private struct Harness {
        let model: PlainpostSyncModel
        let central: FakeHostedCentral
        let performer: Performer
        let device: Device
        let journal: Journal
        let link: LinkCentral
        let signIn: AppleSignInDriver
        @MainActor var page: NodeAccountPageModel { model.page }
    }

    private func harness(turnOnOffered: Bool = true, member: Bool = false, accounts: [SyncNodeAccountMoveModel.Account]? = nil, platform: AccountPlatform = .ios, calendar: PlainpostSyncCalendarConsent? = nil, purchases: (any HostedPurchasing)? = nil) throws -> Harness {
        let central = FakeHostedCentral()
        let device = Device()
        let performer = Performer(device: device)
        performer.challenge = try Self.challengeWire()
        if member {
            performer.member()
            device.hosted = try NodeSyncHostedState(state: "active")
        }
        let journal = Journal()
        let link = LinkCentral()
        let manifests = link.manifests
        let moves = accounts.map { accounts in
            let moves = SyncNodeAccountMoveModel { _ in .moved }
            moves.refresh(directAccounts: accounts)
            return moves
        }
        let page = NodeAccountPageModel(dependencies: .init(performer: performer, authenticator: Authenticator(), deviceLabel: "iPhone", profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
        let model = PlainpostSyncModel(page: page, dependencies: .init(
            central: { central },
            centralOrigin: { URL(string: "https://plainpost-api.example.com") },
            appleSignIn: { _ in
                device.applePrompts += 1
                if !device.appleErrors.isEmpty { throw device.appleErrors.removeFirst() }
                return "apple.token"
            },
            linkVerify: { try BootstrapKeyManifestStore.verifyCentralDocument($0, manifests: manifests, now: Date()) },
            makeLinkClient: { try CentralLinkClient(origin: $0, transport: link) },
            localNodeID: { device.nodeID },
            hostedNodeState: {
                if let error = device.hostedError { throw error }
                return device.hosted
            },
            journal: journal,
            platform: platform,
            turnOnOffered: turnOnOffered,
            sleep: { device.sleeps.append($0) },
            newRequestID: {
                device.requests += 1
                return PlainpostSyncModelTests.uuid(device.requests)
            },
            moves: moves,
            connectCalendar: calendar,
            purchases: purchases
        ))
        return Harness(model: model, central: central, performer: performer, device: device, journal: journal, link: link, signIn: AppleSignInDriver(model))
    }

    private var readyMember: Result<HostedStatus, HostedCentralError> { .success(Self.status(.trial, Self.tenant(.ready))) }

    // MARK: The whole flow

    func testTurnOnSignsInOnceProvisionsAndRunsGenesisAndLink() async throws {
        let h = try harness()
        h.central.stored = false
        h.central.statuses = [.success(Self.status(.trial, nil)), readyMember]
        h.central.creates = [.success(Self.tenant(.provisioning))]
        h.central.tenants = [.success(Self.tenant(.provisioning, bootstrap: true))]
        h.model.present(.onboarding)
        XCTAssertEqual(h.model.step, .intro(notice: nil))

        await h.model.turnOn()

        XCTAssertEqual(h.device.applePrompts, 1, "one Apple prompt")
        XCTAssertEqual(h.central.calls.filter { $0 == "createTenant" }.count, 1)
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1)])
        XCTAssertEqual(h.journal.value.clientRequestID, Self.uuid(1), "saved before the call")
        XCTAssertTrue(h.journal.value.started)
        XCTAssertTrue(h.performer.commands.contains(.setUp(capabilityID: Self.profile.capabilityID, label: "iPhone", noOperatorAdmission: true)))
        XCTAssertTrue(h.performer.commands.contains(.linkChallenge))
        XCTAssertTrue(h.performer.sent("installLink"))
        XCTAssertEqual(h.link.authorizations, ["PlainpostHosted tok-2"], "the link carries the hosted session, not an Apple token")
        XCTAssertEqual(try h.page.dependencies.profileStore.load(), Self.profile, "the bootstrap went into the Server Setup slot")
        XCTAssertEqual(h.model.step, .search)
        XCTAssertEqual(h.model.stage, .settingUp)
        XCTAssertEqual(h.device.sleeps, [.seconds(1)], "the new tenant is polled every second")
    }

    func testCancellingAppleSignInGoesBackToTheSheet() async throws {
        let h = try harness()
        h.central.stored = false
        h.device.appleErrors = [ASAuthorizationError(.canceled)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .intro(notice: "Sign-in was cancelled."))
        XCTAssertEqual(h.central.calls, ["hasSession", "begin"], "no Central call after begin")
        XCTAssertEqual(h.model.presentedEntry, .onboarding, "the sheet stays")
    }

    func testAnInviteCodeThatDoesntWorkIsReEntered() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.inviteRequired, nil))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .invite(message: nil))

        h.central.redeems = [.failure(.refused(.inviteInvalid))]
        await h.model.submitInvite("NOPE")
        XCTAssertEqual(h.model.step, .invite(message: "That invite code doesn’t work."))
        XCTAssertFalse(h.central.calls.contains("createTenant"))

        h.central.redeems = [.success(Self.status(.active, nil))]
        h.central.statuses = [readyMember]
        await h.model.submitInvite("GOOD-CODE")
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1)])
        XCTAssertEqual(h.performer.setUps, 1)
        XCTAssertEqual(h.model.step, .search)
    }

    func testNetworkFailuresRetryWithBackoffThenSaySo() async throws {
        let h = try harness()
        h.central.statuses = [.failure(.unreachable(retryAfter: nil))]
        await h.model.turnOn()
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }.count, 4)
        XCTAssertEqual(h.device.sleeps, [.seconds(1), .seconds(2), .seconds(4)])
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .status))
    }

    func testRateLimitWaitsForRetryAfter() async throws {
        let h = try harness()
        h.central.statuses = [.failure(.unreachable(retryAfter: 7)), .success(Self.status(.trial, Self.tenant(.ready)))]
        await h.model.turnOn()
        XCTAssertEqual(h.device.sleeps.first, .seconds(7))
        XCTAssertEqual(h.model.step, .secondDevice)
    }

    func testAFailedProvisioningRetriesWithTheSameRequestID() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.trial, nil))]
        h.central.creates = [.success(Self.tenant(.failed, failure: .init(code: "placement_failed", retryable: true)))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .provision))

        h.central.creates = [.success(Self.tenant(.provisioning, bootstrap: true))]
        h.central.statuses = [readyMember]
        await h.model.retry()
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1), Self.uuid(1)], "the same request again")
        XCTAssertEqual(h.model.step, .search)
    }

    func testAFailedGenesisRetriesWhileTheBootstrapIsHeld() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true)))]
        h.performer.setUpFailure = .setUpRefused
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .genesis))

        h.performer.setUpFailure = nil
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true))), readyMember]
        await h.model.retry()
        XCTAssertEqual(h.performer.setUps, 2, ".setUp again")
        XCTAssertFalse(h.central.calls.contains("createTenant"))
        XCTAssertEqual(h.model.step, .search)
    }

    // MARK: Resume

    /// Review Focus: the app was killed after genesis was sent but before it was installed.
    func testRelaunchAfterGenesisWasSentFinishesItWithoutProvisioningAgain() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.performer.state = PlainpostNodeAccountState(setUpPending: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true))), readyMember]

        await h.model.resumeIfNeeded()

        XCTAssertTrue(h.performer.commands.contains(.resumeSetUp), "the page's resumeSetUp finishes the same genesis")
        XCTAssertEqual(h.performer.setUps, 0, "no new genesis")
        XCTAssertFalse(h.central.calls.contains("createTenant"), "never POST /v1/hosted/tenants again")
        XCTAssertEqual(h.journal.value.clientRequestID, Self.uuid(9))
        XCTAssertEqual(h.device.applePrompts, 0)
        // I2: the link waits for the person's tap (it may need Sign in with Apple).
        XCTAssertEqual(h.model.step, .finishSetUp)
        XCTAssertFalse(h.performer.sent("linkChallenge"))
        XCTAssertEqual(h.model.presentedEntry, .onboarding)
        await h.model.continueSetUp()
        XCTAssertTrue(h.performer.sent("installLink"))
        XCTAssertEqual(h.model.step, .search)
    }

    func testRelaunchAfterProvisioningResumesFromStatus() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning))), readyMember]
        h.central.tenants = [.success(Self.tenant(.provisioning)), .success(Self.tenant(.provisioning, bootstrap: true))]
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.device.sleeps, [.seconds(1), .seconds(1)])
        XCTAssertEqual(h.performer.setUps, 1, "genesis")
        XCTAssertFalse(h.central.calls.contains("createTenant"))
        XCTAssertEqual(h.model.step, .finishSetUp, "the link waits for a tap")
        await h.model.continueSetUp()
        XCTAssertEqual(h.model.step, .search)
    }

    func testResumeAsksNothingWhenTurnOnWasNeverStarted() async throws {
        let h = try harness()
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.central.calls, [], "zero Central calls")
        XCTAssertNil(h.model.presentedEntry)
        XCTAssertEqual(h.performer.commands, [])
    }

    /// Review Focus: the hosted session expires in the middle of the flow.
    func testSignInRequiredMidFlowReturnsToTheSameStep() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [
            .success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true))),
            .failure(.signInRequired),
            readyMember,
        ]
        await h.model.turnOn()
        XCTAssertEqual(h.device.applePrompts, 1, "one Apple prompt")
        XCTAssertEqual(h.central.calls, ["hasSession", "status", "status", "begin", "finish", "status", "session"])
        XCTAssertEqual(h.performer.setUps, 1, "genesis isn't repeated")
        XCTAssertTrue(h.performer.sent("installLink"), "link continues")
        XCTAssertEqual(h.link.authorizations, ["PlainpostHosted tok-2"], "with the new session")
        XCTAssertEqual(h.model.step, .search)
        XCTAssertEqual(h.model.stage, .settingUp)
    }

    func testAStaleSessionSignsInOnceBeforeLinking() async throws {
        let h = try harness(member: true)
        h.central.current = Self.session("tok-1", signedInAgo: 11 * 60)
        h.central.statuses = [readyMember]
        await h.model.turnOn()
        XCTAssertEqual(h.device.applePrompts, 1)
        XCTAssertEqual(h.central.calls, ["hasSession", "status", "session", "begin", "finish"])
        XCTAssertEqual(h.link.authorizations, ["PlainpostHosted tok-2"], "the new token")
        XCTAssertEqual(h.model.step, .search)
    }

    // MARK: Second device and start over

    func testASecondDeviceIsSentToJoinAndNeverProvisions() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready)))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .secondDevice)
        XCTAssertFalse(h.central.calls.contains("createTenant"))
        XCTAssertEqual(h.performer.setUps, 0)
        // Rulings (Start over): a ready tenant and no membership here, so start over is offered on
        // the second-device screen ("Don’t have your other devices? You can start over.").
        XCTAssertTrue(h.model.startOverAvailable)
        XCTAssertFalse(h.page.isJoinPresented)
        h.model.joinWithCode()
        XCTAssertTrue(h.page.isJoinPresented)
    }

    func testStartOverIsOfferedWithoutMembership() async throws {
        // A provisioning tenant whose genesis failed.
        let failed = try harness()
        failed.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        failed.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true)))]
        failed.performer.setUpFailure = .setUpRefused
        await failed.model.turnOn()
        XCTAssertEqual(failed.model.step, .failed(message: "Setting up didn’t finish.", retry: .genesis))
        XCTAssertTrue(failed.model.startOverAvailable)

        // A ready tenant.
        let ready = try harness()
        ready.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready)))]
        await ready.model.turnOn()
        XCTAssertTrue(ready.model.startOverAvailable)

        // A member device.
        let member = try harness(member: true)
        member.central.statuses = [readyMember]
        await member.model.turnOn()
        XCTAssertEqual(member.model.step, .search)
        XCTAssertFalse(member.model.startOverAvailable)

        // Before any status there is nothing to start over.
        XCTAssertFalse(try harness().model.startOverAvailable)
    }

    func testStartOverOfAReadyTenantSignsInFreshAndSchedules() async throws {
        let h = try harness()
        h.central.current = Self.session("tok-1", signedInAgo: 120)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready)))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .secondDevice)
        XCTAssertEqual(h.device.applePrompts, 0)

        await h.model.startOver()
        XCTAssertEqual(h.device.applePrompts, 1, "a fresh Sign in with Apple even with a 2-minute-old session")
        XCTAssertEqual(h.central.startOvers, ["t-1"])
        XCTAssertTrue(h.central.erases.isEmpty, "no eraseTenant")
        XCTAssertEqual(h.model.step, .startOverScheduled(Self.erasesAt))
        XCTAssertNil(h.model.startOverMessage)
        XCTAssertFalse(h.model.startOverAvailable, "already scheduled")

        // Next launch: Central says the same.
        h.journal.value.started = true
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready, schedule: Self.erasesAt)))]
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.step, .startOverScheduled(Self.erasesAt))
    }

    func testStartOverOfAProvisioningTenantErasesNow() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.trial, nil))]
        h.performer.setUpFailure = .setUpRefused
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .genesis))
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1)])
        XCTAssertTrue(h.model.startOverAvailable)

        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.erased)))]
        await h.model.startOver()
        XCTAssertEqual(h.central.erases.count, 1)
        XCTAssertEqual(h.central.erases.first?.id, "t-1")
        XCTAssertNil(h.central.erases.first?.authorization)
        XCTAssertNil(h.central.erases.first?.order)
        XCTAssertEqual(h.device.applePrompts, 0, "erased at once, no prompt")
        XCTAssertFalse(h.central.calls.contains("startOver"))
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1), Self.uuid(2)], "provisioning again with a new clientRequestID")
        XCTAssertEqual(h.journal.value.clientRequestID, Self.uuid(2))
    }

    /// C1: at a launch an erased tenant is never provisioned again; Turn on (a tap) does it.
    func testAfterTheScheduledEraseTheDeviceTurnsOnAgain() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.erased)))]
        await h.model.resumeIfNeeded()
        XCTAssertFalse(h.central.calls.contains("createTenant"), "never at a launch")
        XCTAssertEqual(h.model.step, .intro(notice: nil), "Turn on asks")
        XCTAssertEqual(h.performer.setUps, 0)

        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.erased))), readyMember]
        await h.model.turnOn()
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1)], "a new request")
        XCTAssertEqual(h.performer.setUps, 1)
        XCTAssertEqual(h.model.step, .search)
    }

    /// Review Focus: a start-over a member device didn't ask for.
    func testAMemberDeviceSeesAScheduledStartOverAndKeepsItsData() async throws {
        let h = try harness(member: true)
        let erasesAt = try NodeAccountTime.parse("2026-11-04T10:00:00Z")
        h.device.hosted = try NodeSyncHostedState(state: "active", eraseScheduledAt: erasesAt, eraseScheduleReason: "start_over")
        h.central.stored = false // an iPhone that joined with a code never signed in with Apple

        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.startOverNotice, erasesAt)
        XCTAssertEqual(h.central.calls, [], "zero Central calls")
        XCTAssertEqual(PlainpostSyncCopy.startOverBanner(erasesAt: erasesAt), "Someone chose Start over for your Plainpost Sync. It will be erased on \(erasesAt.formatted(date: .long, time: .omitted)).")

        await h.model.keepMyData()
        XCTAssertEqual(h.performer.commands, [.cancelEraseSchedule], "Keep my data goes to the Node")
        XCTAssertNil(h.model.startOverNotice)
        XCTAssertEqual(h.model.startOverMessage, "Start over was cancelled. Your data stays in Plainpost Sync.")
        XCTAssertEqual(h.central.calls, [], "never to Central")
        XCTAssertEqual(h.device.applePrompts, 0)

        // The Node no longer reports a schedule.
        h.device.hosted = try NodeSyncHostedState(state: "active")
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.startOverNotice)
    }

    func testKeepMyDataFailureSaysSo() async throws {
        let h = try harness(member: true)
        let erasesAt = try NodeAccountTime.parse("2026-11-04T10:00:00Z")
        h.device.hosted = try NodeSyncHostedState(state: "active", eraseScheduledAt: erasesAt, eraseScheduleReason: "start_over")
        await h.model.resumeIfNeeded()
        h.performer.cancelFailure = .unavailable
        await h.model.keepMyData()
        XCTAssertEqual(h.model.startOverMessage, "Couldn’t keep your data. Try again.")
        XCTAssertEqual(h.model.startOverNotice, erasesAt, "notice kept")
    }

    // MARK: Failure rows

    func testAnExpiredUnusedTenantIsProvisionedAgainWithANewRequest() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.erased)))]
        h.central.creates = [.success(Self.tenant(.failed))]
        await h.model.turnOn()
        XCTAssertEqual(h.central.requestIDs, [Self.uuid(1)])
        XCTAssertEqual(h.journal.value.clientRequestID, Self.uuid(1), "the new UUID is saved in the journal")
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .status))
    }

    func testASuspendedAccountSaysItIsTurnedOff() async throws {
        let suspended = try harness()
        suspended.central.statuses = [.success(Self.status(.suspended, Self.tenant(.ready)))]
        await suspended.model.turnOn()
        XCTAssertEqual(suspended.model.step, .failed(message: "Plainpost Sync is turned off for this account. Email support@plainpost.dev.", retry: .status))

        let refused = try harness()
        refused.central.statuses = [.success(Self.status(.trial, nil))]
        refused.central.creates = [.failure(.refused(.accountSuspended))]
        await refused.model.turnOn()
        XCTAssertEqual(refused.model.step, .failed(message: "Plainpost Sync is turned off for this account. Email support@plainpost.dev.", retry: .status))
    }

    func testAnAppleRefusalSignsInOnceMore() async throws {
        let h = try harness()
        h.central.stored = false
        h.central.finishes = [.failure(.refused(.appleRefused)), .success(())]
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready)))]
        await h.model.turnOn()
        XCTAssertEqual(h.central.calls.filter { $0 == "begin" }.count, 2)
        XCTAssertEqual(h.device.applePrompts, 2)
        XCTAssertEqual(h.model.step, .secondDevice, "continues")

        // Refused again: the sign-in reads as cancelled.
        let twice = try harness()
        twice.central.stored = false
        twice.central.finishes = [.failure(.refused(.appleRefused))]
        await twice.model.turnOn()
        XCTAssertEqual(twice.central.calls.filter { $0 == "begin" }.count, 2)
        XCTAssertEqual(twice.model.step, .intro(notice: "Sign-in was cancelled."))
        XCTAssertFalse(twice.central.calls.contains("status"))
    }

    func testTheFlowIsOfferedOnlyInBetaBuilds() throws {
        let off = try harness(turnOnOffered: false)
        off.model.present(.onboarding)
        XCTAssertNil(off.model.presentedEntry)
        off.model.present(.needsSyncSheet(.remindMe))
        XCTAssertNil(off.model.presentedEntry)
        off.model.present(.settings)
        XCTAssertNil(off.model.presentedEntry, "Settings opens it only on a hosted Node")

        let on = try harness()
        on.model.present(.needsSyncSheet(.sendLater))
        XCTAssertEqual(on.model.presentedEntry, .needsSyncSheet(.sendLater))
        on.model.dismiss()
        XCTAssertNil(on.model.presentedEntry)
    }

    /// Rulings: Turn on is never offered to a device that already belongs to a Node that isn't hosted
    /// (its own server); nothing is written and no sign-in begins.
    func testADeviceInItsOwnServerIsNeverOfferedTurnOn() async throws {
        let h = try harness()
        h.performer.member()
        h.device.hosted = nil
        h.model.present(.onboarding)
        XCTAssertNil(h.model.presentedEntry)
        await h.model.turnOn()
        XCTAssertEqual(h.central.calls, [], "no sign-in begun, no Central call")
        XCTAssertEqual(h.journal.value, PlainpostSyncJournal(), "no clientRequestID written")
        XCTAssertEqual(h.device.applePrompts, 0)
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.central.calls, [])

        // A device on a hosted Node opens Settings › Plainpost Sync in any build.
        let hosted = try harness(turnOnOffered: false, member: true)
        await hosted.model.resumeIfNeeded()
        hosted.model.present(.settings)
        XCTAssertEqual(hosted.model.presentedEntry, .settings)
        hosted.model.dismiss()
        hosted.model.present(.onboarding)
        XCTAssertNil(hosted.model.presentedEntry)
    }

    func testAnEraseUnderwayIsShownAndRemembered() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.erasing, Self.tenant(.erasing)))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .erasing)
        XCTAssertEqual(h.journal.value.erasingTenantID, "t-1")
    }

    func testTheReadyStepEndsTheResume() async throws {
        let h = try harness(member: true)
        h.performer.linked = true
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true, searchAnswered: true, accountsOffered: true)
        h.central.statuses = [readyMember]
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.step, .ready)
        XCTAssertEqual(h.model.stage, .ready)
        XCTAssertFalse(h.journal.value.started, "the next launch asks Central nothing")
        let calls = h.central.calls.count
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.central.calls.count, calls)
    }

    // MARK: Fix round 1

    /// The answer to genesis was lost (the Node has it, the page says failed): Try again sends
    /// `resumeSetUp` in the same process, never a new genesis or a new tenant.
    func testTryAgainAfterALostGenesisAnswerResumesTheSameSetUp() async throws {
        let h = try harness()
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(9), started: true)
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true)))]
        h.performer.loseSetUpAnswer = true
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .genesis))
        XCTAssertEqual(h.page.state?.setUpPending, true)
        XCTAssertFalse(h.model.startOverAvailable, "this device's genesis is still pending")

        // The first resume fails too; Try again still resumes.
        h.performer.resumeFailure = .unavailable
        await h.model.retry()
        XCTAssertEqual(h.performer.resumes, 1)
        XCTAssertEqual(h.model.step, .failed(message: "Setting up didn’t finish.", retry: .genesis))

        h.performer.resumeFailure = nil
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true))), readyMember]
        await h.model.retry()
        XCTAssertEqual(h.performer.resumes, 2, "resumeSetUp sent again")
        XCTAssertEqual(h.performer.setUps, 1, "no new genesis")
        XCTAssertFalse(h.central.calls.contains("createTenant"))
        XCTAssertEqual(h.model.step, .search)
    }

    /// A member whose Node can't say whether it is linked never skips the link nor ends the flow.
    func testAnUnreadableLinkStateStopsWithTryAgain() async throws {
        let h = try harness(member: true)
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true, searchAnswered: true, accountsOffered: true)
        h.performer.notificationsFailure = .unreachable
        h.central.statuses = [readyMember]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .link))
        XCTAssertTrue(h.journal.value.started, "not ended")
        XCTAssertFalse(h.performer.sent("installLink"))

        h.performer.notificationsFailure = nil
        await h.model.retry()
        XCTAssertTrue(h.performer.sent("installLink"), "the link step ran")
        XCTAssertEqual(h.model.step, .ready)
        XCTAssertTrue(h.journal.value.started, "Ready is still up")
        h.model.dismiss()
        XCTAssertFalse(h.journal.value.started)
    }

    /// Ruling: another device that sees the bootstrap (it didn't start this turn-on) is a second
    /// device; it never runs genesis, and may start over.
    func testAnotherDeviceSeeingTheBootstrapIsASecondDevice() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.provisioning, bootstrap: true)))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .secondDevice)
        XCTAssertEqual(h.performer.setUps, 0)
        XCTAssertNil(try h.page.dependencies.profileStore.load(), "the bootstrap never reaches this device's slot")
        XCTAssertTrue(h.model.startOverAvailable)
    }

    func testRetryAfterIsCappedAtAMinuteForCentralAndTheLink() async throws {
        let h = try harness(member: true)
        h.central.statuses = [.failure(.unreachable(retryAfter: 3600)), readyMember]
        h.link.busy = ["5"]
        await h.model.turnOn()
        XCTAssertEqual(h.device.sleeps, [.seconds(60), .seconds(5)], "Central's wait capped; the link's Retry-After honoured")
        XCTAssertEqual(h.model.step, .search)
        XCTAssertEqual(PlainpostSyncModel.delay(retryAfter: nil, attempt: 2), .seconds(4))
    }

    /// The sign-in sheet stays open on an Apple error that isn't a cancel, says so, and signs in on the next tap.
    func testAnAppleErrorThatIsNotACancelSaysCouldntReach() async throws {
        let h = try harness()
        h.signIn.closesWhenNotSignedIn = false
        h.central.stored = false
        h.device.appleErrors = [ASAuthorizationError(.failed)]
        h.central.statuses = [.success(Self.status(.trial, Self.tenant(.ready)))]
        let turnOn = Task { await h.model.turnOn() }
        var sheet: HostedSignInModel?
        for _ in 0 ..< 400 {
            if let shown = h.model.signInSheet, shown.message != nil, !shown.working { sheet = shown; break }
            await Task.yield()
        }
        let open = try XCTUnwrap(sheet)
        XCTAssertEqual(h.model.step, .signIn)
        XCTAssertEqual(open.message, "Couldn’t reach Plainpost Sync.")
        XCTAssertEqual(open.step, .choose)

        await open.signInWithApple()
        await turnOn.value
        XCTAssertEqual(h.device.applePrompts, 2)
        XCTAssertEqual(h.model.step, .secondDevice)
    }

    /// The founding device after genesis: its Node's status can't be read yet and Central can't be
    /// reached, but it started this turn-on, so the flow is still presented.
    func testAFounderWhoseFirstStatusFailsIsStillPresented() async throws {
        let h = try harness()
        h.performer.member()
        h.device.hosted = nil
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true)
        h.central.statuses = [.failure(.unreachable(retryAfter: nil))]
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .status))
        XCTAssertEqual(h.model.presentedEntry, .onboarding)
    }

    func testKeepMyDataSendsOneCancelAtATime() async throws {
        let h = try harness(member: true)
        h.device.hosted = try NodeSyncHostedState(state: "active", eraseScheduledAt: NodeAccountTime.parse("2026-11-04T10:00:00Z"), eraseScheduleReason: "start_over")
        await h.model.resumeIfNeeded()
        async let first: Void = h.model.keepMyData()
        async let second: Void = h.model.keepMyData()
        _ = await (first, second)
        XCTAssertEqual(h.performer.commands.filter { $0 == .cancelEraseSchedule }.count, 1)
        XCTAssertNil(h.model.startOverNotice)
    }

    // MARK: Task 8: the search question and the account checklist

    /// A linked member at the search question, with these accounts still on this device.
    private func atSearch(_ accounts: [SyncNodeAccountMoveModel.Account]? = [], platform: AccountPlatform = .ios, calendar: PlainpostSyncCalendarConsent? = nil, email: HostedEmail? = nil) async throws -> Harness {
        let h = try harness(member: true, accounts: accounts, platform: platform, calendar: calendar)
        h.performer.linked = true
        h.central.statuses = [.success(HostedStatus(account: .trial, entitlements: [], tenant: Self.tenant(.ready), trialEndsAt: nil, renewsAt: nil, email: email))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .search)
        return h
    }

    private let ann = SyncNodeAccountMoveModel.Account(id: AccountID("ann"), email: "ann@icloud.com", kind: .password)

    /// Ruling: the search question sets the tenant default only; overrides live in Settings.
    func testTheSearchQuestionSetsTheDefaultOnly() async throws {
        let h = try await atSearch([ann])
        await h.model.answerSearch(insideMessages: true)
        XCTAssertEqual(h.performer.searchUpdates, [PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [])])
        XCTAssertTrue(h.journal.value.searchAnswered)
        XCTAssertEqual(h.model.step, .accounts)
        XCTAssertEqual(h.model.stage, .connecting)
        XCTAssertEqual(h.model.checklist?.rows.map(\.id), [ann.id])
    }

    // MARK: The warning email

    private func atWarningEmail(_ accounts: [SyncNodeAccountMoveModel.Account]) async throws -> Harness {
        let h = try await atSearch(accounts, email: HostedEmail(state: .none, address: nil, pendingAddress: nil))
        await h.model.answerSearch(insideMessages: false)
        return h
    }

    func testTheWarningEmailStepFollowsTheSearchQuestion() async throws {
        let h = try await atWarningEmail([ann])
        XCTAssertEqual(h.model.step, .warningEmail)
        XCTAssertEqual(h.model.warningEmail.address, ann.email, "prefilled from this device's accounts")
    }

    func testARecoveryKeyIsOfferedAfterTheWarningEmailAndNotNowGoesOn() async throws {
        let h = try await atWarningEmail([ann])
        h.performer.offersRecoveryKey = true
        h.performer.member()
        await h.model.page.refresh()
        h.model.skipWarningEmail()
        XCTAssertEqual(h.model.step, .recoveryKey)
        h.model.recoveryKeyStepDone()
        XCTAssertTrue(h.journal.value.recoveryKeyAsked)
        XCTAssertEqual(h.model.step, .accounts)
        XCTAssertFalse(h.performer.commands.contains { if case .addRecoveryKey = $0 { true } else { false } }, "Not now adds no key")
    }

    func testNotNowFinishesTurnOn() async throws {
        let h = try await atWarningEmail([ann])
        h.model.skipWarningEmail()
        XCTAssertTrue(h.journal.value.warningEmailAsked)
        XCTAssertEqual(h.model.step, .accounts, "the flow goes on, and doesn't depend on a mail vendor")
        XCTAssertFalse(h.central.calls.contains("beginEmail"))
    }

    func testAVerifiedAddressMovesOnAndIsNotAskedAgain() async throws {
        let h = try await atWarningEmail([])
        h.model.warningEmail.address = "a@example.test"
        await h.model.warningEmail.sendCode()
        XCTAssertEqual(h.model.step, .warningEmail)
        h.model.warningEmail.code = "123456"
        await h.model.verifyWarningEmail()
        XCTAssertTrue(h.journal.value.warningEmailAsked)
        XCTAssertEqual(h.model.step, .ready)
    }

    func testANewRequestAsksAgain() throws {
        var journal = PlainpostSyncJournal(started: true, searchAnswered: true)
        journal.warningEmailAsked = true
        journal.resetForNewRequest(id: Self.uuid(9))
        XCTAssertFalse(journal.warningEmailAsked)
        XCTAssertFalse(journal.searchAnswered)
        XCTAssertEqual(journal.clientRequestID, Self.uuid(9))
    }

    func testASearchAnswerThatDoesntReachTheServerCanBeRetriedOrSkipped() async throws {
        let h = try await atSearch([ann])
        h.performer.searchFailure = .unreachable
        await h.model.answerSearch(insideMessages: false)
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .search))
        XCTAssertFalse(h.journal.value.searchAnswered)

        // Try again sends the same answer.
        h.performer.searchFailure = nil
        await h.model.retry()
        XCTAssertEqual(h.performer.searchUpdates, Array(repeating: PlainpostNodeSearchSettingsUpdate(bodyIndex: false, overrides: []), count: 2))
        XCTAssertTrue(h.journal.value.searchAnswered)
        XCTAssertEqual(h.model.step, .accounts)

        // Or the question is skipped: answered, nothing sent, the default stays off.
        let skipped = try await atSearch([ann])
        skipped.performer.searchFailure = .unreachable
        await skipped.model.answerSearch(insideMessages: true)
        skipped.model.skipSearch()
        XCTAssertEqual(skipped.performer.searchUpdates.count, 1, "skipping sends nothing")
        XCTAssertTrue(skipped.journal.value.searchAnswered)
        XCTAssertEqual(skipped.model.step, .accounts)
    }

    /// Once every ticked account is settled the flow is Ready; `started` stays until Ready is dismissed.
    func testSettlingTheChecklistShowsReadyUntilItIsDismissed() async throws {
        let h = try await atSearch([ann])
        h.model.skipSearch()
        XCTAssertEqual(h.model.step, .accounts)
        XCTAssertFalse(h.journal.value.accountsOffered)
        await h.model.checklist?.connectSelected()
        XCTAssertEqual(h.model.step, .ready)
        XCTAssertEqual(h.model.stage, .ready)
        XCTAssertTrue(h.journal.value.accountsOffered)
        XCTAssertTrue(h.journal.value.started, "until Ready is dismissed")
        h.model.dismiss()
        XCTAssertFalse(h.journal.value.started)
    }

    func testNothingToConnectGoesStraightToReady() async throws {
        let h = try await atSearch([])
        h.model.skipSearch()
        XCTAssertEqual(h.model.step, .ready)
        XCTAssertTrue(h.journal.value.accountsOffered)

        let noMoves = try await atSearch(nil)
        XCTAssertNil(noMoves.model.checklist, "no move model on the host")
        noMoves.model.skipSearch()
        XCTAssertEqual(noMoves.model.step, .ready)
    }

    /// The Calendar row is on both apps (the iPhone consents in its in-app browser), and Ready waits for it on each.
    func testTheCalendarRowIsOnBothApps() async throws {
        for platform in [AccountPlatform.macos, .ios] {
            let h = try await atSearch([ann], platform: platform, calendar: { .connected })
            XCTAssertEqual(h.model.checklist?.calendar?.state, .idle, "\(platform)")
            h.model.skipSearch()
            await h.model.checklist?.connectSelected()
            XCTAssertEqual(h.model.step, .accounts, "the Calendar row is still offered on \(platform)")
            XCTAssertFalse(h.journal.value.accountsOffered)
            await h.model.checklist?.connectCalendar()
            XCTAssertEqual(h.model.checklist?.calendar?.state, .connected, "\(platform)")
            XCTAssertEqual(h.model.step, .ready, "\(platform)")
            XCTAssertTrue(h.journal.value.accountsOffered)

            let skipped = try await atSearch([ann], platform: platform, calendar: { .connected })
            skipped.model.skipSearch()
            await skipped.model.checklist?.connectSelected()
            skipped.model.finishAccounts()
            XCTAssertEqual(skipped.model.step, .ready, "Continue passes an unused Calendar row on \(platform)")

            // A refused consent leaves the same failed row, with Google's words, on both.
            let denied = try await atSearch([ann], platform: platform, calendar: { .failed("Google Calendar access was denied.") })
            denied.model.skipSearch()
            await denied.model.checklist?.connectCalendar()
            XCTAssertEqual(denied.model.checklist?.calendar?.state, .failed("Google Calendar access was denied."), "\(platform)")
        }

        let noConsent = try await atSearch([ann], platform: .ios, calendar: nil)
        XCTAssertNil(noConsent.model.checklist?.calendar, "no row where the host has no consent")
        noConsent.model.skipSearch()
        await noConsent.model.checklist?.connectSelected()
        XCTAssertEqual(noConsent.model.step, .ready)
    }

    // MARK: Task 7 review carries

    func testResumeSetUpIsSentOnlyForAPendingSetUp() async throws {
        let h = try harness()
        await h.page.resumeSetUp()
        XCTAssertEqual(h.performer.resumes, 0, "nothing to resume")
        h.performer.state = PlainpostNodeAccountState(setUpPending: true)
        await h.page.refresh()
        await h.page.resumeSetUp()
        XCTAssertEqual(h.performer.resumes, 1)
    }

    /// A cancelled step never leaves a spinner: reopened, the flow offers Try again, which reads status.
    func testACancelledStepIsOfferedAgainWhenTheFlowReopens() async throws {
        let h = try harness(member: true)
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true)
        h.performer.notificationsError = CancellationError()
        h.central.statuses = [readyMember]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertFalse(h.performer.sent("installLink"))
        h.model.dismiss()

        h.model.present(.onboarding)
        XCTAssertEqual(h.model.presentedEntry, .onboarding)
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .status), "Try again, not a spinner")

        h.performer.notificationsError = nil
        await h.model.retry()
        XCTAssertTrue(h.performer.sent("installLink"))
        XCTAssertEqual(h.model.step, .search)
    }

    // MARK: Task 8 fix round 1

    func testClosingReadyByAnyMeansEndsTheTurnOn() async throws {
        let h = try await atSearch([ann])
        h.model.present(.onboarding)
        h.model.skipSearch()
        await h.model.checklist?.connectSelected()
        XCTAssertEqual(h.model.step, .ready)
        XCTAssertTrue(h.journal.value.started)
        h.model.presentation.wrappedValue = nil   // a swipe down
        XCTAssertNil(h.model.presentedEntry)
        XCTAssertFalse(h.journal.value.started)
    }

    func testTheHostAttachesItsMovesLater() async throws {
        let h = try harness(member: true, platform: .ios)
        XCTAssertNil(h.model.checklist)
        let moves = SyncNodeAccountMoveModel { _ in .moved }
        moves.refresh(directAccounts: [ann])
        h.model.attach(moves: moves, connectCalendar: { .connected })
        let first = try XCTUnwrap(h.model.checklist)
        XCTAssertEqual(first.rows.map(\.id), [ann.id])
        XCTAssertEqual(first.calendar?.state, .idle, "the iPhone has the row too")
        h.model.attach(moves: moves, connectCalendar: nil)
        XCTAssertTrue(h.model.checklist === first, "the same moves keep the checklist")
        XCTAssertNil(first.calendar, "a host without consent takes the row away")
        h.model.attach(moves: SyncNodeAccountMoveModel { _ in .moved }, connectCalendar: nil)
        XCTAssertFalse(h.model.checklist === first)
        h.model.attach(moves: nil, connectCalendar: nil)
        XCTAssertNil(h.model.checklist, "no move offers while the iPhone blocks a switch (M10)")
        h.model.attach(moves: moves, connectCalendar: nil)
        XCTAssertEqual(h.model.checklist?.rows.map(\.id), [ann.id], "back once the switch is allowed")

        let mac = try harness(member: true, platform: .macos)
        mac.model.attach(moves: moves, connectCalendar: { .connected })
        XCTAssertEqual(mac.model.checklist?.calendar?.state, .idle)
    }

    /// M6: Turn on on a member device whose Node status can't be read says so instead of doing
    /// nothing, and asks Central nothing.
    func testTurnOnSaysSoWhenTheNodesStatusCantBeRead() async throws {
        let h = try harness(member: true)
        h.device.hostedError = URLError(.notConnectedToInternet)
        h.model.present(.onboarding)
        await h.model.turnOn()

        XCTAssertEqual(h.model.step, .intro(notice: "Couldn’t reach Plainpost Sync."))
        XCTAssertTrue(h.central.calls.isEmpty, "nothing sent to Central")
        XCTAssertFalse(h.journal.value.started)

        h.device.hostedError = nil
        h.central.statuses = [readyMember]
        h.performer.linked = true
        await h.model.turnOn()
        XCTAssertNotEqual(h.model.step, .intro(notice: "Couldn’t reach Plainpost Sync."), "Turn on asks again")
        XCTAssertTrue(h.journal.value.started)
    }

    /// A Node whose status can't be read at a resume keeps what was last read (Settings keeps
    /// showing Plainpost Sync).
    func testAResumeThatCantReadTheNodeKeepsWhatItKnew() async throws {
        let h = try harness(member: true)
        await h.model.resumeIfNeeded()
        XCTAssertTrue(h.model.memberOfHostedNode)
        h.device.hostedError = URLError(.notConnectedToInternet)
        await h.model.resumeIfNeeded()
        XCTAssertTrue(h.model.memberOfHostedNode, "unchanged")
        h.device.hostedError = nil
        h.device.hosted = nil
        await h.model.resumeIfNeeded()
        XCTAssertFalse(h.model.memberOfHostedNode, "a Node that isn't hosted")
    }

    // MARK: Final review

    /// I1: Not now (or any close before Ready) keeps the flow closed at every later launch and
    /// foreground; it opens again only from an entry point the person picks.
    func testNotNowKeepsTheFlowClosedUntilThePersonOpensIt() async throws {
        let h = try harness()
        h.central.stored = false
        h.device.appleErrors = [ASAuthorizationError(.canceled)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .intro(notice: "Sign-in was cancelled."))
        XCTAssertTrue(h.journal.value.started)
        h.model.dismiss() // Not now
        XCTAssertTrue(h.journal.value.dismissed)

        let calls = h.central.calls.count
        await h.model.resumeIfNeeded() // a foreground
        await h.model.resumeIfNeeded() // a launch
        XCTAssertNil(h.model.presentedEntry, "never opens by itself")
        XCTAssertEqual(h.central.calls.count, calls, "asks Central nothing")

        h.model.present(.settings)
        XCTAssertEqual(h.model.presentedEntry, .settings, "Settings opens it")
        XCTAssertFalse(h.journal.value.dismissed)
    }

    /// I1: a host's own sheet (the "Needs Plainpost Sync" sheet) closed before Ready is the same.
    func testClosingAHostsSheetBeforeReadyKeepsItClosed() async throws {
        let h = try harness(member: true)
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true)
        h.performer.notificationsFailure = .unreachable
        h.central.statuses = [readyMember]
        XCTAssertTrue(h.model.beginExternal(.needsSyncSheet(.remindMe)))
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Couldn’t reach Plainpost Sync.", retry: .link))
        h.model.endExternal()
        XCTAssertTrue(h.journal.value.dismissed)
        XCTAssertTrue(h.journal.value.started, "where it stands is kept for the next time")
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.presentedEntry)
    }

    /// I1: the checklist closed before Ready keeps its unfinished rows for Settings' Finish
    /// connecting accounts, which opens it at the checklist again (M3: read again, its stage).
    func testAChecklistClosedBeforeReadyStaysForSettings() async throws {
        let h = try await atSearch([ann])
        h.model.present(.onboarding)
        h.model.skipSearch()
        XCTAssertEqual(h.model.step, .accounts)
        h.model.dismiss()
        XCTAssertTrue(h.journal.value.dismissed)
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.presentedEntry)
        XCTAssertEqual(h.model.checklist?.rows.map(\.id), [ann.id], "the unfinished row stays")

        h.model.presentChecklist()
        XCTAssertEqual(h.model.presentedEntry, .settings)
        XCTAssertEqual(h.model.step, .accounts)
        XCTAssertEqual(h.model.stage, .connecting)
    }

    /// I2: a relaunch at the link step shows it with Try again: no Apple sheet, no link, until a tap.
    func testAResumeNeverLinksOrSignsInByItself() async throws {
        let h = try harness(member: true)
        h.central.current = Self.session("tok-1", signedInAgo: 11 * 60)
        h.journal.value = PlainpostSyncJournal(clientRequestID: Self.uuid(1), started: true)
        h.central.statuses = [readyMember]
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.device.applePrompts, 0, "no Apple sheet at a launch")
        XCTAssertFalse(h.central.calls.contains("session"), "link() never ran")
        XCTAssertFalse(h.performer.sent("linkChallenge"))
        XCTAssertEqual(h.model.step, .finishSetUp)
        XCTAssertEqual(PlainpostSyncCopy.finishSettingUp, "Finish setting up")
        XCTAssertEqual(PlainpostSyncCopy.continueButton, "Continue")
        XCTAssertEqual(h.model.presentedEntry, .onboarding, "the step shows with its button")

        await h.model.continueSetUp() // the tap
        XCTAssertEqual(h.device.applePrompts, 1)
        XCTAssertTrue(h.performer.sent("installLink"))
        XCTAssertEqual(h.model.step, .search)
    }

    // MARK: Lapse on a member device (P2-4)

    private static let lapseDate = Date(timeIntervalSince1970: 1_900_000_000)

    func testAPausedNodeShowsThePauseWithoutAskingCentral() async throws {
        let h = try harness(member: true)
        h.central.stored = false
        h.device.hosted = try NodeSyncHostedState(state: "paused", erasesAt: Self.lapseDate)
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.lapseNotice, .paused(erasesAt: Self.lapseDate))
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }, [], "no session, no request")
        XCTAssertEqual(h.device.applePrompts, 0)
    }

    func testAnActiveNodeWithAPauseDateIsGrace() async throws {
        let h = try harness(member: true)
        h.device.hosted = try NodeSyncHostedState(state: "active", pausesAt: Self.lapseDate)
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.lapseNotice, .grace(pausesAt: Self.lapseDate))
    }

    func testAPlainActiveNodeIsNoLapse() async throws {
        let h = try harness(member: true)
        h.device.hosted = try NodeSyncHostedState(state: "active")
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.lapseNotice)
    }

    /// A suspension has no renewal and no lapse's erase date: its own words, and Settings to go to.
    func testASuspendedNodeShowsItsOwnBannerWithoutAskingCentral() async throws {
        let h = try harness(member: true)
        h.central.stored = true
        h.device.hosted = try NodeSyncHostedState(state: "suspended", erasesAt: Self.lapseDate)
        await h.model.resumeIfNeeded()
        let banner = try XCTUnwrap(h.model.pausedBanner)
        XCTAssertEqual(banner.title, "Plainpost Sync is turned off for this account.")
        XCTAssertEqual(banner.detail, "Your mail stays in your email account. Email support@plainpost.dev.")
        XCTAssertFalse(banner.title.contains("paused"))
        XCTAssertEqual(banner.renew, .none)
        XCTAssertFalse(banner.offersErase, "Erase stays in Settings, which it opens")
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }, [])
        h.model.dismissPausedBanner()
        await h.model.refusedWhilePaused()
        XCTAssertNotNil(h.model.pausedBanner, "a refusal brings it back")
    }

    /// The Node answered but couldn't read its tenant's record (`hosted.state` "unknown"): what was
    /// last read stands, the banner stays closed, and it's still a hosted Node.
    func testANodeThatCouldNotReadItsLifecycleChangesNothing() async throws {
        let h = try harness(member: true)
        h.central.stored = false
        let erasesAt = try XCTUnwrap(NodeAccountTime.parse("2026-11-04T10:00:00Z"))
        h.device.hosted = try NodeSyncHostedState(state: "paused", erasesAt: Self.lapseDate, eraseScheduledAt: erasesAt, eraseScheduleReason: "start_over")
        await h.model.resumeIfNeeded()
        let settings = h.model.settingsModel()
        await settings.loadStatus()
        XCTAssertEqual(settings.hostedState, "paused")
        h.model.dismissPausedBanner()

        h.device.hosted = try NodeSyncHostedState(state: "unknown")
        await h.model.resumeIfNeeded()
        await settings.loadStatus()
        XCTAssertEqual(h.model.lapseNotice, .paused(erasesAt: Self.lapseDate))
        XCTAssertNil(h.model.pausedBanner, "a dismissal survives it")
        XCTAssertTrue(h.model.memberOfHostedNode)
        XCTAssertEqual(h.model.startOverNotice, erasesAt)
        XCTAssertEqual(settings.hostedState, "paused")

        h.device.hosted = try NodeSyncHostedState(state: "paused", erasesAt: Self.lapseDate)
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.pausedBanner, "the same pause read again stays closed")
    }

    /// A cold launch learns nothing while the Node can't be reached: no banner and no notice, and
    /// (Settings) no hosted panel until a read. Nothing is remembered across launches.
    func testAColdLaunchWithTheNodeUnreachableShowsNoLapse() async throws {
        let h = try harness(member: true)
        h.device.hosted = try NodeSyncHostedState(state: "paused", erasesAt: Self.lapseDate)
        h.device.hostedError = URLError(.notConnectedToInternet)
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.lapseNotice)
        XCTAssertNil(h.model.pausedBanner)
        XCTAssertFalse(h.model.memberOfHostedNode)
        h.device.hostedError = nil
        await h.model.resumeIfNeeded()
        XCTAssertNotNil(h.model.pausedBanner, "the first read shows it")
    }

    func testCentralAddsTheDateAndWhatItCanSellWithASession() async throws {
        let h = try harness(member: true)
        h.central.stored = true
        h.central.statuses = [.success(HostedStatus(account: .paused, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, erasesAt: Self.lapseDate, billing: HostedBilling(accountID: nil, offered: true, products: ["hosted_monthly"], sources: [], payingTwice: false, manage: nil)))]
        h.device.hosted = try NodeSyncHostedState(state: "paused")
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.lapseNotice, .paused(erasesAt: Self.lapseDate))
        XCTAssertEqual(h.model.renewAction, .purchase, "this harness is an iPhone")
    }

    private final class PurchaseStore: HostedPurchasing, @unchecked Sendable {
        var offerCalls = 0
        func offers(products: [String]) async throws -> [HostedOffer] {
            offerCalls += 1
            return products.map { HostedOffer(product: $0, displayPrice: "$3.99", period: "month", freeTrialDays: 30) }
        }
        func purchase(product: String, accountToken: UUID) async throws -> HostedPurchaseResult {
            .purchased(HostedPurchaseReceipt(id: "1", signedTransaction: "signed"))
        }
        func finish(_ receipt: HostedPurchaseReceipt) async {}
        func unfinished() async -> [HostedPurchaseReceipt] { [] }
        func currentEntitlements() async -> [HostedPurchaseReceipt] { [] }
        func sync() async throws {}
        func updates() -> AsyncStream<HostedPurchaseReceipt> { AsyncStream { $0.finish() } }
    }

    private static let offer = HostedBilling(accountID: "11111111-1111-4111-8111-111111111111", offered: true, products: ["hosted_monthly", "hosted_yearly"], sources: [], payingTwice: false, manage: nil)

    func testTurnOnWithNoAccountOffersAPlanThenMovesOnByItself() async throws {
        let store = PurchaseStore()
        let h = try harness(purchases: store)
        h.central.statuses = [.success(HostedStatus(account: .none, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: Self.offer))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        XCTAssertEqual(h.model.offers.map(\.product), ["hosted_monthly", "hosted_yearly"])
        h.model.present(.onboarding)
        h.central.registerAnswer = HostedStatus(account: .trial, entitlements: ["hosted_sync"], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: Self.offer)
        await h.model.buy(product: "hosted_monthly")
        XCTAssertEqual(h.central.registered, ["signed"])
        try await waitForProvisioning(h)
        XCTAssertEqual(h.central.requestIDs.count, 1, "provisioning follows the earlier tap, with no second one")
    }

    /// A store whose answers the test sets: what a purchase gives, the transactions a launch finds
    /// unfinished, and what arrives on `Transaction.updates` later.
    private final class LaterStore: HostedPurchasing, @unchecked Sendable {
        var result: HostedPurchaseResult = .pending
        var priced = true
        var purchases = 0
        private var pending: [HostedPurchaseReceipt] = []
        /// What a launch finds unfinished (`unfinished()`).
        var pendingOnes: [HostedPurchaseReceipt] {
            get { reads.withLock { pending } }
            set { reads.withLock { pending = newValue } }
        }
        // Made at once, not lazily: the model's listener asks for the stream on a task of its own while the test
        // approves on the main actor, and a lazy one made twice that way left the approval in a stream nobody read.
        private let (stream, continuation) = AsyncStream<HostedPurchaseReceipt>.makeStream()
        func offers(products: [String]) async throws -> [HostedOffer] {
            guard priced else { throw HostedCentralError.unreachable(retryAfter: nil) }
            return products.map { HostedOffer(product: $0, displayPrice: "$3.99", period: "month", freeTrialDays: nil) }
        }
        func purchase(product: String, accountToken: UUID) async throws -> HostedPurchaseResult {
            purchases += 1
            return result
        }
        func finish(_ receipt: HostedPurchaseReceipt) async {}
        private let reads = NSLock()
        private var unfinishedReadCount = 0
        /// How many times the model asked for what was paid and never finished.
        var unfinishedReads: Int { reads.withLock { unfinishedReadCount } }
        func unfinished() async -> [HostedPurchaseReceipt] {
            reads.withLock {
                unfinishedReadCount += 1
                return pending
            }
        }
        func currentEntitlements() async -> [HostedPurchaseReceipt] { [] }
        func sync() async throws {}
        func updates() -> AsyncStream<HostedPurchaseReceipt> { stream }
        func approve(_ receipt: HostedPurchaseReceipt) { continuation.yield(receipt) }
    }

    private static let none = HostedStatus(account: .none, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: offer)
    private static let paid = HostedStatus(account: .trial, entitlements: ["hosted_sync"], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: offer)
    /// What a read says once the turn-on's tenant exists.
    private static let paidProvisioning = HostedStatus(account: .trial, entitlements: ["hosted_sync"], tenant: tenant(.provisioning, bootstrap: true), trialEndsAt: nil, renewsAt: nil, billing: offer)

    /// Until the provisioning request the model starts on its own task went out. The bound is generous: a whole
    /// shared run on the simulator can hold that task back well past a second.
    private func waitForProvisioning(_ h: Harness) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while h.central.requestIDs.isEmpty, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    /// Apps review I5: the payment sheet, Face ID and sign-in pass the app through inactive, and the
    /// foreground that follows used to turn the plans back into Turn on.
    func testAForegroundKeepsTheSubscribeStep() async throws {
        let h = try harness(purchases: LaterStore())
        h.central.statuses = [.success(Self.none)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        await h.model.buy(product: "hosted_monthly")
        XCTAssertEqual(h.model.purchaseMessage, PlainpostSyncCopy.purchaseWaiting)
        await h.model.resumeIfNeeded()
        XCTAssertEqual(h.model.step, .subscribe)
        XCTAssertEqual(h.model.purchaseMessage, PlainpostSyncCopy.purchaseWaiting, "the words stay where they're drawn")
    }

    /// Apps review I5: Ask to Buy's approval comes later, on the store's updates, and moves the
    /// screen on from the earlier tap.
    func testAnApprovalArrivingLaterMovesTheScreenOn() async throws {
        let store = LaterStore()
        let h = try harness(purchases: store)
        h.central.statuses = [.success(Self.none)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        await h.model.buy(product: "hosted_monthly")
        XCTAssertEqual(h.model.step, .subscribe)
        h.central.registerAnswer = Self.paid
        h.central.statuses = [.success(Self.paidProvisioning)]
        store.approve(HostedPurchaseReceipt(id: "7", signedTransaction: "signed-7"))
        try await waitForProvisioning(h)
        XCTAssertEqual(h.central.registered, ["signed-7"])
        XCTAssertEqual(h.central.requestIDs.count, 1, "provisioning follows the earlier tap")
    }

    /// Issue #13: a transaction left unfinished is handed over at launch twice, by the launch's look
    /// and by the store's updates. Central hears of it once, and provisioning starts once.
    func testATransactionTheLaunchAndTheUpdatesBothHandOverIsPostedOnce() async throws {
        let store = LaterStore()
        let h = try harness(purchases: store)
        let gate = Gate()
        h.central.registerGate = gate
        addTeardownBlock { await gate.open() }
        let receipt = HostedPurchaseReceipt(id: "9", signedTransaction: "signed-9")
        store.pendingOnes = [receipt]
        store.approve(receipt)
        h.central.statuses = [.success(Self.none)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        h.central.registerAnswer = Self.paid
        h.central.statuses = [.success(Self.paidProvisioning)]
        // One post is at Central (held there) and the launch has looked; a second post of the same
        // transaction, from whichever path came second, would reach Central well within the wait.
        let deadline = ContinuousClock.now + .seconds(10)
        while h.central.registered.isEmpty || store.unfinishedReads == 0, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        try await Task.sleep(for: .milliseconds(500))
        XCTAssertEqual(h.central.registered, ["signed-9"], "posted once while the first post runs")
        await gate.open()
        try await waitForProvisioning(h)
        XCTAssertEqual(h.central.registered, ["signed-9"])
        XCTAssertEqual(h.central.requestIDs.count, 1, "provisioning starts once")
    }

    /// Apps review I5: a purchase interrupted before Central heard of it, finished at a launch,
    /// moves the screen on too.
    func testAnUnfinishedPurchaseFoundAtLaunchMovesTheScreenOn() async throws {
        let store = LaterStore()
        let h = try harness(purchases: store)
        h.central.statuses = [.success(Self.none)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        // The turn-on's billing started the purchases, and with them the launch's own look at what was left
        // unfinished, on a task of its own: the receipt is left there only once that look found nothing, or both
        // looks would post it and provisioning would start twice.
        let deadline = ContinuousClock.now + .seconds(10)
        while store.unfinishedReads == 0, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(store.unfinishedReads, 1, "the launch looked once")
        h.central.registerAnswer = Self.paid
        h.central.statuses = [.success(Self.paidProvisioning)]
        store.pendingOnes = [HostedPurchaseReceipt(id: "8", signedTransaction: "signed-8")]
        h.model.resumeUnfinishedPurchases()
        try await waitForProvisioning(h)
        XCTAssertEqual(h.central.requestIDs.count, 1)
    }

    /// Apps review I5: back from the web checkout, the Mac reads status again, and someone who
    /// has just paid isn't shown the plans again.
    func testTheMacMovesOnWhenItComesBackFromACheckout() async throws {
        let h = try harness(platform: .macos)
        h.central.statuses = [.success(Self.none)]
        h.model.present(.onboarding)
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        h.central.statuses = [.success(Self.paid), .success(Self.paidProvisioning)]
        await h.model.resumeIfNeeded()
        try await waitForProvisioning(h)
        XCTAssertEqual(h.central.requestIDs.count, 1, "the earlier tap carries over")
    }

    /// Apps review M7: no price, no buying, and the step says why.
    func testNoPriceNoPurchase() async throws {
        let store = LaterStore()
        store.priced = false
        let h = try harness(purchases: store)
        h.central.statuses = [.success(Self.none)]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .subscribe)
        XCTAssertFalse(h.model.canBuy("hosted_monthly"))
        await h.model.buy(product: "hosted_monthly")
        XCTAssertEqual(store.purchases, 0)
        XCTAssertEqual(h.model.purchaseMessage, PlainpostSyncCopy.pricesUnavailable)
        XCTAssertEqual(PlainpostSyncCopy.pricesUnavailable, "Prices aren’t available right now. Try again later.")
    }

    /// Apps review M3: a member device's launch read brings a beta's end to its banner, with no
    /// banner showing yet to run anything.
    func testTheLaunchReadBringsABetasEnd() async throws {
        let h = try harness(member: true)
        h.journal.value.billingKnown = true
        let ends = Date(timeIntervalSince1970: 1_900_000_000)
        h.central.statuses = [.success(HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: Self.offer, betaEndsAt: ends))]
        // What the presenter's launch task runs: no view needs to be on screen for it.
        await h.model.resumeIfNeeded()
        await h.model.readBillingAtLaunch()
        XCTAssertNotNil(h.model.betaEndingBanner)
        let reads = h.central.calls.filter { $0 == "status" }.count
        await h.model.readBillingAtLaunch()
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }.count, reads, "once a launch")
    }

    /// Review N5: with billing off, a launch on a member device asks Central nothing: the last
    /// status said nothing of billing, or none was read yet.
    func testWithBillingOffALaunchAsksCentralNothing() async throws {
        let h = try harness(member: true)
        h.central.statuses = [.success(HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil))]
        await h.model.resumeIfNeeded()
        await h.model.readBillingAtLaunch()
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }.count, 0, "no status read with billing never seen")
        // Settings reads once, and hears billing is off: the next launch still asks nothing.
        await h.model.refreshBillingInSettings()
        XCTAssertEqual(h.central.calls.filter { $0 == "status" }.count, 1)
        XCTAssertFalse(h.journal.value.billingKnown)
        let next = try harness(member: true)
        next.journal.value = h.journal.value
        next.central.statuses = h.central.statuses
        await next.model.resumeIfNeeded()
        await next.model.readBillingAtLaunch()
        XCTAssertEqual(next.central.calls.filter { $0 == "status" }.count, 0)
    }

    /// Review N5: once Central's status has carried billing, the next launch reads it again, so a
    /// beta's end still reaches its banner (apps review M3). A status without it stops that.
    func testALaunchReadsBillingOnlyOnceCentralHasShownIt() async throws {
        let h = try harness(member: true)
        let ends = Date(timeIntervalSince1970: 1_900_000_000)
        h.central.statuses = [.success(HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: Self.offer, betaEndsAt: ends))]
        await h.model.resumeIfNeeded()
        await h.model.refreshBillingInSettings()
        XCTAssertTrue(h.journal.value.billingKnown)
        let next = try harness(member: true)
        next.journal.value = h.journal.value
        next.central.statuses = [.success(HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil))]
        await next.model.resumeIfNeeded()
        await next.model.readBillingAtLaunch()
        XCTAssertEqual(next.central.calls.filter { $0 == "status" }.count, 1)
        XCTAssertFalse(next.journal.value.billingKnown, "billing turned off since")
    }

    #if os(macOS)
    /// Apps review M10: the Mac's add-on checkout that fails says so where its Turn On is, as the
    /// subscribe step that draws the other purchase words isn't on screen.
    func testAFailedAddOnCheckoutSaysSoBesideItsTurnOn() async throws {
        let h = try harness(platform: .macos)
        let addOn = HostedBilling(accountID: nil, offered: true, products: ["push_monthly"], sources: [], payingTwice: false, manage: nil)
        h.model.applyBilling(HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, billing: addOn))
        let buy = try XCTUnwrap(h.model.page.buyPushAddOn)
        await buy()
        XCTAssertEqual(h.model.page.notificationsMessage, PlainpostSyncCopy.purchaseFailed)
    }
    #endif

    func testBillingOffAsksStoreKitNothing() async throws {
        let store = PurchaseStore()
        let h = try harness(purchases: store)
        h.central.statuses = [.success(HostedStatus(account: .inviteRequired, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .invite(message: nil))
        XCTAssertEqual(store.offerCalls, 0)
        XCTAssertNil(h.model.billing)
        XCTAssertEqual(h.model.renewAction, .none)
    }

    func testTurnOnOnAPausedAccountShowsThePause() async throws {
        let h = try harness()
        h.central.statuses = [.success(HostedStatus(account: .paused, entitlements: [], tenant: Self.tenant(.ready), trialEndsAt: nil, renewsAt: nil, erasesAt: Self.lapseDate))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .paused(erasesAt: Self.lapseDate))
    }

    func testTheBannerClosesForThisLaunchAndComesBackAfterARenewal() async throws {
        let h = try harness(member: true)
        h.central.stored = false
        h.device.hosted = try NodeSyncHostedState(state: "paused")
        await h.model.resumeIfNeeded()
        XCTAssertNotNil(h.model.pausedBanner)
        h.model.dismissPausedBanner()
        await h.model.resumeIfNeeded()
        XCTAssertNil(h.model.pausedBanner, "a foreground doesn't bring it back")
        h.device.hosted = try NodeSyncHostedState(state: "active")
        await h.model.resumeIfNeeded()
        h.device.hosted = try NodeSyncHostedState(state: "paused")
        await h.model.resumeIfNeeded()
        XCTAssertNotNil(h.model.pausedBanner, "a later pause shows it again")
    }

    func testBannerEraseAsksInSettingsAndARequestWaitsForTheShell() async throws {
        let h = try harness(member: true)
        h.model.eraseFromBanner()
        XCTAssertEqual(h.model.settingsModel().erase, .confirming)
        var opened = 0
        h.model.openSettings = { opened += 1 }
        XCTAssertEqual(opened, 1, "the shell wasn't ready when asked")
        h.model.requestSettings()
        XCTAssertEqual(opened, 2)
    }

    func testARefusedCreateOnALapsedAccountSaysSo() async throws {
        let h = try harness()
        h.central.statuses = [.success(Self.status(.trial, nil))]
        h.central.creates = [.failure(.refused(.accessLapsed))]
        await h.model.turnOn()
        XCTAssertEqual(h.model.step, .failed(message: "Your Plainpost Sync subscription has ended, so it can’t be turned on right now.", retry: .status))
    }

    func testAPausedRefusalBringsTheBannerBack() async throws {
        let h = try harness(member: true)
        h.central.stored = false
        h.device.hosted = try NodeSyncHostedState(state: "paused")
        await h.model.resumeIfNeeded()
        h.model.dismissPausedBanner()
        await h.model.refusedWhilePaused()
        XCTAssertNotNil(h.model.pausedBanner)
    }
}

/// Holds whoever waits until it opens; open for good after.
private actor Gate {
    private var isOpen = false
    private var waiting: [CheckedContinuation<Void, Never>] = []

    func wait() async {
        guard !isOpen else { return }
        await withCheckedContinuation { waiting.append($0) }
    }

    func open() {
        isOpen = true
        for continuation in waiting { continuation.resume() }
        waiting = []
    }
}
