import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// Batch 7: notifications for a Node account through Plainpost's push service, as the
/// Mac service and the iPhone run them, against the in-memory Node and a fake Central:
/// the challenge, Sign in with Apple bound to it, the link and its check, the Node's
/// install, turning off, the erase's deletion order, and the iPhone's push token.
final class CentralLinkFlowTests: XCTestCase {
    /// Plainpost's server's link routes: signs a link for the challenge it was sent.
    private final class FakeCentral: AccountHTTPTransport, @unchecked Sendable {
        let key = P256.Signing.PrivateKey()
        let keyID = "pagination-test"
        var status = 200
        var unreachable = false
        /// Answers with a link for this nonce instead of the challenge's.
        var nonceOverride: Data?
        private let lock = NSLock()
        private(set) var requests: [(path: String, body: Data)] = []
        private(set) var authorizations: [String?] = []
        /// The problem body a refusal carries (instead of an empty problem).
        var problem: Data?
        var now = Date()

        var manifests: [AccountBootstrapManifest] {
            [try! AccountBootstrapManifest(rootKeyID: "root", manifestVersion: PositiveUInt64(1), notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", previousManifestDigest: nil, keys: [
                try! AccountBootstrapKey(keyID: keyID, purpose: .trustPagination, publicKey: key.publicKey.x963Representation, notBefore: "2020-01-01T00:00:00Z", expiresAt: "2040-01-01T00:00:00Z", status: .active),
            ], rootSignature: Data(repeating: 1, count: 64))]
        }

        func send(_ request: URLRequest) async throws -> AccountHTTPResponse {
            let body = request.httpBody ?? Data()
            lock.withLock {
                requests.append((request.url!.path, body))
                authorizations.append(request.value(forHTTPHeaderField: "Authorization"))
            }
            if unreachable { throw URLError(.notConnectedToInternet) }
            guard status == 200 else { return AccountHTTPResponse(statusCode: status, headers: [:], body: problem ?? Data("{\"type\":\"about:blank\"}".utf8)) }
            switch request.url!.path {
            case "/v1/links":
                let fields = request.value(forHTTPHeaderField: "Authorization") == nil
                    ? try NodeAccountRawJSON.exact(body, ["appleIdentityToken", "challenge", "kind"])
                    : try NodeAccountRawJSON.exact(body, ["challenge", "kind"])
                let challenge = try CentralLinkChallengeV1.decode(NodeSignedDocumentV1.decode(fields["challenge"]!).payload)
                let payload = CentralLinkDocumentV1(accountID: challenge.accountID, challengeNonce: nonceOverride ?? challenge.nonce, linkID: "4c1e0000-0000-4000-8000-00000000000a", mapped: false, nodeID: challenge.nodeID, nodeSigningKeyDigest: Data(SHA256.hash(data: challenge.nodeSigningPublicKey))).encoded
                var document = try CentralDocumentV1(issuedAt: now, kind: CentralLinkKind.linkDocument, payload: payload, serverKeyID: keyID, signature: Data(repeating: 1, count: 64))
                document = try CentralDocumentV1(issuedAt: now, kind: CentralLinkKind.linkDocument, payload: payload, serverKeyID: keyID, signature: AccountDeviceIdentity.normalizedLowS(key.signature(for: document.transcript).rawRepresentation))
                let sealed = NodeAccountJSON.data([
                    ("ciphertext", NodeAccountJSON.base64URL(Data(repeating: 3, count: 48))),
                    ("credentialExpiresAt", NodeAccountJSON.string(NodeAccountTime.string(now.addingTimeInterval(30 * 86_400)))),
                    ("ephemeralPublicKey", NodeAccountJSON.base64URL(P256.KeyAgreement.PrivateKey().publicKey.x963Representation)),
                    ("nonce", NodeAccountJSON.base64URL(Data(repeating: 4, count: 12))),
                ])
                let result = NodeAccountJSON.data([("kind", NodeAccountJSON.string(CentralLinkKind.linkResult)), ("link", NodeAccountJSON.raw(document.encoded)), ("sealedCredential", NodeAccountJSON.raw(sealed))])
                return AccountHTTPResponse(statusCode: 200, headers: [:], body: result)
            case "/v1/links/delete":
                return AccountHTTPResponse(statusCode: 200, headers: [:], body: Data("{}".utf8))
            default:
                return AccountHTTPResponse(statusCode: 404, headers: [:], body: Data())
            }
        }
    }

    private final class Nonces: @unchecked Sendable {
        var values: [Data] = []
    }

    private func runner(_ device: NodeAccountTestDevice) -> NodeAccountTrustActions {
        NodeAccountTrustActions(environment: .init(
            credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore,
            profileStore: device.profileStore, platform: device.platform, createsIdentity: true,
            transportClient: device.tls, trustSender: { try device.transport() },
            now: { [node = device.node] in node.now }, requestWaitMilliseconds: 0, requestWaitRounds: 1
        ))
    }

    private func member(_ platform: AccountPlatform = .ios) async throws -> (FakeAccountNode, NodeAccountTestDevice, NodeAccountTrustActions) {
        let node = FakeAccountNode()
        node.centralLinkSupported = true
        let phone = try NodeAccountTestDevice(node: node, platform: platform)
        let actions = runner(phone)
        let profile = try node.profile()
        try phone.profileStore.importProfile(profile)
        let reply = try await actions.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Phone", noOperatorAdmission: false))
        XCTAssertEqual(reply.outcome, .setUp)
        return (node, phone, actions)
    }

    private func challenge(_ actions: NodeAccountTrustActions) async throws -> CentralLinkChallengeResultV1 {
        guard case .linkChallenge(let wire) = try await actions.performNodeTrustCommand(.linkChallenge).outcome else { throw MissingValue() }
        return try CentralLinkChallengeResultV1.decode(wire)
    }

    private func link(_ challenge: CentralLinkChallengeResultV1, central: FakeCentral, origin: URL? = URL(string: "https://plainpost-api.example.com"), nonces: Nonces = Nonces()) async throws -> CentralLinkEnrollment.Linked {
        try await CentralLinkEnrollment.link(
            challenge: challenge, configuredOrigin: origin,
            signIn: { nonce in nonces.values.append(nonce); return "apple.token.value" },
            makeClient: { try CentralLinkClient(origin: $0, transport: central) },
            verify: { try BootstrapKeyManifestStore.verifyCentralDocument($0, manifests: central.manifests, now: central.now) }
        )
    }

    func testTurningOnLinksTheNodeWithAnAppleTokenBoundToItsChallenge() async throws {
        let (node, _, actions) = try await member()
        guard case .notifications(let before) = try await actions.performNodeTrustCommand(.notificationsState).outcome else { return XCTFail("state") }
        XCTAssertEqual(before, PlainpostNodeNotifications(available: true, state: .off))

        let result = try await challenge(actions)
        let central = FakeCentral()
        let nonces = Nonces()
        let linked = try await link(result, central: central, nonces: nonces)
        // The Apple nonce is the challenge's: one token, one link.
        XCTAssertEqual(nonces.values, [CentralLinkWire.appleNonce(challengePayload: result.challenge.payload)])
        XCTAssertEqual(central.requests.map(\.path), ["/v1/links"])
        XCTAssertEqual(central.requests.first?.body, CentralLinkWire.linkRequest(appleIdentityToken: "apple.token.value", challenge: result.challenge))
        XCTAssertEqual(linked.key, CentralLinkVerifiedKey(serverKeyID: central.keyID, publicKey: central.key.publicKey.x963Representation))

        let installed = try await actions.performNodeTrustCommand(.installLink(result: linked.result.encoded, origin: linked.origin, centralKeyID: linked.key.serverKeyID, centralKey: linked.key.publicKey))
        XCTAssertNil(installed.failure)
        guard case .notifications(let after) = installed.outcome else { return XCTFail("installed") }
        XCTAssertEqual(after.state, .on)
        XCTAssertEqual(after.features, [CentralLinkCapability.push])
        XCTAssertEqual(node.installs, [CentralLinkWire.linkInstall(result: linked.result, origin: "https://plainpost-api.example.com", centralKeyID: central.keyID, centralPublicKey: central.key.publicKey.x963Representation)])
        // The page reads the same from the Node's status afterwards.
        guard case .notifications(let read) = try await actions.performNodeTrustCommand(.notificationsState).outcome else { return XCTFail("state") }
        XCTAssertEqual(read.state, .on)
    }

    func testALinkCentralSignedForAnotherChallengeOrWithAnotherKeyIsRefused() async throws {
        let (node, _, actions) = try await member()
        let result = try await challenge(actions)
        let central = FakeCentral()
        central.nonceOverride = Data(repeating: 9, count: 32)
        do {
            _ = try await link(result, central: central)
            XCTFail("a link for another challenge was taken")
        } catch {
            XCTAssertEqual(error as? CentralLinkFailure, .untrusted)
        }
        // A document the device's manifests don't hold the key of.
        let honest = FakeCentral()
        let other = FakeCentral()
        do {
            _ = try await CentralLinkEnrollment.link(challenge: result, configuredOrigin: URL(string: "https://plainpost-api.example.com"), signIn: { _ in "t" }, makeClient: { try CentralLinkClient(origin: $0, transport: honest) }, verify: { try BootstrapKeyManifestStore.verifyCentralDocument($0, manifests: other.manifests, now: other.now) })
            XCTFail("a document signed with an unknown key was taken")
        } catch {
            XCTAssertEqual(error as? CentralLinkFailure, .untrusted)
        }
        // The runner checks the document again before it hands it on.
        let linked = try await link(try await challenge(actions), central: honest)
        let wrongKey = try await actions.performNodeTrustCommand(.installLink(result: linked.result.encoded, origin: linked.origin, centralKeyID: linked.key.serverKeyID, centralKey: other.key.publicKey.x963Representation))
        XCTAssertEqual(wrongKey.failure, .untrusted)
        XCTAssertTrue(node.installs.isEmpty)
    }

    func testWithoutAServerAnOlderServerOrAnotherServerNothingIsSent() async throws {
        let (_, _, actions) = try await member()
        let result = try await challenge(actions)
        let central = FakeCentral()
        do { _ = try await link(result, central: central, origin: nil); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .notConfigured) }
        central.status = 404
        do { _ = try await link(result, central: central); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .unsupported) }
        let mismatched = try CentralLinkChallengeResultV1.decode(NodeAccountJSON.data([
            ("centralOrigin", NodeAccountJSON.string("https://other.example.com")),
            ("challenge", NodeAccountJSON.raw(result.challenge.encoded)),
            ("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult)),
        ]))
        let before = central.requests.count
        do { _ = try await link(mismatched, central: central); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .centralMismatch) }
        XCTAssertEqual(central.requests.count, before, "no Apple sign-in, nothing sent")
    }

    private func challenge(_ base: CentralLinkChallengeResultV1, centralOrigin: String?) throws -> CentralLinkChallengeResultV1 {
        var fields: [(String, String)] = []
        if let centralOrigin { fields.append(("centralOrigin", NodeAccountJSON.string(centralOrigin))) }
        fields.append(("challenge", NodeAccountJSON.raw(base.challenge.encoded)))
        fields.append(("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult)))
        return try CentralLinkChallengeResultV1.decode(NodeAccountJSON.data(fields))
    }

    func testANodeNamingTheConfiguredOriginLinksThere() async throws {
        let (_, _, actions) = try await member()
        let central = FakeCentral()
        let same = try challenge(try await challenge(actions), centralOrigin: "https://api.plainpost.dev")
        let linked = try await link(same, central: central, origin: URL(string: "https://api.plainpost.dev"))
        XCTAssertEqual(linked.origin, "https://api.plainpost.dev")
        XCTAssertEqual(central.requests.map(\.path), ["/v1/links"])
    }

    /// A device that still holds an older build's stored selection (another origin) turns on at
    /// the built-in origin the Node names: no `.centralMismatch`.
    func testTurnOnUsesTheBundledOriginWhateverAnOlderBuildStored() async throws {
        let (_, _, actions) = try await member()
        let secrets = InMemoryAccountSecretStore()
        try secrets.replace(CentralServerConfigurationTests.oldSelection, key: AccountSecretKey(service: "com.marynavdovenko.Plainpost.Account", account: "central.server.selection.v1"), attributes: .deviceOnly)
        guard case .configured(let server) = CentralServerConfigurationResolver.resolve(bundledOrigin: "https://api.plainpost.dev") else { return XCTFail("no built-in server") }
        let central = FakeCentral()
        let named = try challenge(try await challenge(actions), centralOrigin: "https://api.plainpost.dev")
        let linked = try await link(named, central: central, origin: server.origin)
        XCTAssertEqual(linked.origin, "https://api.plainpost.dev")
    }

    func testANodeNamingAnUnknownCentralIsStillRefused() async throws {
        let (_, _, actions) = try await member()
        let central = FakeCentral()
        let nonces = Nonces()
        let other = try challenge(try await challenge(actions), centralOrigin: "https://other.example")
        do { _ = try await link(other, central: central, origin: URL(string: "https://api.plainpost.dev"), nonces: nonces); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .centralMismatch) }
        XCTAssertTrue(nonces.values.isEmpty)
        XCTAssertTrue(central.requests.isEmpty)
    }

    func testANodeNamingNoCentralUsesTheConfiguredOrigin() async throws {
        let (_, _, actions) = try await member()
        let central = FakeCentral()
        let noCentral = try challenge(try await challenge(actions), centralOrigin: nil)
        let linked = try await link(noCentral, central: central, origin: URL(string: "https://api.plainpost.dev"))
        XCTAssertEqual(linked.origin, "https://api.plainpost.dev")
    }

    private func hostedLink(_ challenge: CentralLinkChallengeResultV1, central: FakeCentral, origin: URL? = URL(string: "https://plainpost-api.example.com")) async throws -> CentralLinkEnrollment.Linked {
        try await CentralLinkEnrollment.link(
            challenge: challenge, configuredOrigin: origin, hostedSessionToken: "tok-1",
            makeClient: { try CentralLinkClient(origin: $0, transport: central) },
            verify: { try BootstrapKeyManifestStore.verifyCentralDocument($0, manifests: central.manifests, now: central.now) }
        )
    }

    func testAHostedLinkSendsTheSessionInsteadOfAnAppleToken() async throws {
        let (_, _, actions) = try await member()
        let result = try await challenge(actions)
        let central = FakeCentral()
        let linked = try await hostedLink(result, central: central)
        XCTAssertEqual(central.requests.map(\.path), ["/v1/links"])
        XCTAssertEqual(central.authorizations, ["PlainpostHosted tok-1"])
        let body = try XCTUnwrap(central.requests.first?.body)
        let members = try NodeAccountRawJSON.members(body)
        XCTAssertEqual(Set(members.keys), ["challenge", "kind"])
        XCTAssertEqual(try NodeAccountRawJSON.string(members["kind"]!), "hosted.link-request.v1")
        XCTAssertEqual(body, CentralLinkWire.hostedLinkRequest(challenge: result.challenge))
        XCTAssertEqual(String(decoding: body, as: UTF8.self), "{\"challenge\":\(String(decoding: result.challenge.encoded, as: UTF8.self)),\"kind\":\"hosted.link-request.v1\"}")
        XCTAssertEqual(linked.origin, "https://plainpost-api.example.com")
        XCTAssertEqual(linked.key, CentralLinkVerifiedKey(serverKeyID: central.keyID, publicKey: central.key.publicKey.x963Representation))
        // The same origin rule as the Apple-token path: the Node's Central must be the configured one.
        let other = FakeCentral()
        let there = try await hostedLink(try challenge(result, centralOrigin: "https://api.plainpost.dev"), central: other, origin: URL(string: "https://api.plainpost.dev"))
        XCTAssertEqual(there.origin, "https://api.plainpost.dev")
        let unknown = FakeCentral()
        do { _ = try await hostedLink(try challenge(result, centralOrigin: "https://other.example"), central: unknown, origin: URL(string: "https://api.plainpost.dev")); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .centralMismatch) }
        XCTAssertTrue(unknown.requests.isEmpty)
        do { _ = try await hostedLink(result, central: unknown, origin: nil); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .notConfigured) }
        XCTAssertTrue(unknown.requests.isEmpty)
    }

    func testAHostedLinkCentralSignedForAnotherChallengeIsRefused() async {
        do {
            let (_, _, actions) = try await member()
            let result = try await challenge(actions)
            let central = FakeCentral()
            central.nonceOverride = Data(repeating: 9, count: 32)
            _ = try await hostedLink(result, central: central)
            XCTFail("a link for another challenge was taken")
        } catch {
            XCTAssertEqual(error as? CentralLinkFailure, .untrusted)
        }
    }

    func testAStaleHostedSessionIsNamed() async {
        do {
            let (_, _, actions) = try await member()
            let result = try await challenge(actions)
            let central = FakeCentral()
            central.status = 403
            central.problem = Data(#"{"code":"recent_sign_in_required","kind":"hosted.problem.v1"}"#.utf8)
            do { _ = try await hostedLink(result, central: central); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .refused("recent_sign_in_required")) }
            central.status = 409
            central.problem = Data(#"{"code":"replay","kind":"central.link-problem.v1"}"#.utf8)
            do { _ = try await hostedLink(result, central: central); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .refused("replay")) }
            central.status = 403
            central.problem = Data(#"{"code":"account_suspended","kind":"hosted.problem.v1"}"#.utf8)
            do { _ = try await hostedLink(result, central: central); XCTFail() } catch { XCTAssertEqual(error as? CentralLinkFailure, .refused("account_suspended")) }
            XCTAssertEqual(central.authorizations, Array(repeating: "PlainpostHosted tok-1", count: 3))
        } catch {
            XCTFail("\(error)")
        }
    }

    func testANodeWithoutTheLinkHidesNotifications() async throws {
        let (node, _, actions) = try await member()
        node.centralLinkSupported = false
        guard case .notifications(let value) = try await actions.performNodeTrustCommand(.notificationsState).outcome else { return XCTFail("state") }
        XCTAssertEqual(value, .unavailable)
        let order = try await actions.performNodeTrustCommand(.linkDeletionOrder)
        XCTAssertEqual(order.outcome, PlainpostNodeTrustReply.Outcome.none)
    }

    func testTurnOffAndTheEraseDeletionOrder() async throws {
        let (node, _, actions) = try await member()
        let linked = try await link(try await challenge(actions), central: FakeCentral())
        _ = try await actions.performNodeTrustCommand(.installLink(result: linked.result.encoded, origin: linked.origin, centralKeyID: linked.key.serverKeyID, centralKey: linked.key.publicKey))
        guard case .linkDeletionOrder(let origin, let order) = try await actions.performNodeTrustCommand(.linkDeletionOrder).outcome else { return XCTFail("order") }
        XCTAssertEqual(origin, "https://plainpost-api.example.com")
        XCTAssertTrue(NodeAccountCrypto.verify(try NodeSignedDocumentV1.decode(order), nodeSigningKey: node.signingPublicKey, kind: CentralLinkKind.deletionOrder))
        guard case .notifications(let off) = try await actions.performNodeTrustCommand(.turnOffNotifications).outcome else { return XCTFail("off") }
        XCTAssertEqual(off.state, .off)
        let none = try await actions.performNodeTrustCommand(.linkDeletionOrder)
        XCTAssertEqual(none.outcome, PlainpostNodeTrustReply.Outcome.none)
    }

    func testTheDeletionOrderIsCarriedUntilTheServerTakesIt() async throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "central-link-\(UUID().uuidString)"))
        let store = UserDefaultsCentralLinkDeletionStore(defaults: defaults)
        let node = FakeAccountNode()
        let order = try node.document(CentralLinkKind.deletionOrder, Data("{\"issuedAt\":\"2026-10-24T12:00:00Z\",\"linkID\":\"4c1e0000-0000-4000-8000-00000000000a\",\"nodeID\":\"\(node.nodeID.rawValue)\"}".utf8), key: node.signingKey)
        store.add(CentralLinkPendingDeletion(origin: "https://plainpost-api.example.com", order: order.encoded))
        let central = FakeCentral()
        central.unreachable = true
        var remaining = await CentralLinkDeletionCourier.deliverPending(store: store, makeClient: { try CentralLinkClient(origin: $0, transport: central) })
        XCTAssertEqual(remaining, 1, "kept while Plainpost's server is down")
        central.unreachable = false
        remaining = await CentralLinkDeletionCourier.deliverPending(store: store, makeClient: { try CentralLinkClient(origin: $0, transport: central) })
        XCTAssertEqual(remaining, 0)
        XCTAssertTrue(store.pending().isEmpty)
        XCTAssertEqual(central.requests.last?.path, "/v1/links/delete")
        XCTAssertEqual(central.requests.last?.body, CentralLinkWire.linkDeleteRequest(order: order))
        // Already deleted (404) counts as done too.
        store.add(CentralLinkPendingDeletion(origin: "https://plainpost-api.example.com", order: order.encoded))
        central.status = 404
        remaining = await CentralLinkDeletionCourier.deliverPending(store: store, makeClient: { try CentralLinkClient(origin: $0, transport: central) })
        XCTAssertEqual(remaining, 0)
    }

    /// Issue #3 M6: two stores over the same defaults (a page model rebuilt while its courier still runs) don't
    /// overwrite each other's orders: every order added is kept until it is removed.
    func testDeletionStoresOverTheSameDefaultsKeepEachOthersOrders() throws {
        for round in 0..<40 {
            let suite = "central-link-race-\(UUID().uuidString)"
            let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
            defer { defaults.removePersistentDomain(forName: suite) }
            let stores = [UserDefaultsCentralLinkDeletionStore(defaults: defaults), UserDefaultsCentralLinkDeletionStore(defaults: defaults)]
            let orders = (0..<8).map { CentralLinkPendingDeletion(origin: "https://plainpost-api.example.com", order: Data("order-\($0)".utf8)) }
            DispatchQueue.concurrentPerform(iterations: orders.count) { stores[$0 % 2].add(orders[$0]) }
            XCTAssertEqual(Set(stores[0].pending()), Set(orders), "round \(round): an order was overwritten")
            DispatchQueue.concurrentPerform(iterations: orders.count) { stores[($0 + 1) % 2].remove(orders[$0]) }
            XCTAssertEqual(stores[1].pending(), [], "round \(round)")
        }
    }

    func testTheIPhoneRegistersItsPushTokenAndTheExtensionGetsOneContextForTheNode() async throws {
        let (node, phone, actions) = try await member()
        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        let store = InMemoryNotificationRegistrationStore()
        let token = Data(repeating: 0xab, count: 32)
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions, nodeAccounts: phone.nodeAccounts, store: store,
            permissionGranted: { true }, token: { token }, topic: "com.marynavdovenko.Plainpost.iOS", environment: "sandbox"
        ))
        let first = await registration.reconcile()
        XCTAssertEqual(first, .registered(.registered))
        let membership = try XCTUnwrap(phone.nodeAccounts.loadActiveMembership())
        let head = try XCTUnwrap(phone.credentials.loadCurrentTrustHead(for: membership.accountID))
        let agreement = try P256.KeyAgreement.PrivateKey(rawRepresentation: XCTUnwrap(store.load(.agreementPrivateKey)))
        XCTAssertEqual(node.pushTokens[membership.deviceID], CentralLinkWire.pushToken(agreementPublicKey: agreement.publicKey.x963Representation, route: try CentralLinkPushRoute.apns(token: token, topic: "com.marynavdovenko.Plainpost.iOS", environment: "sandbox"), trustHead: NodeTrustCheckpointV1(head)))
        let record = try XCTUnwrap(NotificationMailboxContextRecord.decodeNodeContexts(XCTUnwrap(store.load(.nodeAccountContext))).first)
        XCTAssertEqual(record.logicalMailboxID, NotificationMailboxContextRecord.anyMailbox)
        XCTAssertEqual(record.producerDeviceID, node.nodeID.rawValue)
        XCTAssertEqual(record.producerSigningPublicKey, node.signingPublicKey)
        XCTAssertEqual(record.recipientDeviceID, membership.deviceID.rawValue)
        XCTAssertEqual(record.trustHead, head.commitDigest)
        XCTAssertEqual(record.trustRevision, head.revision.value)
        XCTAssertTrue(NodeAccountPushRegistration.isActive(store: store))
        // Nothing changed: not sent again; forced (a new token): sent again.
        let again = await registration.reconcile()
        XCTAssertEqual(again, .unchanged)
        let forced = await registration.reconcile(force: true)
        XCTAssertEqual(forced, .registered(.registered))
    }

    /// #76: an iPhone in two memberships registers its route with each Node whose link is on, and the extension gets
    /// one context per Node; a membership whose Node stops pushing takes only its own context with it.
    func testEachMembershipsNodeGetsItsOwnRouteAndContext() async throws {
        let device = try await TwoMembershipDevice.make(linked: true)
        let (nodeA, nodeB) = (device.a.node, device.b.node)
        nodeA.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        nodeB.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        let store = InMemoryNotificationRegistrationStore()
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: device.actions(), nodeAccounts: device.a.nodeAccounts, store: store,
            permissionGranted: { true }, token: { Data(repeating: 0xab, count: 32) }, topic: "t", environment: "sandbox"
        ))
        let first = await registration.reconcile()
        XCTAssertEqual(first, .registered(.registered))
        XCTAssertNotNil(nodeA.pushTokens[device.first.deviceID])
        XCTAssertNotNil(nodeB.pushTokens[device.second.deviceID])
        func contexts() throws -> [NotificationMailboxContextRecord] {
            try NotificationMailboxContextRecord.decodeNodeContexts(XCTUnwrap(store.load(.nodeAccountContext)))
        }
        XCTAssertEqual(try contexts().map(\.producerDeviceID), [nodeA.nodeID.rawValue, nodeB.nodeID.rawValue], "in membership order")
        XCTAssertEqual(try contexts().map(\.recipientDeviceID), [device.first.deviceID.rawValue, device.second.deviceID.rawValue])
        XCTAssertEqual(try contexts().map(\.accountID), [device.first.accountID, device.second.accountID])
        let again = await registration.reconcile()
        XCTAssertEqual(again, .unchanged)

        // The second Node turns its link off: only its context goes, and its route is taken off.
        nodeB.linkState = CentralLinkStateV1(state: .off, features: [], expiresAt: nil)
        _ = await registration.reconcile()
        XCTAssertEqual(try contexts().map(\.producerDeviceID), [nodeA.nodeID.rawValue])
        XCTAssertNil(nodeB.pushTokens[device.second.deviceID])
        XCTAssertNotNil(nodeA.pushTokens[device.first.deviceID])
        XCTAssertTrue(NodeAccountPushRegistration.isActive(store: store))
    }

    /// Review S4: the Node pushes only while its link is on. After Turn Off, a stopped link or
    /// a Node that no longer lists the link, the Node context goes.
    func testTheNodePathRunsOnlyWhileTheLinkIsOn() async throws {
        let (node, phone, actions) = try await member()
        let store = InMemoryNotificationRegistrationStore()
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions, nodeAccounts: phone.nodeAccounts, store: store,
            permissionGranted: { true }, token: { Data(repeating: 0xab, count: 32) }, topic: "t", environment: "sandbox"
        ))
        let before = await registration.reconcile()
        XCTAssertEqual(before, .linkOff)
        XCTAssertTrue(node.pushTokens.isEmpty, "no token while the link is off")
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store))

        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        let on = await registration.reconcile()
        XCTAssertEqual(on, .registered(.registered))
        XCTAssertTrue(NodeAccountPushRegistration.isActive(store: store))

        for state in [CentralLinkStateV1.State.off, .turningOff, .stopped] {
            node.linkState = CentralLinkStateV1(state: .on, features: [], expiresAt: nil)
            _ = await registration.reconcile(force: true)
            XCTAssertTrue(NodeAccountPushRegistration.isActive(store: store))
            node.linkState = CentralLinkStateV1(state: state, features: [], expiresAt: nil)
            let off = await registration.reconcile()
            XCTAssertEqual(off, .linkOff, "\(state)")
            XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store), "\(state): the context is gone")
        }

        node.linkState = CentralLinkStateV1(state: .on, features: [], expiresAt: nil)
        _ = await registration.reconcile(force: true)
        node.centralLinkSupported = false
        let older = await registration.reconcile()
        XCTAssertEqual(older, .notApplicable, "a Node that no longer lists the link")
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store))
    }

    func testNoPushTokenWithoutPermissionOnTheMacOrFromAnOlderNode() async throws {
        let (node, phone, actions) = try await member()
        let store = InMemoryNotificationRegistrationStore()
        let denied = NodeAccountPushRegistration(dependencies: .init(actions: actions, nodeAccounts: phone.nodeAccounts, store: store, permissionGranted: { false }, token: { Data([1]) }, topic: "t", environment: "sandbox"))
        let deniedOutcome = await denied.reconcile()
        XCTAssertEqual(deniedOutcome, .notAllowed)
        node.centralLinkSupported = false
        let allowed = NodeAccountPushRegistration(dependencies: .init(actions: actions, nodeAccounts: phone.nodeAccounts, store: store, permissionGranted: { true }, token: { Data([1]) }, topic: "t", environment: "sandbox"))
        let older = await allowed.reconcile()
        XCTAssertEqual(older, .notApplicable)
        XCTAssertTrue(node.pushTokens.isEmpty)
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store))

        let (_, mac, macActions) = try await member(.macos)
        do {
            _ = try await macActions.registerPushToken(route: CentralLinkPushRoute.apns(token: Data([1]), topic: "t", environment: "sandbox"), agreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation)
            XCTFail("a Mac registered a push token")
        } catch {}
        _ = mac
    }

    private func registered() async throws -> (FakeAccountNode, NodeAccountTestDevice, NodeAccountTrustActions, InMemoryNotificationRegistrationStore, NodeAccountPushRegistration, LockedBool) {
        let (node, phone, actions) = try await member()
        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        let store = InMemoryNotificationRegistrationStore()
        let permission = LockedBool(true)
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions, nodeAccounts: phone.nodeAccounts, store: store,
            permissionGranted: { permission.value }, token: { Data(repeating: 0xab, count: 32) }, topic: "t", environment: "sandbox"
        ))
        let first = await registration.reconcile()
        XCTAssertEqual(first, .registered(.registered))
        XCTAssertEqual(node.pushTokens.count, 1)
        return (node, phone, actions, store, registration, permission)
    }

    /// The owner's iPhone (2026-11-12): its membership went, so the extension's context went with it, while the Node
    /// kept pushing envelopes it could no longer open. After Reconnect the next reconcile (the host runs one when the
    /// session changes) sends the token again and saves the context, so the extension opens them again.
    func testAfterAReconnectTheExtensionGetsItsContextAgain() async throws {
        let (node, phone, actions, store, registration, _) = try await registered()
        let membership = try XCTUnwrap(phone.nodeAccounts.loadActiveMembership())
        try phone.secrets.delete(AccountSecretKey(service: "com.marynavdovenko.Plainpost.NodeAccount", account: "memberships.v2"))
        let lost = await registration.reconcile()
        XCTAssertEqual(lost, .notApplicable)
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store), "no membership: the context went")
        func tokensSent() -> Int { node.requests.filter { $0.method == "PUT" && $0.path == "/v1/devices/self/push-token" }.count }
        let sent = tokensSent()

        let reply = try await actions.performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Phone", accountID: nil))
        XCTAssertEqual(reply.outcome, .reconnected)
        let again = await registration.reconcile()
        XCTAssertEqual(again, .registered(.registered))
        XCTAssertEqual(tokensSent(), sent + 1, "the Node has this iPhone's route again")
        let record = try XCTUnwrap(NotificationMailboxContextRecord.decodeNodeContexts(XCTUnwrap(store.load(.nodeAccountContext))).first)
        XCTAssertEqual(record.recipientDeviceID, membership.deviceID.rawValue)
        XCTAssertEqual(record.producerDeviceID, node.nodeID.rawValue)
    }

    /// Stop Using takes this iPhone's push route off the Node first, so the Node stops pushing
    /// alerts it could no longer open.
    func testStopUsingTakesThePushRouteOffTheNode() async throws {
        let (node, _, actions, store, registration, _) = try await registered()
        let reply = try await actions.performNodeTrustCommand(.stopUsing)
        XCTAssertNil(reply.failure)
        XCTAssertTrue(node.pushTokens.isEmpty, "the Node keeps no route for a device that left it")
        XCTAssertEqual(node.pushTokenRemovals, 1)
        let after = await registration.reconcile()
        XCTAssertEqual(after, .notApplicable)
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store))
    }

    /// The link turned off, or notifications not allowed on the iPhone: the route goes too.
    func testTheLinkOffOrNotificationsNotAllowedTakeTheRouteOff() async throws {
        let (node, _, _, store, registration, permission) = try await registered()
        node.linkState = CentralLinkStateV1(state: .off, features: [], expiresAt: nil)
        let off = await registration.reconcile(force: true)
        XCTAssertEqual(off, .linkOff)
        XCTAssertTrue(node.pushTokens.isEmpty)
        XCTAssertEqual(node.pushTokenRemovals, 1)
        // Nothing registered since: a second off check doesn't ask again.
        _ = await registration.reconcile(force: true)
        XCTAssertEqual(node.pushTokenRemovals, 1)

        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        let on = await registration.reconcile()
        XCTAssertEqual(on, .registered(.registered))
        permission.value = false
        let denied = await registration.reconcile()
        XCTAssertEqual(denied, .notAllowed)
        XCTAssertTrue(node.pushTokens.isEmpty)
        XCTAssertEqual(node.pushTokenRemovals, 2)
        XCTAssertFalse(NodeAccountPushRegistration.isActive(store: store), "no context while iOS shows none of its alerts")
        permission.value = true
        let back = await registration.reconcile()
        XCTAssertEqual(back, .registered(.registered), "allowed again: registered again")
    }

    /// The launch's safety net: no context saved, yet the Node may still push here (an older
    /// build's marker, or a context lost). The first check tries once to take the route off.
    func testTheLaunchCheckTakesAStaleRouteOffOnce() async throws {
        let (node, phone, actions) = try await member()
        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        _ = try await actions.registerPushToken(route: CentralLinkPushRoute.apns(token: Data([1]), topic: "t", environment: "sandbox"), agreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation)
        XCTAssertEqual(node.pushTokens.count, 1, "an earlier run registered; its context is gone")
        node.linkState = CentralLinkStateV1(state: .off, features: [], expiresAt: nil)
        let marker = LockedBool(true)
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions, nodeAccounts: phone.nodeAccounts, store: InMemoryNotificationRegistrationStore(),
            permissionGranted: { true }, token: { Data([1]) }, topic: "t", environment: "sandbox",
            staleRouteMarker: .init(isPresent: { marker.value }, clear: { marker.value = false })
        ))
        let first = await registration.reconcile()
        XCTAssertEqual(first, .linkOff)
        XCTAssertTrue(node.pushTokens.isEmpty)
        XCTAssertEqual(node.pushTokenRemovals, 1)
        XCTAssertFalse(marker.value, "read once")
        _ = await registration.reconcile()
        XCTAssertEqual(node.pushTokenRemovals, 1, "once a launch")
    }

    /// A launch check that didn't reach the Node's answer stays due: the next reconcile tries
    /// again, and the older build's marker stays until then.
    func testALaunchCheckThatFailedStaysDue() async throws {
        let (node, phone, actions) = try await member()
        node.linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: nil)
        _ = try await actions.registerPushToken(route: CentralLinkPushRoute.apns(token: Data([1]), topic: "t", environment: "sandbox"), agreementPublicKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation)
        node.linkState = CentralLinkStateV1(state: .off, features: [], expiresAt: nil)
        node.failsPushTokenRemoval = true
        let marker = LockedBool(true)
        let registration = NodeAccountPushRegistration(dependencies: .init(
            actions: actions, nodeAccounts: phone.nodeAccounts, store: InMemoryNotificationRegistrationStore(),
            permissionGranted: { true }, token: { Data([1]) }, topic: "t", environment: "sandbox",
            staleRouteMarker: .init(isPresent: { marker.value }, clear: { marker.value = false })
        ))
        let failed = await registration.reconcile()
        XCTAssertEqual(failed, .linkOff)
        XCTAssertEqual(node.pushTokens.count, 1, "the Node couldn't take it off")
        XCTAssertTrue(marker.value, "still due")
        node.failsPushTokenRemoval = false
        _ = await registration.reconcile()
        XCTAssertTrue(node.pushTokens.isEmpty)
        XCTAssertEqual(node.pushTokenRemovals, 1)
        XCTAssertFalse(marker.value)
        _ = await registration.reconcile()
        XCTAssertEqual(node.pushTokenRemovals, 1, "done for this launch")
    }

    /// A Node that doesn't answer never holds up the exit.
    func testTheRouteRemovalWaitsOnlyItsBound() async {
        let started = ContinuousClock.now
        let outcome = await NodeAccountBoundedAttempt.run(bound: .milliseconds(50)) {
            try await Task.sleep(for: .seconds(30))
        }
        guard case .timedOut = outcome else { return XCTFail("\(outcome)") }
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(5))
        let finished = await NodeAccountBoundedAttempt.run(bound: .seconds(5)) {}
        guard case .finished = finished else { return XCTFail("\(finished)") }
    }
}

private final class LockedBool: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Bool
    init(_ value: Bool) { stored = value }
    var value: Bool {
        get { lock.withLock { stored } }
        set { lock.withLock { stored = newValue } }
    }
}
