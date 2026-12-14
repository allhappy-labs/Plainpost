import CryptoKit
import Foundation
import PlainpostCore
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostServiceIPC
@testable import PlainpostUI

/// Batch 7: the Sync Node page's Notifications row. It shows only when the Node (and on the
/// Mac the service) can link to Plainpost's push service, says plainly when this device has
/// no Plainpost server, turns on through Sign in with Apple and the server, and shows what
/// the server includes without letting it change anything else on the page.
@MainActor
final class NodeAccountNotificationsPageTests: XCTestCase {
    private final class Performer: PlainpostNodeTrustPerforming, @unchecked Sendable {
        var notifications: PlainpostNodeNotifications? = PlainpostNodeNotifications(available: true, state: .off)
        var challenge = Data()
        var order: (String, Data)?
        /// What Turn Off leaves: `.off`, or `.turningOff` while Central can't be reached.
        var turnOffLeaves: PlainpostNodeNotifications.State = .off
        private(set) var commands: [PlainpostNodeTrustCommand] = []
        let state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [.init(id: "6f000000-0000-4000-8000-000000000002", platform: "ios", label: "iPhone", isThisDevice: true)])

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            commands.append(command)
            switch command {
            case .notificationsState:
                // An older Mac service can't read version 3 and fails the call.
                guard let notifications else { throw PlainpostServiceClientError.operationFailed }
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(notifications))
            case .linkChallenge:
                return PlainpostNodeTrustReply(state: state, outcome: .linkChallenge(challenge))
            case .installLink:
                notifications = PlainpostNodeNotifications(available: true, state: .on, features: ["push"])
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(notifications!))
            case .turnOffNotifications:
                notifications = PlainpostNodeNotifications(available: true, state: turnOffLeaves)
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(notifications!))
            case .linkDeletionOrder:
                guard let order else { return PlainpostNodeTrustReply(state: state) }
                return PlainpostNodeTrustReply(state: state, outcome: .linkDeletionOrder(origin: order.0, order: order.1))
            case .erase:
                return PlainpostNodeTrustReply(state: PlainpostNodeAccountState(membership: .erased), outcome: .erased)
            default:
                return PlainpostNodeTrustReply(state: state)
            }
        }
    }

    private struct Authenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }

    private final class Central: AccountHTTPTransport, @unchecked Sendable {
        let key = P256.Signing.PrivateKey()
        var status = 200
        private(set) var paths: [String] = []

        var manifests: [AccountBootstrapManifest] {
            [try! AccountBootstrapManifest(rootKeyID: "root", manifestVersion: PositiveUInt64(1), notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", previousManifestDigest: nil, keys: [
                try! AccountBootstrapKey(keyID: "pagination-test", purpose: .trustPagination, publicKey: key.publicKey.x963Representation, notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", status: .active),
            ], rootSignature: Data(repeating: 1, count: 64))]
        }

        func send(_ request: URLRequest) async throws -> AccountHTTPResponse {
            paths.append(request.url!.path)
            guard status == 200 else { return AccountHTTPResponse(statusCode: status, headers: [:], body: Data()) }
            if request.url!.path == "/v1/links/delete" { return AccountHTTPResponse(statusCode: 200, headers: [:], body: Data("{}".utf8)) }
            let fields = try NodeAccountRawJSON.exact(request.httpBody!, ["appleIdentityToken", "challenge", "kind"])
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

    private final class Calls { var signIns = 0; var turnedOn = 0; var turnedOff = 0 }

    private static func challengeWire() throws -> Data {
        let node = P256.Signing.PrivateKey()
        let challenge = CentralLinkChallengeV1(accountID: try PlainpostAccountID("6f000000-0000-4000-8000-000000000001"), expiresAt: Date().addingTimeInterval(600), nodeAgreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation, nodeID: try AccountDeviceID("6f000000-0000-4000-8000-00000000000a"), nodeSigningPublicKey: node.publicKey.x963Representation, nonce: Data(repeating: 8, count: 32))
        let document = try NodeSignedDocumentV1(kind: CentralLinkKind.challenge, payload: challenge.encoded, signature: AccountDeviceIdentity.normalizedLowS(node.signature(for: NodeAccountTranscript.document(kind: CentralLinkKind.challenge, payload: challenge.encoded)).rawRepresentation))
        return NodeAccountJSON.data([("challenge", NodeAccountJSON.raw(document.encoded)), ("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult))])
    }

    private func page(_ performer: Performer, central: Central = Central(), origin: URL? = URL(string: "https://plainpost-api.example.com"), deletions: CentralLinkDeletionStoring = UserDefaultsCentralLinkDeletionStore(defaults: UserDefaults(suiteName: "notifications-\(UUID().uuidString)")!), calls: Calls = Calls(), signInError: Error? = nil) async -> NodeAccountPageModel {
        let model = NodeAccountPageModel(dependencies: .init(performer: performer, authenticator: Authenticator(), deviceLabel: "iPhone", profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
        let manifests = central.manifests
        model.notificationsDriver = .init(
            configuredOrigin: { origin },
            signIn: { _ in
                calls.signIns += 1
                if let signInError { throw signInError }
                return "apple.token"
            },
            makeClient: { try CentralLinkClient(origin: $0, transport: central) },
            verify: { try BootstrapKeyManifestStore.verifyCentralDocument($0, manifests: manifests, now: Date()) },
            deletions: deletions,
            turnedOn: { calls.turnedOn += 1 },
            turnedOff: { calls.turnedOff += 1 }
        )
        await model.refresh()
        return model
    }

    func testTheRowShowsOnlyWhenTheNodeAndTheServiceCan() async {
        let performer = Performer()
        let model = await page(performer)
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .off)

        performer.notifications = .unavailable
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .hidden, "a Node without the link")

        performer.notifications = nil
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .hidden, "a Mac service from before version 3")

        let noDriver = NodeAccountPageModel(dependencies: .init(performer: Performer(), authenticator: Authenticator(), deviceLabel: "iPhone", profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
        await noDriver.refresh()
        await noDriver.loadNotifications()
        XCTAssertEqual(noDriver.notifications, .hidden)
    }

    func testWithoutAPlainpostServerThePageSaysNotificationsNeedThePushService() async {
        let model = await page(Performer(), origin: nil)
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .needsServer)
        XCTAssertEqual(NodeAccountCopy.notificationsNeedServer, "Notifications need Plainpost’s push service. Everything else works without it.")
    }

    func testTurnOnSignsInOnceAndShowsWhatIsIncludedWithoutGatingAnythingElse() async throws {
        let performer = Performer()
        performer.challenge = try Self.challengeWire()
        let calls = Calls()
        let model = await page(performer, calls: calls)
        await model.loadNotifications()
        let devicesBefore = model.canChangeDevices
        await model.turnOnNotifications()
        XCTAssertNil(model.notificationsMessage)
        XCTAssertEqual(model.notifications, .on(features: ["push"]))
        XCTAssertEqual(calls.signIns, 1)
        XCTAssertEqual(calls.turnedOn, 1)
        XCTAssertEqual(NodeAccountCopy.included(["push"]), "Included: push notifications")
        XCTAssertTrue(performer.commands.contains { if case .installLink = $0 { return true } else { return false } })
        // What Plainpost's server includes is display only: nothing else on the page moves.
        XCTAssertEqual(model.canChangeDevices, devicesBefore)
        performer.notifications = PlainpostNodeNotifications(available: true, state: .on, features: [], expiresAt: Date(timeIntervalSince1970: 0))
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .on(features: []))
        XCTAssertEqual(model.canChangeDevices, devicesBefore)
        XCTAssertNil(NodeAccountCopy.included([]))

        // With no list yet, nothing is known: it doesn't say Off. The Node saying the relay
        // refused it, or a signed empty list, does (review O9).
        performer.notifications = PlainpostNodeNotifications(available: true, state: .on, features: [], expiresAt: nil)
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .checking)
        performer.notifications = PlainpostNodeNotifications(available: true, state: .on, features: [], expiresAt: nil, notEntitled: true)
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .on(features: []))

        await model.turnOffNotifications()
        XCTAssertEqual(model.notifications, .off)
        XCTAssertEqual(calls.turnedOff, 1, "Turn Off tells the iPhone to leave the Node path at once")
    }

    /// Review S1: a link the Node reports stopped says so and offers Turn On again.
    func testAStoppedLinkSaysNotificationsStoppedAndOffersTurnOn() async {
        let performer = Performer()
        performer.notifications = PlainpostNodeNotifications(available: true, state: .stopped)
        let model = await page(performer)
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .stopped)
        XCTAssertEqual(NodeAccountCopy.notificationsStopped, "Notifications stopped. Turn them on again.")
        let noServer = await page(performer, origin: nil)
        await noServer.loadNotifications()
        XCTAssertEqual(noServer.notifications, .needsServer)
    }

    /// A Turn Off the Node can't finish (Central unreachable) leaves "Turning off" with Turn On
    /// offered; Turn On makes the new link, and the old link's delete can't turn it back.
    /// One view and one model on the Mac and the iPhone.
    func testATurnOffStuckWhileCentralIsDownStillOffersTurnOn() async throws {
        let performer = Performer()
        performer.challenge = try Self.challengeWire()
        performer.notifications = PlainpostNodeNotifications(available: true, state: .on, features: ["push"])
        performer.turnOffLeaves = .turningOff
        let calls = Calls()
        let model = await page(performer, calls: calls)
        await model.loadNotifications()
        XCTAssertFalse(model.notificationsOffersTurnOnWhileTurningOff)

        await model.turnOffNotifications()
        XCTAssertEqual(model.notifications, .turningOff)
        XCTAssertTrue(model.notificationsOffersTurnOnWhileTurningOff)
        // The page reads the same after a relaunch.
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .turningOff)
        XCTAssertTrue(model.notificationsOffersTurnOnWhileTurningOff)

        await model.turnOnNotifications()
        XCTAssertNil(model.notificationsMessage)
        XCTAssertEqual(model.notifications, .on(features: ["push"]))
        XCTAssertFalse(model.notificationsOffersTurnOnWhileTurningOff)
        XCTAssertEqual(calls.turnedOn, 1)
        XCTAssertTrue(performer.commands.contains { if case .installLink = $0 { return true } else { return false } })

        // The old link's delete finishing later is the Node's business: the Node reports the new
        // link (`centrallink` TestTurnOnWhileTurningOffMakesTheNewLinkAndKeepsIt), and so does the page.
        await model.loadNotifications()
        XCTAssertEqual(model.notifications, .on(features: ["push"]))
    }

    func testAnOlderServerOrACancelledSignInSaysSoAndChangesNothing() async throws {
        let performer = Performer()
        performer.challenge = try Self.challengeWire()
        let central = Central()
        central.status = 404
        let model = await page(performer, central: central)
        await model.loadNotifications()
        await model.turnOnNotifications()
        XCTAssertEqual(model.notifications, .off)
        XCTAssertEqual(model.notificationsMessage, "Plainpost’s push service doesn’t support this yet.")
        XCTAssertFalse(performer.commands.contains { if case .installLink = $0 { return true } else { return false } })

        let cancelled = await page(performer, signInError: CancellationError())
        await cancelled.loadNotifications()
        await cancelled.turnOnNotifications()
        XCTAssertEqual(cancelled.notifications, .off)
        XCTAssertNil(cancelled.notificationsMessage)
    }

    func testEraseCarriesTheNodesDeletionOrderToTheServer() async throws {
        let performer = Performer()
        performer.order = ("https://plainpost-api.example.com", Data("{\"kind\":\"node.central-link-delete.v1\",\"payload\":\"e30\",\"signature\":\"\(AccountWireCodec.encodeBase64URL(Data(repeating: 1, count: 64)))\"}".utf8))
        let central = Central()
        let deletions = UserDefaultsCentralLinkDeletionStore(defaults: UserDefaults(suiteName: "notifications-\(UUID().uuidString)")!)
        let model = await page(performer, central: central, deletions: deletions)
        await model.erase(confirmation: NodeAccountCopy.eraseConfirmation)
        let orderIndex = try XCTUnwrap(performer.commands.firstIndex(of: .linkDeletionOrder))
        let eraseIndex = try XCTUnwrap(performer.commands.firstIndex { if case .erase = $0 { return true } else { return false } })
        XCTAssertLessThan(orderIndex, eraseIndex, "the order is asked for before the Node is gone")
        for _ in 0 ..< 50 where !deletions.pending().isEmpty || !central.paths.contains("/v1/links/delete") {
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTAssertEqual(central.paths, ["/v1/links/delete"])
        XCTAssertTrue(deletions.pending().isEmpty)
    }

    // MARK: The row

    /// One Notifications row: its status (a warning when stopped or not possible), what's
    /// included under the title, Turn On… first; the explanation is the footer, said once.
    func testTheRowSaysItsStateOnceWithAWarningWhenStoppedOrNotPossible() throws {
        XCTAssertNil(NodeAccountNotificationsRow(.hidden))

        let stopped = try XCTUnwrap(NodeAccountNotificationsRow(.stopped, wording: .selfHost))
        XCTAssertEqual(stopped.status, .attention)
        XCTAssertEqual(stopped.statusText, "Stopped")
        XCTAssertEqual(stopped.actions, [.turnOn])
        XCTAssertEqual(stopped.footer, NodeAccountCopy.notificationsFooter(.selfHost))

        let needsServer = try XCTUnwrap(NodeAccountNotificationsRow(.needsServer, wording: .selfHost))
        XCTAssertEqual(needsServer.status, .attention)
        XCTAssertEqual(needsServer.actions, [])
        XCTAssertEqual(needsServer.footer, NodeAccountCopy.notificationsNeedServer, "why, in place of how it works")

        let off = try XCTUnwrap(NodeAccountNotificationsRow(.off, wording: .selfHost))
        XCTAssertEqual(off.status, .note)
        XCTAssertEqual(off.actions.first?.role, .primary)

        let on = try XCTUnwrap(NodeAccountNotificationsRow(.on(features: [CentralLinkCapability.push]), wording: .selfHost))
        XCTAssertEqual(on.status, .ok)
        XCTAssertEqual(on.statusText, NodeAccountCopy.notificationsOn)
        XCTAssertEqual(on.subtitle, "Included: push notifications")
        XCTAssertEqual(on.actions, [.turnOff])
        XCTAssertEqual(NodeAccountNotificationsRow.Action.turnOff.role, .secondary)

        let linkedWithoutPush = try XCTUnwrap(NodeAccountNotificationsRow(.on(features: []), wording: .selfHost))
        XCTAssertEqual(linkedWithoutPush.statusText, NodeAccountCopy.notificationsOff)
        XCTAssertEqual(linkedWithoutPush.actions, [.turnOn, .turnOff])

        XCTAssertEqual(NodeAccountNotificationsRow(.turningOff, offersTurnOnWhileTurningOff: true)?.actions, [.turnOn])
        XCTAssertEqual(NodeAccountNotificationsRow(.turningOff)?.status, .working)
        XCTAssertEqual(NodeAccountNotificationsRow(.checking)?.actions, [.turnOff])
    }
}
