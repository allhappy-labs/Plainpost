import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
import PlainpostDB
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI
import PlainpostCore

/// A Sync Node membership the device can't see is never shown as a device that never had one
/// (both apps: the page, its overview and the banner above the mail are shared). The owner's
/// iPhone showed the first-time setup over a membership it had lost, with its accounts already
/// released and nothing saying why.
@MainActor
final class NodeAccountMembershipLossPageTests: XCTestCase {
    private typealias Overview = SyncNodeOverview
    private typealias State = PlainpostNodeAccountState

    private struct Unreadable: Error {}

    /// A Keychain whose membership item fails to read (a locked or damaged item, another build's group).
    private final class FailingSecrets: AccountSecretStoring, @unchecked Sendable {
        let base = InMemoryAccountSecretStore()
        func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? {
            if key.account == "memberships.v2" { throw Unreadable() }
            return try base.load(key)
        }
        func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws { try base.replace(value, key: key, attributes: attributes) }
        func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
            try base.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes)
        }
        func delete(_ key: AccountSecretKey) throws { try base.delete(key) }
    }

    func testAMembershipThatDoesntReadIsAskedAboutNotHiddenBehindTheEntryPoints() {
        let hint = NodeAccountPageModel.keychainHint(NodeAccountStore(secretStore: FailingSecrets()))
        XCTAssertTrue(hint(), "the runner is asked, and reports .unreadable (Try Again), not the first-time setup")
        XCTAssertFalse(NodeAccountPageModel.keychainHint(NodeAccountStore(secretStore: InMemoryAccountSecretStore()))(), "a device that never had one still shows the entry points")
    }

    func testAMissingMembershipWithItsAccountsKeptOwnsThePageAndSaysWhatHappened() throws {
        let store = NodeAccountStore(secretStore: InMemoryAccountSecretStore())
        try store.recordMissingMembership(nodeBackedAccounts: 2)
        XCTAssertTrue(NodeAccountPageModel.keychainHint(store)(), "the runner is asked")

        var state = State.none
        state.membershipMissing = true
        XCTAssertTrue(NodeAccountPageModel.ownsPage(state), "not the entry points")
        let page = Overview.nodeAccount(.init(state: state, isChecking: false, device: "iPhone", wording: .selfHost))
        XCTAssertEqual(page.state, .membershipMissing)
        XCTAssertEqual(page.title, "This iPhone has no Plainpost Sync details")
        XCTAssertEqual(page.tint, .failure)
        XCTAssertEqual(page.actions, [.reconnectThisDevice, .joinWithCode, .stopUsingServer])
        XCTAssertEqual(SyncNodeOverview.Action.reconnectThisDevice.accessibilityIdentifier, "sync-node.overview.reconnect")
        XCTAssertTrue(page.detail.joined().contains("were kept"), "it says nothing was released")
        XCTAssertTrue(page.detail.joined().contains("If you stopped using it on this iPhone, choose Stop Using to finish"),
                      "an older build's unfinished Stop Using reads the same, and is worded for")

        let banner = try XCTUnwrap(PlainpostSyncSecurityBannerContent(state: state, pendingRecovery: false, replaceDismissed: false))
        XCTAssertEqual(banner.kind, .membershipMissing, "said above the mail, not only in Settings")
        XCTAssertNil(PlainpostSyncSecurityBannerContent(state: .none, pendingRecovery: false, replaceDismissed: false))
    }

    /// Stop Using is offered for the kept accounts, also on a hosted Node's wording.
    func testAMissingMembershipOffersStopUsingAndAlertsOncePerIncident() async throws {
        var state = State.none
        state.membershipMissing = true
        state.membershipMissingSince = Date(timeIntervalSince1970: 1_794_474_611)
        let runner = ScriptedRunner(state: state)
        let suite = "NodeAccountMembershipLossPageTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        var alerts: [String] = []
        func model() -> NodeAccountPageModel {
            var dependencies = NodeAccountPageModel.Dependencies(
                performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "iPhone",
                profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
                localMembershipHint: { true }, securityAlert: { alerts.append($0) })
            dependencies.defaults = defaults
            return NodeAccountPageModel(dependencies: dependencies)
        }
        let first = model()
        await first.refresh()
        XCTAssertTrue(first.ownsPage)
        XCTAssertTrue(first.offersStopUsing(.selfHost))
        XCTAssertTrue(first.offersStopUsing(.hosted))
        XCTAssertEqual(alerts.count, 1, "the system alert says it once")
        await first.refresh()
        XCTAssertEqual(alerts.count, 1)

        // The next launch: the same incident doesn't sound again.
        await model().refresh()
        XCTAssertEqual(alerts.count, 1, "once per incident, not per launch")

        // A new incident (a later first sighting) does.
        var again = state
        again.membershipMissingSince = Date(timeIntervalSince1970: 1_794_900_000)
        await runner.set(again)
        await model().refresh()
        XCTAssertEqual(alerts.count, 2)
    }

    /// The system alert's identifier is the same in every process (`hashValue` isn't), so it replaces itself.
    func testTheSecurityAlertIdentifierIsStable() {
        XCTAssertEqual(PlainpostSyncSecurityAlert.stableIdentifier("This iPhone has no Plainpost Sync details"),
                       PlainpostSyncSecurityAlert.stableIdentifier("This iPhone has no Plainpost Sync details"))
        XCTAssertEqual(PlainpostSyncSecurityAlert.stableIdentifier(""), "cbf29ce484222325", "FNV-1a's offset basis")
        XCTAssertNotEqual(PlainpostSyncSecurityAlert.stableIdentifier("a"), PlainpostSyncSecurityAlert.stableIdentifier("b"))
    }

    /// An unreadable read is no change of membership: the hosts don't rebuild the accounts, and the calendar's
    /// cache (its view settings and create ledgers) isn't cleared as if this device left.
    func testOnlyADefiniteAnswerChangesMembership() async throws {
        XCTAssertEqual(NodeAccountPageModel.definiteMembership(State(membership: .member)), true)
        XCTAssertNil(NodeAccountPageModel.definiteMembership(State(membership: .unreadable)))
        var missing = State.none
        missing.membershipMissing = true
        XCTAssertNil(NodeAccountPageModel.definiteMembership(missing))
        XCTAssertNil(NodeAccountPageModel.definiteMembership(nil))
        for left in [State.none, State(membership: .removed), State(membership: .erased)] {
            XCTAssertEqual(NodeAccountPageModel.definiteMembership(left), false)
        }

        let runner = ScriptedRunner(state: State(membership: .member, hasSession: true))
        var changes = 0
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            membershipChanged: { changes += 1 }, localMembershipHint: { true }, securityAlert: { _ in }))
        await model.refresh()
        XCTAssertEqual(changes, 1, "became a member")
        await runner.set(State(membership: .unreadable))
        await model.refresh()
        XCTAssertEqual(changes, 1, "an unreadable read isn't leaving")
        await runner.set(State(membership: .member, hasSession: true))
        await model.refresh()
        XCTAssertEqual(changes, 1, "nor is reading it again joining")
        await runner.set(.none)
        await model.refresh()
        XCTAssertEqual(changes, 2, "a definite none is leaving")
    }

    /// Reconnect from the page: the address prompt when the stored session is gone, then the member page.
    func testReconnectAsksForTheAddressOnlyWhenNeededAndSaysWhyItFailed() async throws {
        var missing = State.none
        missing.membershipMissing = true
        let member = State(membership: .member, hasSession: true)
        let runner = ScriptedRunner(state: missing)
        var changes = 0
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "Olha's iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            membershipChanged: { changes += 1 }, localMembershipHint: { true }, securityAlert: { _ in }))
        await model.refresh()

        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: missing, failure: .reconnectNeedsAddress))
        let first = await model.reconnectThisDevice()
        XCTAssertFalse(first)
        XCTAssertTrue(model.isReconnectAddressPresented, "the server's address is asked for")
        XCTAssertEqual(model.reconnecting, .idle)

        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: missing, failure: .unreachable))
        model.reconnectAddress = "node.example.ts.net"
        await model.submitReconnectAddress()
        XCTAssertEqual(model.reconnecting, .failed(NodeAccountCopy.message(for: .unreachable)))
        XCTAssertTrue(model.ownsPage)

        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: member, outcome: .reconnected))
        await runner.set(member)
        let done = await model.reconnectThisDevice(address: "node.example.ts.net")
        XCTAssertTrue(done)
        XCTAssertEqual(model.state?.membership, .member)
        XCTAssertEqual(changes, 1, "a member again: the host picks up its accounts")
        let sent = await runner.commands
        XCTAssertEqual(sent.filter { $0.description == "reconnect" }.count, 3)
        XCTAssertTrue(sent.contains(.reconnect(serverAddress: "node.example.ts.net", label: "Olha's iPhone", accountID: nil)))

        for (failure, words) in [
            (PlainpostNodeTrustFailure.reconnectNoChain, "on another device and join again with a code, or use a code from your server’s setup tool"),
            (.reconnectRemoved, "removed this"),
            (.reconnectNotRecognizedAtAddress, "The server at that address didn’t recognise this"),
            (.reconnectOtherServer, "different server than its kept accounts"),
        ] {
            XCTAssertTrue(NodeAccountCopy.message(for: failure).contains(words), "\(failure)")
        }
    }

    /// The setup page (no membership, no kept accounts: the owner's iPhone, 2026-11-18) offers Reconnect when this
    /// device's Keychain still holds a chain that lists it, read locally without asking the runner; nothing else
    /// on the page changes. Its Reconnect is the page's own (the address prompt, the picker, the error words), and
    /// once it works the page is the member page and the hosts pick up the accounts.
    func testTheSetupPageOffersReconnectWhenThisDeviceStillHasItsServer() async throws {
        let runner = ScriptedRunner(state: State.none)
        let keychain = Flags()
        var changes = 0
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "Olha's iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            membershipChanged: { changes += 1 }, localMembershipHint: { keychain.member },
            reconnectHint: { keychain.savedChain }, securityAlert: { _ in }))

        await model.refresh()
        XCTAssertFalse(model.ownsPage, "the setup page")
        XCTAssertFalse(model.offersReconnect, "nothing saved: no Reconnect")

        keychain.savedChain = true
        await model.refresh()
        XCTAssertFalse(model.ownsPage)
        XCTAssertTrue(model.offersReconnect)
        let asked = await runner.commands
        XCTAssertTrue(asked.isEmpty, "read from this device's Keychain: nothing goes to the runner, no XPC on the Mac")
        #if os(macOS)
        XCTAssertEqual(SyncNodeOverview.Action.reconnectThisDevice.title, "Reconnect This Mac")
        #else
        XCTAssertEqual(SyncNodeOverview.Action.reconnectThisDevice.title, "Reconnect This iPhone")
        #endif
        XCTAssertEqual(NodeAccountCopy.reconnectFromSetUpFooter(device: "iPhone", wording: .selfHost),
                       "This iPhone still has your server’s details. Reconnect it to pick up where it left off, with no code.")

        // The stored session is gone too: the address, as on the missing-membership page.
        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: State.none, failure: .reconnectNeedsAddress))
        let first = await model.reconnectThisDevice()
        XCTAssertFalse(first)
        XCTAssertTrue(model.isReconnectAddressPresented)
        XCTAssertTrue(model.offersReconnect, "still offered")

        let member = State(membership: .member, hasSession: true)
        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: member, outcome: .reconnected))
        await runner.set(member)
        keychain.member = true
        model.reconnectAddress = "node.example.ts.net"
        await model.submitReconnectAddress()
        XCTAssertEqual(model.state?.membership, .member)
        XCTAssertTrue(model.ownsPage, "the member page")
        XCTAssertFalse(model.offersReconnect)
        XCTAssertEqual(changes, 1, "a member again: the hosts start the Node's client, which switches the accounts back")
        let sent = await runner.commands
        XCTAssertTrue(sent.contains(.reconnect(serverAddress: "node.example.ts.net", label: "Olha's iPhone", accountID: nil)))

        // A membership gone missing keeps its own page (Reconnect is its overview's action), never this offer.
        var missing = State.none
        missing.membershipMissing = true
        await runner.set(missing)
        await model.refresh()
        XCTAssertTrue(model.ownsPage)
        XCTAssertFalse(model.offersReconnect)
    }

    private final class Flags: @unchecked Sendable {
        var member = false
        var savedChain = false
    }

    /// "Use a Recovery Key" on a device the Node still lists: no dead end, it offers Reconnect with the address
    /// the person already gave, and the key isn't used.
    func testARecoveryKeyOnAListedDeviceOffersReconnect() async throws {
        var missing = State.none
        missing.membershipMissing = true
        let runner = ScriptedRunner(state: missing)
        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: State(membership: .member, hasSession: true), outcome: .reconnected))
        let recovered = Counter()
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            localMembershipHint: { true },
            recoverDevice: { _, _, _, _, _ in recovered.add(); throw NodeAccountRecovery.Failure.stillInChain(try PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")) },
            securityAlert: { _ in }))
        await model.refresh()
        let flow = model.useRecoveryKey
        flow.words = try RecoveryKey.generate().words.joined(separator: " ")
        flow.address = "https://node.example.ts.net:8443"
        await flow.submit()
        XCTAssertEqual(flow.phase, .reconnectInstead)
        XCTAssertEqual(recovered.value, 1)
        XCTAssertEqual(flow.words, "", "the words go: the key isn't needed")

        await runner.set(State(membership: .member, hasSession: true))
        await flow.reconnectInstead()
        XCTAssertEqual(flow.phase, .done)
        let sent = await runner.commands
        XCTAssertTrue(sent.contains { if case .reconnect(let address?, "iPhone", "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b") = $0 { return address.contains("node.example.ts.net") }; return false },
                      "the address the person gave, and only the account the Node there still lists this device in: \(sent)")
        XCTAssertEqual(model.state?.membership, .member)
    }

    /// An `.accounts` change (the hosts post one when a missing membership is first recorded) refreshes the page,
    /// posted from whatever thread changed the store: it reached the main-actor model off the main thread and
    /// trapped the isolation check at the iPhone's launch (the core's replay posts from its own task).
    func testAnAccountsChangeFromAnyThreadRefreshesThePage() async throws {
        var missing = State.none
        missing.membershipMissing = true
        let runner = ScriptedRunner(state: State.none)
        let page = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            localMembershipHint: { true }, securityAlert: { _ in }))
        let account = DeviceAccountModel(nodeAccountPage: page)
        await page.refresh()
        XCTAssertFalse(page.ownsPage)

        await runner.set(missing)
        await Task.detached { MailStoreChangeSignal.post(scope: .mailbox) }.value
        await Task.detached { MailStoreChangeSignal.post(scope: .accounts) }.value
        for _ in 0..<200 where !page.ownsPage { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertTrue(page.ownsPage, "the page read the missing membership at once")
        XCTAssertEqual(page.state?.membershipMissing, true)
        _ = account
    }

    private final class Counter: @unchecked Sendable {
        private let lock = NSLock()
        private var count = 0
        func add() { lock.withLock { count += 1 } }
        var value: Int { lock.withLock { count } }
    }

    /// Several saved servers fit: the person picks one, and Reconnect goes to that account only.
    func testSeveralSavedServersArePickedNotGuessed() async throws {
        var missing = State.none
        missing.membershipMissing = true
        let runner = ScriptedRunner(state: missing)
        let choices = [PlainpostNodeReconnectChoice(accountID: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b", nodeID: "8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e", host: "node.example.ts.net"),
                       PlainpostNodeReconnectChoice(accountID: "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", nodeID: "9ec4d476-950f-4199-9e90-97b448a045af", host: nil)]
        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: missing, outcome: .reconnectChoices(choices), failure: .reconnectChoose))
        await runner.reply(to: "reconnect", PlainpostNodeTrustReply(state: State(membership: .member, hasSession: true), outcome: .reconnected))
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NeverAuthenticator(), deviceLabel: "iPhone",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            localMembershipHint: { true }, securityAlert: { _ in }))
        await model.refresh()
        let first = await model.reconnectThisDevice()
        XCTAssertFalse(first)
        XCTAssertTrue(model.isReconnectPickerPresented)
        XCTAssertEqual(model.reconnectChoices, choices)
        XCTAssertEqual(NodeAccountCopy.reconnectChoice(choices[0]), "node.example.ts.net")
        XCTAssertEqual(NodeAccountCopy.reconnectChoice(choices[1]), "Server 9ec4d476")
        await model.pickReconnect(choices[1])
        let sent = await runner.commands
        XCTAssertTrue(sent.contains(.reconnect(serverAddress: nil, label: "iPhone", accountID: "7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d")), "only the picked account")
    }

    /// The one address reading for Reconnect and Use a Recovery Key: a trailing slash, any case, no scheme or port.
    func testTypedAddressesReadAlike() throws {
        let canonical = try XCTUnwrap(NodeEndpointURL.typed("https://node.example.ts.net:8443"))
        for typed in ["node.example.ts.net:8443", "node.example.ts.net:8443/", "HTTPS://NODE.Example.ts.net:8443/", "  https://node.example.ts.net:8443  "] {
            XCTAssertEqual(NodeEndpointURL.typed(typed), canonical, typed)
            XCTAssertEqual(PlainpostSyncUseRecoveryKeyModel.endpoint(typed), canonical, typed)
        }
        XCTAssertEqual(NodeEndpointURL.typed("node.example.ts.net"), NodeEndpointURL.typed("https://node.example.ts.net:443"), "https and 443 by default")
        XCTAssertNotNil(NodeEndpointURL.typed("node.example.ts.net"))
        XCTAssertNil(NodeEndpointURL.typed("not a server"))
        XCTAssertNil(NodeEndpointURL.typed(""))
    }

    private actor ScriptedRunner: NodeAccountTrustRunner {
        var state: State
        private var replies: [String: [PlainpostNodeTrustReply]] = [:]
        private(set) var commands: [PlainpostNodeTrustCommand] = []
        init(state: State) { self.state = state }
        func set(_ next: State) { state = next }
        func reply(to command: String, _ reply: PlainpostNodeTrustReply) { replies[command, default: []].append(reply) }
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            commands.append(command)
            if var queued = replies[command.description], !queued.isEmpty {
                let next = queued.removeFirst()
                replies[command.description] = queued
                return next
            }
            return PlainpostNodeTrustReply(state: state)
        }
    }

    private struct NeverAuthenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }
}
