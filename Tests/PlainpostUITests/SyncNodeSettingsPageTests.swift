import XCTest
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostAccountRuntime
@testable import PlainpostUI
import Combine

#if os(macOS)
    import AppKit
    import SwiftUI

    /// The macOS Settings "Sync Node" page hosted in a native window over a Node-account
    /// page model. Assertions read the hosted accessibility tree and interactions go through
    /// accessibility presses.
    @MainActor
    final class SyncNodeSettingsPageTests: XCTestCase {
        /// A Status-section row label, shown only for a connected Node account.
        private static let statusRow = "Storage"

        func testMacSettingsListSyncNodeThenCalendars() {
            XCTAssertEqual(PlainpostSettingsGroup.plainpost.sections, [.syncNode, .calendars])
            XCTAssertEqual(PlainpostSettingsSection.syncNode.title, "Plainpost Sync")
            XCTAssertEqual(PlainpostSettingsSection.syncNode.systemImage, "arrow.triangle.2.circlepath")
        }

        /// A device with no Node account (a Direct Mac) gets Set Up a Sync Node and Join with
        /// a Code, then what a Sync Node adds.
        func testWithoutANodeAccountThePageOffersSetUpAndJoin() async throws {
            let host = hostSettings(await page(.none))
            defer { host.close() }
            let shows = await host.waitFor { elements in
                elements.contains { HostedAX.identifier($0) == "sync-node.entry.set-up" }
                    && elements.contains { HostedAX.identifier($0) == "sync-node.entry.join" }
                    && elements.flatMap(HostedAX.texts).contains("What your own server adds")
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            XCTAssertNil(host.element(identifier: "sync-node.node-account.erase"), "no Node to erase")
            XCTAssertFalse(host.allTexts().contains(Self.statusRow), "no Node details without a Node account")
        }

        /// The ways in are link rows in one card, one under another, each as wide as the card (the
        /// page's one row anatomy, as its devices).
        func testEntryActionsAreThreeRowsInOneCard() async throws {
            let model = NodeAccountPageModel(dependencies: .init(
                performer: FixedNodeTrustRunner(state: .none), authenticator: NoopLocalApprovalAuthenticator(),
                deviceLabel: "Olha's Mac",
                profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
                recoverDevice: { _, _, _, _, _ in }
            ))
            await model.refresh()
            let host = hostSettings(model)
            defer { host.close() }
            let ids = ["sync-node.entry.set-up", "sync-node.entry.join", "sync-node.entry.recovery-key"]
            let shows = await host.waitFor { elements in ids.allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } } }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            let frames = try ids.map { try host.frame(identifier: $0) }
            XCTAssertTrue(frames.allSatisfy { abs($0.minX - frames[0].minX) < 1 }, "one column: \(frames)")
            XCTAssertTrue(frames.allSatisfy { abs($0.width - frames[0].width) < 1 }, "equal widths: \(frames)")
            // Accessibility frames are in screen coordinates, so y grows upwards.
            XCTAssertGreaterThan(frames[0].minY, frames[1].minY)
            XCTAssertGreaterThan(frames[1].minY, frames[2].minY)
            if let directory = ProcessInfo.processInfo.environment["PLAINPOST_TILE_SNAPSHOT"] {
                let target = host.window.contentView?.superview ?? host.hostingView
                target.displayIfNeeded()
                let bitmap = try XCTUnwrap(target.bitmapImageRepForCachingDisplay(in: target.bounds))
                target.cacheDisplay(in: target.bounds, to: bitmap)
                try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: directory).appendingPathComponent("mac-tiles.png"))
            }
        }

        func testWithoutAPageModelThePageExplainsASyncNode() async throws {
            let host = hostSettings(nil)
            defer { host.close() }
            let shows = await host.waitFor { _ in
                host.texts(identifier: "sync-node.settings.status").contains("Not Set Up")
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
        }

        /// A connected Node account: Devices, the Node's mail accounts with the move, the
        /// server and its details, then Erase; what a Sync Node adds stays last.
        func testAConnectedNodeAccountShowsDevicesAccountsServerAndDetails() async throws {
            let move = SyncNodeAccountMoveModel { _ in .moved }
            move.refresh(directAccounts: [.init(id: AccountID("pat"), email: "pat@example.test")])
            let host = hostSettings(await page(member), nodeSettings: Self.reachableNode(), accountMove: move)
            defer { host.close() }
            // A kit value row reads as one element ("Storage, 1 byte of 2 bytes"): rows are found by their start.
            func index(_ texts: [String], _ prefix: String) -> Int? { texts.firstIndex { $0.hasPrefix(prefix) } }
            let shows = await host.waitFor { elements in
                let texts = elements.flatMap(HostedAX.texts)
                return ["Devices", "Mail accounts", "Your server", Self.statusRow, "What your own server adds"].allSatisfy { index(texts, $0) != nil }
                    && elements.contains { HostedAX.identifier($0) == "sync-node.move-all" }
                    && elements.contains { HostedAX.identifier($0) == "sync-node.node-account.erase" }
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            let texts = host.allTexts()
            let devices = try XCTUnwrap(texts.firstIndex(of: "Devices"))
            let accounts = try XCTUnwrap(texts.firstIndex(of: "Mail accounts"))
            let offer = try XCTUnwrap(texts.firstIndex(of: "Move 1 Account to Plainpost Sync"))
            let server = try XCTUnwrap(texts.firstIndex(of: "Your server"))
            let address = try XCTUnwrap(index(texts, "Address"))
            let details = try XCTUnwrap(index(texts, Self.statusRow))
            let features = try XCTUnwrap(texts.lastIndex(of: "What your own server adds"))
            XCTAssertLessThan(devices, accounts)
            XCTAssertLessThan(accounts, offer)
            XCTAssertLessThan(offer, server, "the move comes before the server's card")
            XCTAssertLessThan(server, address)
            XCTAssertLessThan(address, details, "the Node's details follow its address, in one card")
            XCTAssertLessThan(details, features, "what your own server adds stays last")
            XCTAssertTrue(texts.contains { $0.contains("node.example.ts.net") })
            XCTAssertNil(host.element(identifier: "sync-node.entry.set-up"), "a Node account has no entry points")
        }

        /// A connected page offers Stop Using This Server next to Erase.
        func testAConnectedPageOffersStopUsing() async throws {
            let host = hostSettings(await page(member), nodeSettings: Self.reachableNode())
            defer { host.close() }
            let shows = await host.waitFor { elements in
                elements.contains { HostedAX.identifier($0) == "sync-node.node-account.stop-using" }
                    && elements.contains { HostedAX.identifier($0) == "sync-node.node-account.erase" }
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
        }

        /// A server that no longer knows this Mac: it says so first and offers Set Up Again and
        /// Stop Using, and nothing that needs the server (devices, recovery key, Erase).
        func testAServerThatForgotThisMacOffersOnlySetUpAgainAndStopUsing() async throws {
            var forgotten = member
            forgotten.sync = .notKnown
            let host = hostSettings(await page(forgotten), nodeSettings: Self.reachableNode())
            defer { host.close() }
            let shows = await host.waitFor { elements in
                elements.contains { HostedAX.identifier($0) == "sync-node.overview.set-up-again" }
                    && elements.contains { HostedAX.identifier($0) == "sync-node.overview.stop-using" }
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            XCTAssertTrue(host.texts(identifier: "sync-node.settings.status").contains("Your server was reset or no longer knows this Mac"))
            for gone in ["sync-node.node-account.erase", "sync-node.node-account.add-device", "sync-node.node-account.stop-using"] {
                XCTAssertNil(host.element(identifier: gone), gone)
            }
            let texts = host.allTexts()
            XCTAssertFalse(texts.contains("Devices"))
            XCTAssertFalse(texts.contains { $0.localizedCaseInsensitiveContains("recovery key") })
            XCTAssertTrue(texts.contains { $0.contains("node.example.ts.net") }, "the address says which server it was")
        }

        /// Each of the Node's mail accounts shows how it's doing, in plain words.
        func testAConnectedNodeAccountShowsEachMailAccountsState() async throws {
            let states: [(String, NodeSyncMailAccountState)] = [
                ("ada@example.test", .ready), ("grace@example.test", .degraded),
                ("lin@example.test", .authenticationRequired), ("max@example.test", .unknown),
                ("ida@example.test", .degraded),
            ]
            let accounts = states.enumerated().map { index, entry in
                NodeMailAccount(
                    logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: UInt8(index + 1), count: 32))!,
                    providerIdentity: entry.0, providerKind: "generic", isPrimary: index == 0, state: entry.1, mailboxes: [],
                    reason: entry.1 == .authenticationRequired ? .providerAuthentication : entry.0 == "grace@example.test" ? .providerTimeout : nil
                )
            }
            let host = hostSettings(await page(member), nodeSettings: Self.reachableNode(), nodeAccounts: SyncNodeAccountsModel { accounts })
            defer { host.close() }
            let shows = await host.waitFor { elements in
                let texts = elements.flatMap(HostedAX.texts)
                return ["On your own server", "Can’t sync", "Still syncing", "Needs sign-in", "Problem", "Your server"].allSatisfy(texts.contains)
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            let texts = host.allTexts()
            for (identity, _) in states {
                XCTAssertNotNil(host.element(identifier: "sync-node.account.\(identity)"), identity)
            }
            XCTAssertTrue(texts.contains(SyncNodeAccountHealth.needsSignIn.detail), "a sign-in problem says what it means")
            for reason in [NodeSyncProblemReason.providerAuthentication, .providerTimeout] {
                XCTAssertTrue(texts.contains(try XCTUnwrap(reason.plainMessage)), "an account says why the Node can't sync it: \(reason)")
            }
            XCTAssertFalse(texts.contains { $0.contains("authentication_required") || $0.contains("degraded") }, "never the wire words")
        }

        /// The move shows a centered card while it runs, then a summary with Done.
        func testTheMoveShowsACenteredProgressCardThenASummary() async throws {
            let pat = SyncNodeAccountMoveModel.Account(id: AccountID("pat"), email: "pat@example.test")
            let gil = SyncNodeAccountMoveModel.Account(id: AccountID("gil"), email: "gil@example.test")
            let gate = MoveGate()
            let move = SyncNodeAccountMoveModel { id in
                if id == pat.id { await gate.wait() }
                return id == pat.id ? .switchPending : .failed("Plainpost couldn’t confirm your own server’s answer.", code: "provider_kind")
            }
            move.refresh(directAccounts: [pat, gil])
            let host = AcceptanceHost(
                Color.clear.frame(width: 600, height: 500).syncNodeMoveProgress(move),
                size: NSSize(width: 600, height: 500)
            )
            defer { host.close() }
            let running = Task { await move.moveAll() }
            let moving = await host.waitFor { elements in
                let texts = elements.flatMap(HostedAX.texts)
                return texts.contains("Moving pat@example.test to your own server…") && texts.contains("1 of 2")
            }
            XCTAssertTrue(moving, host.axDump().joined(separator: "\n"))
            XCTAssertNil(host.element(identifier: "sync-node.move.card.done"), "it can't be closed mid-move")
            gate.open()
            await running.value
            let summary = await host.waitFor { elements in
                let texts = elements.flatMap(HostedAX.texts)
                return texts.contains("Moved 1 of 2 accounts") && texts.contains { $0.contains("provider_kind") }
                    && texts.contains { $0.contains("switches automatically") }
            }
            XCTAssertTrue(summary, "presents=\(move.presentsProgress) phase=\(move.phase) results=\(move.results.count)\n" + host.axDump().joined(separator: "\n"))
            try await host.press(identifier: "sync-node.move.card.done")
            let closed = await host.waitFor { elements in !elements.contains { HostedAX.identifier($0) == "sync-node.move.card" } }
            XCTAssertTrue(closed, host.axDump().joined(separator: "\n"))
        }

        /// An account that needs attention says why when the Node names a reason this app
        /// knows; a ready account, or a reason only a newer app knows, adds nothing.
        func testAnAccountRowSaysWhyOnlyWhenItNeedsAttention() {
            func account(_ state: NodeSyncMailAccountState, _ reason: NodeSyncProblemReason?) -> NodeMailAccount {
                NodeMailAccount(logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 3, count: 32))!, providerIdentity: "ada@example.test",
                                providerKind: "generic", isPrimary: true, state: state, mailboxes: [], reason: reason)
            }
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.authenticationRequired, .providerAuthentication)]).map(\.cause),
                           [NodeSyncProblemReason.providerAuthentication.plainMessage])
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.degraded, .providerDNS)]).map(\.cause), [NodeSyncProblemReason.providerDNS.plainMessage])
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.degraded, .unknown)]).map(\.cause), [nil])
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.ready, .providerTimeout)]).map(\.cause), [nil])
        }

        /// The report from the user: a TLS failure read "Still syncing … catching up". A
        /// degraded account the Node names a reason for can't sync; without one it's catching up.
        func testADegradedAccountWithAReasonCantSync() {
            func account(_ reason: NodeSyncProblemReason?) -> NodeMailAccount {
                NodeMailAccount(logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 3, count: 32))!, providerIdentity: "ada@example.test",
                                providerKind: "generic", isPrimary: true, state: .degraded, mailboxes: [], reason: reason)
            }
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.providerTLS)]).map(\.health), [.cantSync])
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(.unknown)]).map(\.health), [.cantSync])
            XCTAssertEqual(SyncNodeAccountsModel.rows([account(nil)]).map(\.health), [.stillSyncing])
            XCTAssertEqual(SyncNodeAccountHealth.cantSync.title, "Can’t sync")
            let listing = SyncNodeMailAccountListing(nodeRows: SyncNodeAccountsModel.rows([account(.providerTLS)]))
            XCTAssertEqual(listing.rows.first?.status.needsAttention, true)
            XCTAssertFalse(listing.rows.first?.status.detail?.contains("catching up") ?? true)
        }

        private let member = PlainpostNodeAccountState(
            membership: .member, hasSession: true, host: "node.example.ts.net",
            devices: [.init(id: "d1", platform: "macos", label: "Olha's Mac", isThisDevice: true)], sync: .current
        )

        // MARK: Settings › Plainpost Sync (P1-6 Task 11)

        private static let hostedFeatures = ["data_export.v1", "hosted.v1"]

        func testAHostedNodeShowsPlainpostSyncInsteadOfTheSelfHostErase() async throws {
            let fixture = await hostedFixture()
            let host = fixture.host
            defer { host.close() }
            let shows = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase" } }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            XCTAssertNil(host.element(identifier: "sync-node.node-account.erase"))
            let texts = host.allTexts()
            XCTAssertFalse(texts.contains { $0.contains("Move to your own server") })
            XCTAssertTrue(texts.contains("Plainpost Sync"), "the section title")
            XCTAssertEqual(host.texts(identifier: "plainpost-sync.settings.status").first, "On")
        }

        /// Once the app knows its Node is hosted, the whole page, the Settings list and the move
        /// speak of Plainpost Sync: no "Sync Node", Node or Tailscale (P1-6 Task 11b).
        func testAHostedNodesPageNeverSaysSyncNode() async throws {
            NodeWordingStore.shared.wording = .hosted
            defer { NodeWordingStore.shared.wording = .selfHost }
            let move = SyncNodeAccountMoveModel { _ in .moved }
            move.refresh(directAccounts: [.init(id: AccountID("pat"), email: "pat@example.test")])
            let fixture = await hostedFixture(accountMove: move)
            let host = fixture.host
            defer { host.close() }
            let shows = await host.waitFor { elements in
                let texts = elements.flatMap(HostedAX.texts)
                return elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase" }
                    && texts.contains("What Plainpost Sync adds") && texts.contains("Move 1 Account to Plainpost Sync")
            }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            let texts = host.allTexts()
            XCTAssertTrue(texts.contains("Devices that use Plainpost Sync. Add a Device shows a code your other device scans or opens."))
            for term in ["Sync Node", "Tailscale"] {
                XCTAssertFalse(texts.contains { $0.contains(term) }, "\(term): \(texts.filter { $0.contains(term) })")
            }
        }

        /// The app's wording follows the model's reading of its Node: hosted once the Node says so.
        func testTheWordingFollowsTheNodesHostedState() async throws {
            let fixture = await hostedFixture()
            defer { fixture.host.close() }
            let store = NodeWordingStore()
            store.follow(fixture.sync)
            XCTAssertEqual(store.wording, .selfHost)
            await fixture.sync.resumeIfNeeded()
            XCTAssertEqual(store.wording, .hosted)
            XCTAssertEqual(NodeWording.current, .selfHost, "tests never move the shared wording")
        }

        /// The last-known hosted flag seeds the next launch's wording before the Node is read, is
        /// written back when the model reads it, and is cleared when hosted membership ends.
        func testTheWordingIsRememberedAcrossLaunches() async throws {
            let suite = "NodeWordingTests.\(UUID().uuidString)"
            let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
            defer { defaults.removePersistentDomain(forName: suite) }

            // Launch 1: the Node says hosted, and the flag is saved.
            let first = await hostedFixture()
            defer { first.host.close() }
            let launch1 = NodeWordingStore()
            launch1.follow(first.sync, persistingIn: defaults)
            XCTAssertEqual(launch1.wording, .selfHost)
            await first.sync.resumeIfNeeded()
            XCTAssertTrue(defaults.bool(forKey: NodeWordingStore.hostedKey))

            // Launch 2: hosted from the first frame, and it stays hosted while the status can't be read.
            let unreadable = await hostedFixture(hosted: nil)
            defer { unreadable.host.close() }
            let launch2 = NodeWordingStore()
            launch2.follow(unreadable.sync, persistingIn: defaults)
            XCTAssertEqual(launch2.wording, .hosted, "seeded before the Node is read")

            // A finished erase ends hosted membership: the wording and the flag go.
            unreadable.sync.hostedMembershipEnded.send()
            XCTAssertEqual(launch2.wording, .selfHost)
            XCTAssertFalse(defaults.bool(forKey: NodeWordingStore.hostedKey))

            // Launch 3: hosted again, then the Node isn't hosted any more (membership ended): cleared.
            defaults.set(true, forKey: NodeWordingStore.hostedKey)
            let launch3 = NodeWordingStore()
            launch3.follow(unreadable.sync, persistingIn: defaults)
            XCTAssertEqual(launch3.wording, .hosted)
            await unreadable.sync.resumeIfNeeded() // the Node's status lists no hosted state
            XCTAssertEqual(launch3.wording, .selfHost)
            XCTAssertNil(defaults.object(forKey: NodeWordingStore.hostedKey))
        }

        /// A second follow replaces the first: the earlier model no longer moves the wording.
        func testASecondFollowReplacesTheFirst() async throws {
            let first = await hostedFixture()
            defer { first.host.close() }
            let second = await hostedFixture(hosted: nil)
            defer { second.host.close() }
            let store = NodeWordingStore()
            store.follow(first.sync)
            store.follow(second.sync)
            await first.sync.resumeIfNeeded()
            XCTAssertEqual(store.wording, .selfHost, "the first model's reading is no longer followed")
        }

        /// A hosted user whose Node was erased: Turn on Plainpost Sync where it's offered, and never
        /// "Set Up a Sync Node…" in the overview; nothing to act on where Turn on isn't offered.
        func testAHostedErasedStateOffersTurnOnOnlyWhereOffered() async throws {
            NodeWordingStore.shared.wording = .hosted
            defer { NodeWordingStore.shared.wording = .selfHost }
            for offered in [true, false] {
                let fixture = await hostedFixture(state: PlainpostNodeAccountState(membership: .erased), offered: offered)
                let host = fixture.host
                defer { host.close() }
                let settled = await host.waitFor { elements in elements.flatMap(HostedAX.texts).contains("Plainpost Sync erased") }
                XCTAssertTrue(settled, host.axDump().joined(separator: "\n"))
                XCTAssertEqual(host.element(identifier: "plainpost-sync.overview.turn-on") != nil, offered, "offered: \(offered)")
                XCTAssertNil(host.element(identifier: "sync-node.overview.set-up"))
                XCTAssertNil(host.element(identifier: "sync-node.overview.join-with-code"))
                if offered {
                    await fixture.sync.resumeIfNeeded() // the gate reads the Node's hosted state
                    try await host.press(identifier: "plainpost-sync.overview.turn-on")
                    let presented = await host.waitFor { _ in fixture.sync.presentedEntry == .settings }
                    XCTAssertTrue(presented, "Turn on goes through present(.settings)")
                }
            }
        }

        func testASelfHostedNodeKeepsItsPage() async throws {
            let fixture = await hostedFixture(features: ["mail_deltas_wait.v1"])
            let host = fixture.host
            defer { host.close() }
            let shows = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "sync-node.node-account.erase" } }
            XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
            XCTAssertNil(host.element(identifier: "plainpost-sync.settings.erase"))
            XCTAssertNil(host.element(identifier: "plainpost-sync.settings.status"))
        }

        func testTurnOnAppearsOnlyInBetaBuilds() async throws {
            for offered in [true, false] {
                let fixture = await hostedFixture(state: PlainpostNodeAccountState.none, offered: offered)
                let host = fixture.host
                let settled = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "sync-node.entry.set-up" } }
                XCTAssertTrue(settled, host.axDump().joined(separator: "\n"))
                XCTAssertEqual(host.element(identifier: "plainpost-sync.turn-on") != nil, offered, "offered \(offered)")
                host.close()
            }
        }

        func testDownloadMyDataNeedsTheExportCapability() async throws {
            let withExport = await hostedFixture(features: ["hosted.v1", "data_export.v1"])
            let hostA = withExport.host
            let shown = await hostA.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.download" } }
            XCTAssertTrue(shown, hostA.axDump().joined(separator: "\n"))
            hostA.close()
            let without = await hostedFixture(features: ["hosted.v1"])
            let hostB = without.host
            defer { hostB.close() }
            let erase = await hostB.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase" } }
            XCTAssertTrue(erase, hostB.axDump().joined(separator: "\n"))
            XCTAssertNil(hostB.element(identifier: "plainpost-sync.settings.download"))
        }

        func testTheEraseShowsBothPhases() async throws {
            var journal = PlainpostSyncJournal()
            journal.erasingTenantID = "t-1"
            let finishing = await hostedFixture(journal: journal, tenant: .erasing)
            let hostA = finishing.host
            let phase1 = await hostA.waitFor { _ in hostA.allTexts().contains(PlainpostSyncCopy.eraseFinishing) }
            XCTAssertTrue(phase1, hostA.axDump().joined(separator: "\n"))
            hostA.close()

            var finished = PlainpostSyncJournal(appPasswordAccounts: ["oleg@gmail.example"], addAgainAccounts: ["oleg@gmail.example"], eraseFinished: true)
            finished.erasingTenantID = "t-1"
            let done = await hostedFixture(journal: finished)
            let hostB = done.host
            defer { hostB.close() }
            let phase2 = await hostB.waitFor { _ in hostB.allTexts().contains(PlainpostSyncCopy.eraseDone) }
            XCTAssertTrue(phase2, hostB.axDump().joined(separator: "\n"))
            XCTAssertTrue(hostB.allTexts().contains("Revoke the Gmail app password"))
            XCTAssertTrue(hostB.allTexts().contains("Add oleg@gmail.example again to read it here."))
        }

        /// C1: a device that already left its erased Node (the page shows its entry points) still
        /// shows "Finishing up", then the confirmation.
        func testAnEraseShowsAfterTheDeviceLeftItsNode() async throws {
            var journal = PlainpostSyncJournal()
            journal.erasingTenantID = "t-1"
            let finishing = await hostedFixture(state: PlainpostNodeAccountState(), journal: journal, tenant: .erasing)
            let hostA = finishing.host
            let phase1 = await hostA.waitFor { _ in hostA.allTexts().contains(PlainpostSyncCopy.eraseFinishing) }
            XCTAssertTrue(phase1, hostA.axDump().joined(separator: "\n"))
            hostA.close()

            let finished = PlainpostSyncJournal(appPasswordAccounts: ["oleg@gmail.example"], addAgainAccounts: ["oleg@gmail.example"], eraseFinished: true)
            let done = await hostedFixture(state: PlainpostNodeAccountState(), journal: finished)
            let hostB = done.host
            defer { hostB.close() }
            let phase2 = await hostB.waitFor { _ in hostB.allTexts().contains(PlainpostSyncCopy.eraseDone) }
            XCTAssertTrue(phase2, hostB.axDump().joined(separator: "\n"))
            XCTAssertTrue(hostB.allTexts().contains("Revoke the Gmail app password"))
            try await hostB.press(identifier: "plainpost-sync.settings.erase-done-close")
            XCTAssertNotEqual(done.journal.load().eraseFinished, true)
        }

        /// N4: a device without a Node whose erase poll stopped on a failed read says so, with
        /// Try again, which reads again.
        func testAFailedEraseReadShowsWithTryAgainAfterTheDeviceLeftItsNode() async throws {
            var journal = PlainpostSyncJournal()
            journal.erasingTenantID = "t-1"
            let fixture = await hostedFixture(state: PlainpostNodeAccountState(), journal: journal, tenant: .erasing, tenantReadFails: true)
            let host = fixture.host
            defer { host.close() }
            let shown = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase-retry" } }
            XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
            XCTAssertTrue(host.allTexts().contains(PlainpostSyncCopy.unreachable))
            let reads = fixture.central.reads
            try await host.press(identifier: "plainpost-sync.settings.erase-retry")
            let again = await host.waitFor { _ in fixture.central.reads > reads }
            XCTAssertTrue(again, "Try again reads the tenant again")
            XCTAssertEqual(fixture.journal.load().erasingTenantID, "t-1", "kept until Central answers")
        }

        /// Closing the confirmation forgets the erase, so it doesn't come back after a relaunch.
        func testClosingTheEraseConfirmationAcknowledgesIt() async throws {
            let finished = PlainpostSyncJournal(appPasswordAccounts: [], addAgainAccounts: ["a@x.example"], eraseFinished: true)
            let fixture = await hostedFixture(journal: finished)
            let host = fixture.host
            defer { host.close() }
            let shown = await host.waitFor { _ in host.allTexts().contains(PlainpostSyncCopy.eraseDone) }
            XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
            try await host.press(identifier: "plainpost-sync.settings.erase-done-close")
            XCTAssertNotEqual(fixture.journal.load().eraseFinished, true, "the journal forgot the finished erase")
            XCTAssertFalse(host.allTexts().contains(PlainpostSyncCopy.eraseDone))
        }

        func testAScheduledStartOverShowsTheBannerFirst() async throws {
            let erasesAt = Date(timeIntervalSince1970: 1_800_000_000)
            let fixture = await hostedFixture(hosted: try NodeSyncHostedState(state: "active", eraseScheduledAt: erasesAt, eraseScheduleReason: "start_over"))
            await fixture.sync.resumeIfNeeded()
            let host = fixture.host
            defer { host.close() }
            let shown = await host.waitFor { elements in
                elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.start-over-banner" }
                    && elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.status" }
            }
            XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
            let banner = try host.frame(identifier: "plainpost-sync.settings.start-over-banner")
            let status = try host.frame(identifier: "plainpost-sync.settings.status")
            XCTAssertGreaterThan(banner.minY, status.minY, "the banner sits above the status (AppKit y grows upward)")
            XCTAssertNotNil(host.element(identifier: "plainpost-sync.settings.keep-my-data"))
        }

        /// The host's Node accounts name the per-account search rows (the iPhone host passes them
        /// the way the Mac one does).
        func testTheHostsNodeAccountsLabelThePerAccountSearchRows() async throws {
            let mailbox = LogicalMailboxID(rawValue: Data(repeating: 3, count: 32))!
            let account = NodeMailAccount(logicalMailboxID: mailbox, providerIdentity: "ada@example.test", providerKind: "generic", isPrimary: true, state: .ready, mailboxes: [], reason: nil)
            let settings = PlainpostNodeSearchSettings(bodyIndex: false, accounts: [.init(logicalMailboxID: AccountWireCodec.encodeBase64URL(mailbox.rawValue), override: "inherit", bodyIndex: false, rebuilding: false)])
            let fixture = await hostedFixture(searchSettings: settings, nodeAccounts: [account])
            let host = fixture.host
            defer { host.close() }
            let shown = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.search-account.\(AccountWireCodec.encodeBase64URL(mailbox.rawValue))" } }
            XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
            XCTAssertTrue(host.allTexts().contains("ada@example.test"))
        }

        /// Tapping the dialog's Erase button starts the erase (the dialog closing behind it must not
        /// cancel it): it asks for a fresh strong sign-in, Settings' sign-in sheet.
        func testTappingEraseConfirmStartsTheErase() async throws {
            let fixture = await hostedFixture()
            let host = fixture.host
            defer { host.close() }
            let ready = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase" } }
            XCTAssertTrue(ready, host.axDump().joined(separator: "\n"))
            try await host.press(identifier: "plainpost-sync.settings.erase")
            let confirm = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.erase-confirm" } || elements.flatMap(HostedAX.texts).contains(PlainpostSyncCopy.eraseTitle) }
            XCTAssertTrue(confirm, host.axDump().joined(separator: "\n"))
            try await host.press(identifier: "plainpost-sync.settings.erase-confirm")
            var asked = false
            for _ in 0 ..< 200 where !asked {
                asked = fixture.sync.settingsSignIn?.purpose == .stepUp
                if !asked { try await Task.sleep(for: .milliseconds(25)) }
            }
            XCTAssertTrue(asked, "the erase ran and asked for a step-up: " + host.axDump().joined(separator: "\n"))
            fixture.sync.settingsSignInClosed()
        }

        func testFinishConnectingOpensTheFlowAtTheChecklist() async throws {
            let moves = SyncNodeAccountMoveModel { _ in .appPasswordRequired }
            moves.refresh(directAccounts: [.init(id: AccountID("pat"), email: "pat@example.test", kind: .gmail)])
            let fixture = await hostedFixture(moves: moves)
            await fixture.sync.resumeIfNeeded() // the presenting window reads the Node's hosted state
            let host = fixture.host
            defer { host.close() }
            let shown = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.settings.finish-connecting" } }
            XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
            try await host.press(identifier: "plainpost-sync.settings.finish-connecting")
            XCTAssertEqual(fixture.sync.presentedEntry, .settings)
            XCTAssertEqual(fixture.sync.step, .accounts)
        }

        func testPresentChecklistNeedsAChecklist() async throws {
            let fixture = await hostedFixture()
            await fixture.sync.resumeIfNeeded()
            fixture.sync.presentChecklist()
            XCTAssertNil(fixture.sync.presentedEntry, "no move model, no checklist")
            fixture.host.close()
        }

        private struct HostedFixture {
            let host: AcceptanceHost
            let sync: PlainpostSyncModel
            let journal: SettingsJournal
            let central: SettingsCentral
        }

        private func hostedFixture(
            state: PlainpostNodeAccountState? = nil, features: [String] = hostedFeatures, offered: Bool = true,
            journal initial: PlainpostSyncJournal = PlainpostSyncJournal(), tenant: HostedTenant.State = .ready, tenantReadFails: Bool = false,
            hosted: NodeSyncHostedState? = try? NodeSyncHostedState(state: "active"),
            searchSettings: PlainpostNodeSearchSettings = PlainpostNodeSearchSettings(bodyIndex: false, accounts: []),
            nodeAccounts: [NodeMailAccount] = [], moves: SyncNodeAccountMoveModel? = nil,
            accountMove: SyncNodeAccountMoveModel? = nil
        ) async -> HostedFixture {
            let accountState = state ?? member
            let performer = SettingsPerformer(state: accountState, search: searchSettings)
            let page = NodeAccountPageModel(dependencies: .init(
                performer: performer, authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha's Mac",
                profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)
            ))
            await page.refresh()
            let journal = SettingsJournal(initial)
            let central = SettingsCentral(tenant: tenant)
            central.readFails = tenantReadFails
            let sync = PlainpostSyncModel(page: page, dependencies: .init(
                central: { central }, centralOrigin: { nil },
                appleSignIn: { _ in throw HostedCentralError.untrusted }, linkVerify: { _ in throw HostedCentralError.untrusted },
                localNodeID: { "11111111-1111-4111-8111-111111111111" }, hostedNodeState: { hosted },
                journal: journal, platform: .macos, turnOnOffered: offered,
                sleep: { _ in throw CancellationError() }, moves: moves
            ))
            let node = SyncNodeSettingsViewModel(
                snapshot: SyncNodeSettingsSnapshot(
                    version: "node", reachability: "reachable", syncLag: "2s", storage: "1/2 bytes", provider: "p",
                    mailboxAssignments: [], backup: "verified", endpoint: "https://node.example", updateStatus: "Current"
                ),
                refreshFeatures: { features }
            )
            await node.refresh()
            let accountSetup = AccountSetupViewModel.connectedPreview()
            var settingsHost = PlainpostSettingsHost()
            settingsHost.nodeAccountPage = page
            settingsHost.plainpostSync = sync
            settingsHost.nodeMailAccounts = nodeAccounts
            settingsHost.syncNodeAccountMove = accountMove
            let host = AcceptanceHost(
                SettingsWorkspace(
                    selection: .constant(.section(.syncNode)), accountSetup: accountSetup, nodeSettings: node,
                    aiProviderSettings: .preview(), aiIndexStatus: InboxViewModel.preview().aiIndexStatus,
                    auditLog: .preview(), mailRules: .preview(), mailLabels: .preview(),
                    maintenance: .preview(accountSetup: accountSetup)
                )
                .plainpostSettingsHost(settingsHost),
                size: NSSize(width: 1100, height: 1100)
            )
            return HostedFixture(host: host, sync: sync, journal: journal, central: central)
        }

        private static func reachableNode() -> SyncNodeSettingsViewModel {
            SyncNodeSettingsViewModel(
                snapshot: SyncNodeSettingsSnapshot(
                    version: "node", reachability: "reachable", syncLag: "2s", storage: "1/2 bytes", provider: "p",
                    mailboxAssignments: [], backup: "verified", endpoint: "https://node.example", updateStatus: "Current"
                )
            )
        }

        /// A loaded Node-account page whose runner answers every command with `state`.
        private func page(_ state: PlainpostNodeAccountState) async -> NodeAccountPageModel {
            let model = NodeAccountPageModel(dependencies: .init(
                performer: FixedNodeTrustRunner(state: state), authenticator: NoopLocalApprovalAuthenticator(),
                deviceLabel: "Olha's Mac",
                profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)
            ))
            await model.refresh()
            return model
        }

        private func hostSettings(
            _ page: NodeAccountPageModel?,
            nodeSettings: SyncNodeSettingsViewModel? = nil,
            accountMove: SyncNodeAccountMoveModel? = nil,
            nodeAccounts: SyncNodeAccountsModel? = nil
        ) -> AcceptanceHost {
            let accountSetup = AccountSetupViewModel.connectedPreview()
            var settingsHost = PlainpostSettingsHost()
            settingsHost.nodeAccountPage = page
            settingsHost.syncNodeAccountMove = accountMove
            settingsHost.syncNodeAccounts = nodeAccounts
            return AcceptanceHost(
                SettingsWorkspace(
                    selection: .constant(.section(.syncNode)),
                    accountSetup: accountSetup,
                    nodeSettings: nodeSettings,
                    aiProviderSettings: .preview(),
                    aiIndexStatus: InboxViewModel.preview().aiIndexStatus,
                    auditLog: .preview(),
                    mailRules: .preview(),
                    mailLabels: .preview(),
                    maintenance: .preview(accountSetup: accountSetup)
                )
                .plainpostSettingsHost(settingsHost),
                size: NSSize(width: 1100, height: 900)
            )
        }
    }

    private final class SettingsJournal: PlainpostSyncJournalStoring, @unchecked Sendable {
        private var value: PlainpostSyncJournal
        init(_ value: PlainpostSyncJournal) { self.value = value }
        func load() -> PlainpostSyncJournal { value }
        func save(_ journal: PlainpostSyncJournal) { value = journal }
    }

    private struct SettingsPerformer: PlainpostNodeTrustPerforming {
        let state: PlainpostNodeAccountState
        let search: PlainpostNodeSearchSettings
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            if case .searchSettings = command { return PlainpostNodeTrustReply(state: state, outcome: .searchSettings(search)) }
            return PlainpostNodeTrustReply(state: state)
        }
    }

    private final class SettingsCentral: HostedCentralServing, @unchecked Sendable {
        let tenantState: HostedTenant.State
        /// Every tenant read fails (not a network blip), and is counted.
        var readFails = false
        private(set) var reads = 0
        init(tenant: HostedTenant.State) { tenantState = tenant }
        private func tenant() -> HostedTenant {
            HostedTenant(
                id: "t-1", state: tenantState, step: nil, failure: nil, origin: nil, nodeID: "11111111-1111-4111-8111-111111111111", bootstrap: nil,
                erase: tenantState == .erasing ? HostedTenant.Erase(phase: "deleting", keyDestroyedAt: nil, purgedAt: nil) : nil,
                eraseScheduledAt: nil, createdAt: Date(timeIntervalSince1970: 0)
            )
        }
        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.untrusted }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession { throw HostedCentralError.untrusted }
        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
        func status() async throws -> HostedStatus { HostedStatus(account: .active, entitlements: [], tenant: tenant(), trialEndsAt: nil, renewsAt: nil) }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func tenant(id: String) async throws -> HostedTenant {
            reads += 1
            if readFails { throw HostedCentralError.untrusted }
            return tenant()
        }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}
    }

    private struct FixedNodeTrustRunner: PlainpostNodeTrustPerforming {
        let state: PlainpostNodeAccountState

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            PlainpostNodeTrustReply(state: state)
        }
    }

    @MainActor
    private final class MoveGate {
        private var continuation: CheckedContinuation<Void, Never>?
        private var isOpen = false
        func wait() async {
            guard !isOpen else { return }
            await withCheckedContinuation { continuation = $0 }
        }
        func open() {
            isOpen = true
            continuation?.resume()
            continuation = nil
        }
    }

#endif
