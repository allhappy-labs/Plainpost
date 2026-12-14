import Foundation
import Observation
import XCTest
import PlainpostAccountProtocol
import PlainpostCore
@testable import PlainpostAccountRuntime
import PlainpostServiceIPC
@testable import PlainpostUI

/// Hosted users never see "Sync Node", "Node" as a product noun, or Tailscale and server
/// instructions; your own server's words stay as they were (P1-6 Task 11b).
@MainActor
final class NodeWordingTests: XCTestCase {
    private typealias Overview = SyncNodeOverview

    /// Words hosted text must not use.
    private static let selfHostTerms = ["Sync Node", "Node", "Tailscale", "tailnet", "Server Setup", "your server"]

    private func assertHosted(_ texts: [String], file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertFalse(texts.isEmpty, file: file, line: line)
        for text in texts {
            for term in Self.selfHostTerms where text.localizedCaseInsensitiveContains(term) {
                XCTFail("hosted text says \"\(term)\": \(text)", file: file, line: line)
            }
        }
    }

    func testTheNamesAndPhrases() {
        XCTAssertEqual(NodeWording.selfHost.productName, "Plainpost Sync")
        XCTAssertEqual(NodeWording.hosted.productName, "Plainpost Sync")
        XCTAssertEqual(NodeWording.selfHost.yourName, "your own server")
        XCTAssertEqual(NodeWording.hosted.yourName, "Plainpost Sync")
        XCTAssertEqual(NodeWording.selfHost.yourNameCapitalized, "Your own server")
        XCTAssertEqual(NodeWording.selfHost.yourNamePossessive, "your own server’s")
        XCTAssertEqual(NodeWording.hosted.yourNamePossessive, "Plainpost Sync’s")
        XCTAssertEqual(NodeWording.selfHost.theName, "your server")
        XCTAssertEqual(NodeWording.selfHost.theNameCapitalized, "Your server")
        XCTAssertEqual(NodeWording.selfHost.aName, "your own server")
        XCTAssertEqual(NodeWording.hosted.aName, "Plainpost Sync")
        XCTAssertEqual(NodeWording.selfHost.calendarUnavailable, "Connect your server to set up Google Calendar or CalDAV.")
        XCTAssertEqual(NodeWording.hosted.calendarUnavailable, "Turn on Plainpost Sync to set up Google Calendar or CalDAV.")
    }

    /// Tests never follow a model, so the shared wording is your own server's.
    func testTheSharedWordingIsSelfHostUntilTheAppFollowsAModel() {
        XCTAssertEqual(NodeWording.current, .selfHost)
        XCTAssertEqual(PlainpostSettingsSection.syncNode.title, "Plainpost Sync")
    }

    func testAStoreTellsObserversWhenTheWordingChanges() {
        let store = NodeWordingStore()
        let changed = Flag()
        withObservationTracking { _ = store.wording } onChange: { changed.value = true }
        store.wording = .selfHost
        XCTAssertFalse(changed.value, "the same wording isn't a change")
        store.wording = .hosted
        XCTAssertTrue(changed.value)
        XCTAssertEqual(store.wording, .hosted)
    }

    // MARK: Hosted vs your own server, per place

    func testTheSettingsListTitle() {
        withWording(.hosted) { XCTAssertEqual(PlainpostSettingsSection.syncNode.title, "Plainpost Sync") }
        XCTAssertEqual(PlainpostSettingsSection.syncNode.title, "Plainpost Sync")
    }

    func testOverviewOnAHostedNode() {
        func overview(_ state: PlainpostNodeAccountState?, _ wording: NodeWording) -> Overview {
            Overview.nodeAccount(.init(state: state, device: "Mac", wording: wording))
        }
        let unreachable = PlainpostNodeAccountState(membership: .member, hasSession: true, sync: .unreachable)
        XCTAssertEqual(overview(unreachable, .selfHost).title, "Can’t reach your own server")
        XCTAssertEqual(overview(unreachable, .selfHost).detail, [Overview.unreachableDetail, "Check that Tailscale is on, on this Mac and on your server."])
        XCTAssertEqual(overview(unreachable, .hosted).title, "Can’t reach Plainpost Sync")
        XCTAssertEqual(overview(unreachable, .hosted).detail, ["Check your internet connection and try again."])

        let erased = PlainpostNodeAccountState(membership: .erased)
        XCTAssertEqual(overview(erased, .selfHost).actions, [.setUpSyncNode, .joinWithCode])
        XCTAssertEqual(overview(erased, .hosted).title, "Plainpost Sync erased")
        XCTAssertEqual(overview(erased, .hosted).actions, [], "a hosted Node isn't set up from a Server Setup file")

        let fork = PlainpostNodeAccountState(membership: .member, hasSession: true, sync: .fork)
        XCTAssertEqual(overview(fork, .selfHost).detail, ["Your server’s device history couldn’t be matched to this Mac’s. It may be behind, for example restored from an old backup, or have a different history. This Mac kept its own list. Check your server before you add or remove devices."])
        XCTAssertEqual(Overview.noSyncNode(for: .hosted).title, "Plainpost Sync is off")
        XCTAssertEqual(Overview.noSyncNode(for: .selfHost), Overview.noSyncNode)
    }

    /// The hosted no-Node and erased states offer Turn on where the build offers it, else nothing.
    func testHostedStartStatesOfferTurnOnOnlyWhereOffered() {
        for membership in [PlainpostNodeAccountState.Membership.none, .erased] {
            let state = PlainpostNodeAccountState(membership: membership)
            let offered = Overview.nodeAccount(.init(state: state, device: "Mac", wording: .hosted, turnOnOffered: true))
            XCTAssertEqual(offered.actions, [.turnOnPlainpostSync], "\(membership)")
            XCTAssertEqual(offered.actions.first?.title, "Turn on Plainpost Sync")
            XCTAssertEqual(offered.actions.first?.accessibilityIdentifier, "plainpost-sync.overview.turn-on")
            XCTAssertEqual(Overview.nodeAccount(.init(state: state, device: "Mac", wording: .hosted, turnOnOffered: false)).actions, [], "\(membership)")
            XCTAssertEqual(Overview.nodeAccount(.init(state: state, device: "Mac", wording: .selfHost, turnOnOffered: true)).actions,
                           [.setUpSyncNode, .joinWithCode], "your own server keeps its actions")
        }
    }

    func testCopyOnAHostedNode() {
        XCTAssertEqual(NodeAccountCopy.message(for: .unreachable, wording: .selfHost), "Can’t reach your server. Check that it’s running and that Tailscale is on.")
        XCTAssertEqual(NodeAccountCopy.message(for: .unreachable, wording: .hosted), "Can’t reach Plainpost Sync. Check your internet connection and try again.")
        XCTAssertEqual(NodeAccountCopy.message(for: .untrusted, wording: .selfHost), "Plainpost couldn’t verify your own server’s answer.")
        XCTAssertEqual(NodeAccountCopy.message(for: .cannotRemoveNode, wording: .selfHost), "Your server itself can’t be removed.")
        XCTAssertEqual(NodeAccountCopy.message(for: .appUpdateRequired, wording: .selfHost), "This version of Plainpost is too old for your own server. Update Plainpost.")
        XCTAssertEqual(NodeAccountCopy.message(for: .appUpdateRequired, wording: .hosted), "This version of Plainpost is too old for Plainpost Sync. Update Plainpost.")
        XCTAssertEqual(NodeAccountCopy.joinMessage(for: .refused, wording: .hosted), "Plainpost Sync didn’t accept this code. Ask for a new one on your other device.")
        XCTAssertEqual(NodeAccountCopy.joinPrompt(label: "Ada", platform: "macos", wording: .selfHost), "Ada (Mac) wants to join your own server")
        XCTAssertEqual(NodeAccountCopy.joinPrompt(label: "Ada", platform: "macos", wording: .hosted), "Ada (Mac) wants to join Plainpost Sync")
        XCTAssertEqual(NodeAccountCopy.approveReason(label: "Ada", wording: .selfHost), "Add Ada to your own server")
        XCTAssertEqual(NodeAccountCopy.removeReason(name: "Ada", wording: .hosted), "Remove Ada from Plainpost Sync")
        XCTAssertEqual(NodeAccountCopy.notificationsFooter(.selfHost), "Notifications come through Plainpost’s push service. Turning them on asks you to sign in with Apple once. Your mail stays on your server.")
        XCTAssertEqual(NodeAccountCopy.notificationsNodeTooOld(.selfHost), "Your server can’t send notifications yet. Update it, then try again.")
        XCTAssertEqual(NodeAccountCopy.notificationsServerMismatch(.selfHost), "Your own server uses a different Plainpost server than this device, so notifications can’t be turned on here.")
    }

    func testPageSectionsOnAHostedNode() {
        XCTAssertEqual(NodeAccountDevicesSection.footer(canChangeDevices: true, wording: .selfHost), "Devices that use this server. Add a Device shows a code your other device scans or opens.")
        XCTAssertEqual(NodeAccountDevicesSection.footer(canChangeDevices: false, wording: .selfHost), "Devices can’t be added or removed until your own server’s device list matches this one.")
        XCTAssertEqual(NodeAccountAddDeviceSheet.instructions(.hosted, turnOnOffered: true), "On your other device, open Plainpost, choose Turn on Plainpost Sync, then Join with a Code. Scan this code, or send the link with Share.")
        XCTAssertEqual(NodeAccountAddDeviceSheet.instructions(.hosted, turnOnOffered: false), "On your other device, open Plainpost and choose Join with a Code. Scan this code, or send the link with Share.")
        XCTAssertEqual(NodeAccountAddDeviceSheet.instructions(.selfHost, turnOnOffered: true), NodeAccountAddDeviceSheet.instructions(.selfHost, turnOnOffered: false))
        XCTAssertEqual(NodeAccountAddDeviceSheet.instructions(.selfHost, turnOnOffered: false), "On your other device, open Plainpost, go to Settings, Plainpost Sync, and choose Join with a Code. Scan this code, or send the link with Share.")
        XCTAssertEqual(SyncNodeAccountHealth.ready.title(.selfHost), "On your own server")
        XCTAssertEqual(SyncNodeAccountHealth.ready.title(.hosted), "On Plainpost Sync")
        XCTAssertEqual(SyncNodeAccountHealth.stillSyncing.detail(.hosted), "Plainpost Sync is still catching up with this account. New mail may arrive late until it’s done.")
        XCTAssertEqual(SyncNodeMailAccountsSection.confirmationTitle(count: 2, wording: .selfHost), "Move 2 accounts to your own server?")
        XCTAssertEqual(SyncNodeMailAccountsSection.moveExplanation(.hosted, includesGmail: true), "Plainpost Sync gets each account’s saved password and syncs its mail from now on. Gmail accounts use an app password.")
        XCTAssertEqual(SyncNodeMailAccountsSection.moveExplanation(.hosted, includesGmail: false), "Plainpost Sync gets each account’s saved password and syncs its mail from now on.")
        XCTAssertEqual(SyncNodeMailAccountsSection.moveExplanation(.selfHost, includesGmail: false), "Your server gets each account’s saved password and syncs its mail from now on.")
        XCTAssertEqual(SyncNodeMailAccountsSection.moveExplanation(.selfHost, includesGmail: true), "Your server gets each account’s saved password and syncs its mail from now on. Gmail accounts use an app password.")
        XCTAssertEqual(SyncNodeFeatureList(mode: .advertise).title, "What your own server adds")
        XCTAssertEqual(SyncNodeFeatureList(mode: .advertise, hosted: true).title, "What Plainpost Sync adds")
        XCTAssertEqual(SyncNodeFeatureList.needsUpdateText(hosted: false), "Needs a server update")
        XCTAssertEqual(AccountSettingsPage.syncNodeFooter(.signedIn, wording: .hosted), "Plainpost Sync syncs this account. This \(ThisDevice.name) keeps its own sign-in and uses it only while Plainpost Sync can't be reached.")
        XCTAssertEqual(WritingStyleSectionText.footer(providerName: "Gmail", isNodeUser: true, wording: .hosted), "Learning reads your recent sent emails with Gmail. It syncs to your other devices through Plainpost Sync.")
    }

    func testMoveWordsFollowTheSharedWording() {
        let move = SyncNodeAccountMoveModel { _ in .moved }
        move.refresh(directAccounts: [.init(id: AccountID("pat"), email: "pat@example.test")])
        XCTAssertEqual(move.offerTitle, "Move 1 Account to Plainpost Sync")
        withWording(.hosted) {
            XCTAssertEqual(move.offerTitle, "Move 1 Account to Plainpost Sync")
            XCTAssertEqual(SyncNodeAccountMoveModel.switchPendingDetail, "Moved. Plainpost Sync is catching up; this \(ThisDevice.name) keeps showing your mail until it’s ready, then switches automatically.")
        }
    }

    // MARK: The sweep

    /// The Send options note for a Direct account, in both wordings.
    func testSendOptionsNoteFollowsTheWording() {
        XCTAssertEqual(ComposeSendOptionsSheet.needsSyncNote(.selfHost, turnOnOffered: false), "Send Later and Remind Me need an account on your own server.")
        XCTAssertEqual(ComposeSendOptionsSheet.needsSyncNote(.hosted, turnOnOffered: false), "Send Later and Remind Me need an account on Plainpost Sync.")
        // A Direct account in a beta build: Plainpost Sync is on offer, so no "your own server".
        XCTAssertEqual(ComposeSendOptionsSheet.needsSyncNote(.selfHost, turnOnOffered: true), "Send Later and Remind Me need an account on Plainpost Sync.")
    }

    /// The five lines Phase 2 left for after the merge, on your own server and hosted.
    func testNodeAccountLinesSayYourServer() {
        XCTAssertEqual(NodeAccountCopy.tailscaleHint, "Is Tailscale on? Your server is on your tailnet, so this device needs Tailscale turned on to reach it.")
        XCTAssertTrue(NodeAccountCopy.entryFooter.hasPrefix("Set up your own server"))
        XCTAssertEqual(NodeAccountCopy.eraseReason, "Erase your own server")
        XCTAssertEqual(NodeAccountCopy.message(for: .wrongServerSetup, wording: .selfHost), "This Server Setup file can’t set up your own server. Create a new one with your own server’s setup tool.")
        XCTAssertEqual(NodeAccountCopy.message(for: .setUpRefused, wording: .selfHost), "Your server is already set up. Join it with a code from one of your devices.")
        XCTAssertEqual(NodeAccountCopy.message(for: .setUpRefused, wording: .hosted), "Plainpost Sync is already set up. Join it with a code from one of your devices.")
        XCTAssertEqual(NodeAccountCopy.joinMessage(for: .unreachable, wording: .hosted), PlainpostSyncCopy.cantReach, "a hosted Node isn't on a tailnet")
    }

    /// Every hosted string of NodeAccountCopy, the overview and the page that a hosted Node can
    /// show, and every Plainpost Sync string: none speaks of a Sync Node, a Node or Tailscale.
    func testNoHostedStringSpeaksOfASyncNodeOrTailscale() {
        let hosted = NodeWording.hosted
        // Self-host-only paths: a Server Setup file and the self-hosted Erase.
        let selfHostOnly: Set<PlainpostNodeTrustFailure> = [.wrongServerSetup, .setUpRefused, .confirmationMismatch, .eraseNeedsOperator]
        let failures: [PlainpostNodeTrustFailure] = [
            .notAuthenticated, .expired, .invalidCode, .refused, .alreadyMember, .notAdmitted, .unreachable, .unavailable,
            .untrusted, .notMember, .cannotRemoveThisDevice, .cannotRemoveNode, .wrongServerSetup, .setUpRefused,
            .confirmationMismatch, .eraseNeedsOperator, .noDeviceIdentity, .busy, .invalidName, .notificationsUnavailable, .linkRefused,
        ]
        var texts = failures.filter { !selfHostOnly.contains($0) }.flatMap {
            [NodeAccountCopy.message(for: $0, wording: hosted), NodeAccountCopy.joinMessage(for: $0, wording: hosted)]
        }
        texts += [
            NodeAccountCopy.notificationsFooter(hosted), NodeAccountCopy.notificationsNodeTooOld(hosted),
            NodeAccountCopy.notificationsServerMismatch(hosted),
            NodeAccountCopy.notificationsMessage(for: CentralLinkFailure.centralMismatch, wording: hosted),
            NodeAccountCopy.joinPrompt(label: "Ada", platform: "ios", wording: hosted),
            NodeAccountCopy.joinPromptDetail(existingMember: false, wording: hosted),
            NodeAccountCopy.joinPromptDetail(existingMember: true, wording: hosted),
            NodeAccountCopy.approveReason(label: "Ada", wording: hosted), NodeAccountCopy.removeReason(name: "Ada", wording: hosted),
        ]
        let syncs: [PlainpostNodeAccountState.Sync?] = [nil, .current, .unreachable, .notReady, .failed, .fork, .rollback(resent: 1, waitingForOtherDevices: true)]
        var states: [PlainpostNodeAccountState?] = [nil, .init(membership: .unreadable), .init(membership: .none), .init(membership: .none, joinPending: true),
                                                    .init(membership: .erased), .init(membership: .removed), .init(membership: .member, hasSession: false)]
        states += syncs.map { PlainpostNodeAccountState(membership: .member, hasSession: true, host: "sync.plainpost.example", sync: $0) }
        for state in states {
            for offered in [false, true] {
                let overview = Overview.nodeAccount(.init(state: state, device: "Mac", wording: hosted, turnOnOffered: offered))
                texts += [overview.title] + overview.detail + overview.actions.map(\.title)
            }
        }
        texts += [Overview.noSyncNode(for: hosted).title] + Overview.noSyncNode(for: hosted).detail
        texts += [
            NodeAccountDevicesSection.footer(canChangeDevices: true, wording: hosted),
            NodeAccountDevicesSection.footer(canChangeDevices: false, wording: hosted),
            NodeAccountAddDeviceSheet.instructions(hosted, turnOnOffered: true),
            NodeAccountAddDeviceSheet.instructions(hosted, turnOnOffered: false),
            SyncNodeMailAccountsSection.confirmationTitle(count: 1, wording: hosted),
            SyncNodeMailAccountsSection.confirmationTitle(count: 3, wording: hosted),
            SyncNodeMailAccountsSection.moveExplanation(hosted, includesGmail: true),
            WritingStyleSectionText.footer(providerName: "Gmail", isNodeUser: true, wording: hosted),
            hosted.calendarUnavailable,
        ]
        texts += [SyncNodeSignIn.signedIn, .unavailable].map { AccountSettingsPage.syncNodeFooter($0, wording: hosted) }
        let health: [SyncNodeAccountHealth] = [.ready, .stillSyncing, .cantSync, .needsSignIn, .problem]
        texts += health.flatMap { [$0.title(hosted), $0.detail(hosted)] }
        let features = SyncNodeFeatureList(mode: .connected(nodeFeatures: []), hosted: true)
        texts += [features.title] + features.rows.flatMap { [$0.title, $0.detail, $0.state ?? ""] }
        texts += Self.plainpostSyncCopy
        assertHosted(texts)
    }

    /// Plainpost Sync's own words (PlainpostSyncCopy), including the hosted ones above.
    private static let plainpostSyncCopy: [String] = {
        let date = Date(timeIntervalSince1970: 1_800_000_000)
        var texts = [
            PlainpostSyncCopy.explainer, PlainpostSyncCopy.turnOn, PlainpostSyncCopy.unreachable, PlainpostSyncCopy.setupDidntFinish,
            PlainpostSyncCopy.cantUseYet, PlainpostSyncCopy.couldntConnectAccount, PlainpostSyncCopy.askAdminMessage, PlainpostSyncCopy.gmailStep,
            PlainpostSyncCopy.signInAlertNote, PlainpostSyncCopy.calendarNote, PlainpostSyncCopy.joinSending, PlainpostSyncCopy.joinFailed,
            PlainpostSyncCopy.recoveryBeta, PlainpostSyncCopy.searchDefault, PlainpostSyncCopy.searchOn, PlainpostSyncCopy.searchOff,
            PlainpostSyncCopy.searchLater, PlainpostSyncCopy.settingsTitle, PlainpostSyncCopy.eraseButton, PlainpostSyncCopy.ready,
            PlainpostSyncCopy.paused, PlainpostSyncCopy.renew, PlainpostSyncCopy.updatePayment, PlainpostSyncCopy.dismissBanner, PlainpostSyncCopy.accessLapsed,
            PlainpostSyncCopy.pausedDetail(erasesAt: nil), PlainpostSyncCopy.pausedDetail(erasesAt: date), PlainpostSyncCopy.grace(pausesAt: date),
            PlainpostSyncCopy.accountSuspended, PlainpostSyncCopy.eraseFinishing, PlainpostSyncCopy.eraseDone,
            PlainpostSyncCopy.eraseTitle, PlainpostSyncCopy.eraseMessage, PlainpostSyncCopy.startOverOffer, PlainpostSyncCopy.startOverMessage,
            PlainpostSyncCopy.startOverCancelled, PlainpostSyncCopy.schedulingLimitReached, PlainpostSyncCopy.sendingLimitReached,
            PlainpostSyncCopy.calendarNeedsSync, PlainpostSyncCopy.notOnTitle, PlainpostSyncCopy.checkConnection, PlainpostSyncCopy.cantReach,
            PlainpostSyncCopy.devicesFooter, PlainpostSyncCopy.removeDeviceFooter, PlainpostSyncCopy.addDeviceInstructions,
            PlainpostSyncCopy.joinPromptNewDevice, PlainpostSyncCopy.notificationsFooter, PlainpostSyncCopy.notificationsUnavailable,
            PlainpostSyncCopy.moveExplanation(includesGmail: true), PlainpostSyncCopy.addDeviceJoinInstructions, PlainpostSyncCopy.featureNotAvailable, PlainpostSyncCopy.notConnected,
            PlainpostSyncCopy.erasedDetail(device: "Mac"), PlainpostSyncCopy.devicesDontMatch(device: "Mac"), PlainpostSyncCopy.devicesDontMatchTitle,
            PlainpostSyncCopy.alreadyConnectedElsewhere(device: "Mac"), PlainpostSyncCopy.startOverScheduled(erasesAt: date),
            PlainpostSyncCopy.startOverBanner(erasesAt: date),
            PlainpostSyncCopy.warningEmailTitle, PlainpostSyncCopy.warningEmailExplanation, PlainpostSyncCopy.warningEmailSendCode,
            PlainpostSyncCopy.warningEmailField, PlainpostSyncCopy.warningEmailCodeField, PlainpostSyncCopy.warningEmailVerify,
            PlainpostSyncCopy.warningEmailEnterCode(address: "a@example.test"), PlainpostSyncCopy.warningEmailWrongCode,
            PlainpostSyncCopy.warningEmailExpiredCode, PlainpostSyncCopy.warningEmailInvalid, PlainpostSyncCopy.warningEmailTryLater,
            PlainpostSyncCopy.warningEmailRow(address: "a@example.test"), PlainpostSyncCopy.warningEmailAdd,
            PlainpostSyncCopy.warningEmailUndeliverable(address: "a@example.test"), PlainpostSyncCopy.warningEmailChange,
            PlainpostSyncCopy.warningEmailRemove, PlainpostSyncCopy.warningEmailSendNew,
        ]
        for platform in [PlainpostSyncCopy.Platform.mac, .iPhone] {
            texts += [PlainpostSyncCopy.alreadyOn(platform: platform), PlainpostSyncCopy.joinConnected(platform: platform),
                      PlainpostSyncCopy.joinPasteGuidance(platform: platform), PlainpostSyncCopy.turnOnAgain(platform: platform)]
            texts += PlainpostSyncCopy.joinConfirmation(platform: platform, replacesEnded: true)
        }
        return texts
    }()

    /// Runs `body` with the shared wording set, then puts it back (XCTest runs these one at a time).
    private func withWording(_ wording: NodeWording, _ body: () -> Void) {
        let previous = NodeWordingStore.shared.wording
        NodeWordingStore.shared.wording = wording
        defer { NodeWordingStore.shared.wording = previous }
        body()
    }
}

private final class Flag: @unchecked Sendable {
    var value = false
}

/// These used to sit inside `Flag`, which is no XCTestCase, so they never ran (review O9).
final class OwnServerNotificationsCopyTests: XCTestCase {
    // MARK: Own-server notifications (hosted Sync P3-4)

    func testIPhoneShowsOnOffWithNoPrice() {
        XCTAssertEqual(PlainpostSyncCopy.ownServerNotifications(on: true), "Notifications for your own server are on")
        XCTAssertEqual(PlainpostSyncCopy.ownServerNotifications(on: false), "Notifications for your own server are off")
        for text in [PlainpostSyncCopy.ownServerNotifications(on: true), PlainpostSyncCopy.ownServerNotifications(on: false)] {
            for word in ["$", "€", "price", "buy", "subscri", "add-on", "http", "plainpost.dev", "trial"] {
                XCTAssertFalse(text.lowercased().contains(word), "\(text) says \(word)")
            }
        }
        XCTAssertFalse(PlainpostSyncCopy.ownServerOffersTurnOn(platform: .iPhone, offered: true))
        XCTAssertFalse(PlainpostSyncCopy.ownServerOffersTurnOn(platform: .iPhone, offered: false))
    }

    func testMacOffersTurnOnOnlyWhenOffered() {
        XCTAssertTrue(PlainpostSyncCopy.ownServerOffersTurnOn(platform: .mac, offered: true))
        XCTAssertFalse(PlainpostSyncCopy.ownServerOffersTurnOn(platform: .mac, offered: false))
    }

    /// A link with no push in its signed list reads off on your own server. Plainpost Sync's
    /// own devices keep the row they had: push there follows the tenant, through a pause.
    func testALinkWithNoPushReadsOffOnlyOnYourOwnServer() {
        XCTAssertEqual(NodeAccountCopy.notificationsValue(features: [CentralLinkCapability.push], wording: .selfHost), NodeAccountCopy.notificationsOn)
        XCTAssertEqual(NodeAccountCopy.notificationsValue(features: [], wording: .selfHost), NodeAccountCopy.notificationsOff)
        XCTAssertEqual(NodeAccountCopy.notificationsValue(features: [], wording: .hosted), NodeAccountCopy.notificationsOn)
        XCTAssertEqual(NodeAccountCopy.notificationsOwnServerLine(features: [], wording: .selfHost), "Notifications for your own server are off")
        XCTAssertEqual(NodeAccountCopy.notificationsOwnServerLine(features: [CentralLinkCapability.push], wording: .selfHost), "Notifications for your own server are on")
        XCTAssertNil(NodeAccountCopy.notificationsOwnServerLine(features: [], wording: .hosted))
    }

    /// With no push in its list, an own server's row reads Off and can turn on again. It used
    /// to offer only Turn Off, which leaves no way forward.
    func testOffOnYourOwnServerOffersTurnOn() {
        XCTAssertTrue(NodeAccountCopy.notificationsOffersTurnOn(features: [], wording: .selfHost))
        XCTAssertFalse(NodeAccountCopy.notificationsOffersTurnOn(features: [CentralLinkCapability.push], wording: .selfHost))
        XCTAssertFalse(NodeAccountCopy.notificationsOffersTurnOn(features: [], wording: .hosted))
    }
}
