import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI
@testable import PlainpostUI
import PlainpostCore

/// Batch 5: the Sync Node page of a Node account (§6.5), its entry points, the routing of a
/// v3 Server Setup file, local authentication before every trust change, the Mac's XPC path
/// and the `.nodeAccount` root state.
@MainActor
final class NodeAccountPageTests: XCTestCase {
    private typealias Overview = SyncNodeOverview
    private typealias State = PlainpostNodeAccountState

    private func overview(_ state: State?, isChecking: Bool = false) -> Overview {
        Overview.nodeAccount(.init(state: state, isChecking: isChecking, device: "Mac"))
    }

    private func member(sync: State.Sync? = nil, hasSession: Bool = true) -> State {
        State(membership: .member, hasSession: hasSession, host: "node.example.ts.net", devices: [.init(id: "d1", platform: "macos", label: "Olha's Mac", isThisDevice: true)], sync: sync)
    }

    // MARK: §6.5 rows

    func testNotSetUpOffersSetUpAndJoin() {
        let page = overview(State.none)
        XCTAssertEqual(page.state, .notSetUp)
        XCTAssertEqual(page.title, "Not Set Up")
        XCTAssertEqual(page.actions, [.setUpSyncNode, .joinWithCode])
    }

    func testConnectedShowsTheServer() {
        let page = overview(member(sync: .current))
        XCTAssertEqual(page.state, .connected)
        XCTAssertEqual(page.title, "Connected")
        XCTAssertEqual(page.detail, ["node.example.ts.net"])
        XCTAssertEqual(page.tint, .positive)
        XCTAssertEqual(overview(member(sync: nil)).state, .connected)
    }

    func testUnreachableSaysCheckTailscaleAndRetries() {
        let page = overview(member(sync: .unreachable))
        XCTAssertEqual(page.state, .unreachable)
        XCTAssertEqual(page.title, "Can’t reach your own server")
        XCTAssertTrue(page.detail.contains("Check that Tailscale is on, on this Mac and on your server."))
        XCTAssertEqual(page.actions, [.retry])
        XCTAssertTrue(overview(member(sync: .unreachable), isChecking: true).actionsDisabled)
    }

    func testNotReadyAndFailed() {
        XCTAssertEqual(overview(member(sync: .notReady)).state, .notReady)
        XCTAssertEqual(overview(member(sync: .notReady)).actions, [.retry])
        let failed = overview(member(sync: .failed))
        XCTAssertEqual(failed.state, .failed)
        XCTAssertEqual(failed.tint, .failure)
        let fork = overview(member(sync: .fork))
        XCTAssertEqual(fork.state, .failed)
        XCTAssertEqual(fork.title, "Device history doesn’t match")
        XCTAssertFalse(fork.detail.joined().contains("fork"), "it may only be behind: the copy never says it forked")
    }

    func testJoinAvailableWhenInTheChainWithoutASession() {
        let page = overview(member(hasSession: false))
        XCTAssertEqual(page.state, .joinAvailable)
        XCTAssertEqual(page.title, "This Mac isn’t connected")
        XCTAssertEqual(page.actions, [.connectThisDevice])
    }

    func testRemovedOffersJoinWithACode() {
        let page = overview(State(membership: .removed))
        XCTAssertEqual(page.state, .removed)
        XCTAssertEqual(page.title, "This Mac was removed")
        XCTAssertEqual(page.actions, [.joinWithCode])
    }

    func testRollbackExplainsAndOffersToSendAgain() {
        let page = overview(member(sync: .rollback(resent: 1, waitingForOtherDevices: true)))
        XCTAssertEqual(page.state, .rollbackDetected)
        XCTAssertEqual(page.title, "Your own server was restored")
        XCTAssertEqual(page.detail, [
            "Your own server was restored from an older backup and is missing recent device changes.",
            "This Mac sent back the changes it made.",
            "Open Plainpost on your other devices so they can send theirs.",
        ])
        XCTAssertEqual(page.actions, [.sendAgain])
    }

    func testErasedLoadingUnreadableAndWaiting() {
        let erased = overview(State(membership: .erased))
        XCTAssertEqual(erased.state, .notSetUp)
        XCTAssertEqual(erased.title, "Plainpost Sync erased")
        XCTAssertEqual(erased.actions, [.setUpSyncNode, .joinWithCode])
        XCTAssertEqual(overview(nil).state, .loading)
        XCTAssertEqual(overview(State(membership: .unreadable)).actions, [.tryAgain])
        let waiting = overview(State(joinPending: true))
        XCTAssertEqual(waiting.state, .connecting)
        XCTAssertEqual(waiting.title, "Waiting for approval")
    }

    // MARK: Your server no longer knows this device

    func testAServerThatForgotThisDeviceOffersSetUpAgainAndStopUsing() {
        let page = overview(member(sync: .notKnown))
        XCTAssertEqual(page.state, .notKnown)
        XCTAssertEqual(page.title, "Your server was reset or no longer knows this Mac")
        XCTAssertEqual(page.detail, ["Set it up again with a new Server Setup file, or stop using it on this Mac."])
        XCTAssertEqual(page.actions, [.setUpAgain, .stopUsingServer])
        XCTAssertEqual(page.actions.map(\.title), ["Set Up Again…", "Stop Using This Server…"])
        // Plainpost Sync keeps its own page and words.
        let hosted = Overview.nodeAccount(.init(state: member(sync: .notKnown), device: "Mac", wording: .hosted))
        XCTAssertEqual(hosted.state, .notReady)
        XCTAssertFalse(hosted.actions.contains(.stopUsingServer))
    }

    /// Nothing that needs the server is offered: no devices to add or remove.
    func testAForgottenDeviceCantChangeDevices() async throws {
        let (model, runner, _) = try await makeModel(fallback: member(sync: .notKnown))
        XCTAssertTrue(model.serverForgotThisDevice(.selfHost))
        XCTAssertFalse(model.serverForgotThisDevice(.hosted))
        XCTAssertFalse(model.canChangeDevices)
        await model.startAddDevice()
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state])
        let (connected, _, _) = try await makeModel(fallback: member(sync: .current))
        XCTAssertFalse(connected.serverForgotThisDevice(.selfHost))
    }

    /// Stop Using goes to this device's runner alone, with no local authentication, and the page
    /// returns to its entry points: the device is Direct, as before any setup.
    func testStoppingUseReturnsThePageToItsEntryPoints() async throws {
        var changed = 0
        let log = NodeAccountEventLog()
        let (model, runner, _) = try await makeModel(
            log: log, fallback: member(sync: .notKnown),
            replies: [.stopUsing: [PlainpostNodeTrustReply(state: .none)]],
            membershipChanged: { changed += 1 }
        )
        XCTAssertTrue(model.offersStopUsing(.selfHost))
        XCTAssertFalse(model.offersStopUsing(.hosted))
        let changedBefore = changed
        model.presentStopUsing()
        XCTAssertTrue(model.isStopUsingConfirmationPresented)
        await model.stopUsingServer()
        XCTAssertFalse(model.isStopUsingConfirmationPresented)
        XCTAssertEqual(model.stopUsingActivity, .idle)
        XCTAssertEqual(model.state, PlainpostNodeAccountState.none)
        XCTAssertFalse(model.ownsPage)
        XCTAssertFalse(model.isNodeAccount)
        XCTAssertEqual(changed, changedBefore + 1, "the host goes back to Direct mail")
        XCTAssertEqual(overview(model.state).actions, [.setUpSyncNode, .joinWithCode])
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state, .stopUsing])
        XCTAssertFalse(log.events.contains { $0.hasPrefix("auth:") })
    }

    func testAStopThatFailsSaysSo() async throws {
        let (model, _, _) = try await makeModel(replies: [.stopUsing: [PlainpostNodeTrustReply(state: member(), failure: .busy)]])
        await model.stopUsingServer()
        XCTAssertEqual(model.stopUsingActivity, .failed(NodeAccountCopy.message(for: .busy)))
        XCTAssertTrue(model.ownsPage)
    }

    /// Erase's confirmation starts empty each time it opens.
    func testEraseConfirmationOpensEmpty() async throws {
        let (model, _, _) = try await makeModel()
        model.eraseConfirmationText = "ERASE"
        model.presentErase()
        XCTAssertTrue(model.isEraseConfirmationPresented)
        XCTAssertEqual(model.eraseConfirmationText, "")
    }

    func testStopUsingCopy() {
        XCTAssertEqual(NodeAccountCopy.stopUsingTitle, "Stop Using This Server?")
        XCTAssertEqual(NodeAccountCopy.stopUsingMessage(device: "iPhone"), "Your server and its data stay as they are, and this iPhone can join again later.")
        XCTAssertEqual(NodeAccountCopy.stopUsingMessage(device: "Mac"), "Your server and its data stay as they are, and this Mac can join again later.")
        XCTAssertTrue(NodeAccountCopy.eraseMessage.contains("Type ERASE SYNC NODE to confirm."))
    }

    /// No copy names internal terms.
    func testCopyHasNoJargon() {
        let states: [State?] = [nil, State.none, State(membership: .removed), State(membership: .erased), State(membership: .unreadable), member(hasSession: false)]
            + [State.Sync.current, .unreachable, .notReady, .failed, .fork, .rollback(resent: 2, waitingForOtherDevices: true), .notKnown].map { member(sync: $0) }
        var texts = states.flatMap { [overview($0).title] + overview($0).detail + overview($0).actions.map(\.title) }
        texts += [PlainpostNodeTrustFailure.notAuthenticated, .expired, .invalidCode, .refused, .alreadyMember, .notAdmitted, .unreachable, .unavailable, .untrusted, .notMember, .cannotRemoveThisDevice, .cannotRemoveNode, .wrongServerSetup, .setUpRefused, .confirmationMismatch, .eraseNeedsOperator, .noDeviceIdentity, .busy, .invalidName].flatMap { [NodeAccountCopy.message(for: $0), NodeAccountCopy.joinMessage(for: $0)] }
        texts += NodeAccountCopy.joinConfirmation(host: "node.example.ts.net", replacesEnded: true)
        texts += [NodeAccountCopy.stopUsingTitle, NodeAccountCopy.stopUsingButton, NodeAccountCopy.stopUsingMessage(device: "Mac"), NodeAccountCopy.stopUsingFooter(device: "Mac"), NodeAccountCopy.eraseTitle]
        for text in texts {
            for word in ["genesis", "offer", "chain", "epoch", "Central", "membership", "commit", "enrollment"] {
                XCTAssertFalse(text.localizedCaseInsensitiveContains(word), "\(word) in “\(text)”")
            }
        }
        // The typed phrase aside, no “Node” either.
        for text in texts {
            XCTAssertFalse(text.replacingOccurrences(of: NodeAccountCopy.eraseConfirmation, with: "").contains("Node"), text)
        }
    }

    // MARK: Copy

    func testJoinPromptCopy() {
        XCTAssertEqual(NodeAccountCopy.joinPrompt(label: "Olha's MacBook Pro", platform: "macos"), "Olha's MacBook Pro (Mac) wants to join your own server")
        XCTAssertEqual(NodeAccountCopy.joinPrompt(label: "Olha's iPhone", platform: "ios"), "Olha's iPhone (iPhone or iPad) wants to join your own server")
        XCTAssertEqual(NodeAccountCopy.joinPromptDetail(existingMember: false), "Approve only if you’re adding this device yourself. It will get your server’s mail.")
        XCTAssertEqual(NodeAccountCopy.joinPromptDetail(existingMember: true), "It’s already one of your devices. Approve to connect it again.")
        XCTAssertEqual(NodeAccountCopy.expiresIn(9 * 60 + 41.2), "Expires in 9:42")
    }

    func testAJoinThatCantReachTheNodeAsksAboutTailscale() {
        XCTAssertTrue(NodeAccountCopy.joinMessage(for: .unreachable).contains("Is Tailscale on?"))
    }

    // MARK: Which page

    /// Membership absent: the page offers the entry points.
    func testOnlyANodeAccountOwnsThePage() {
        XCTAssertFalse(NodeAccountPageModel.ownsPage(nil))
        XCTAssertFalse(NodeAccountPageModel.ownsPage(State.none))
        XCTAssertTrue(NodeAccountPageModel.ownsPage(member()))
        XCTAssertTrue(NodeAccountPageModel.ownsPage(State(membership: .removed)))
        XCTAssertTrue(NodeAccountPageModel.ownsPage(State(joinPending: true)))
        XCTAssertTrue(NodeAccountPageModel.ownsPage(State(setUpPending: true)))
    }

    /// A file that replaces a lost Node doesn't set up a new account here.
    func testAReplacementFileIsNotSetUp() async throws {
        let (model, runner, _) = try await makeModel()
        await model.setUp(profile: try v3Profile(purpose: .replace), noOperatorAdmission: false)
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state])
        XCTAssertEqual(model.setUp, .failed(NodeAccountCopy.message(for: .wrongServerSetup)))
    }

    /// On your own server the person answers whether the setup tool may add devices, and that goes in the chain.
    func testAnOwnServerSetUpCarriesThePersonsAnswer() async throws {
        let (model, runner, _) = try await makeModel()
        model.serverAdditionsChoice = try v3Profile(purpose: .genesis)
        model.answerServerAdditions(allow: false)
        XCTAssertNil(model.serverAdditionsChoice)
        for _ in 0 ..< 200 where await runner.commands.count < 2 { try await Task.sleep(for: .milliseconds(10)) }
        let commands = await runner.commands
        XCTAssertTrue(commands.contains { if case .setUp(_, _, true) = $0 { true } else { false } }, "\(commands)")
    }

    // MARK: Local authentication (the app path: asked before anything is sent)

    func testApproveNeedsLocalAuthenticationBeforeItIsSent() async throws {
        let request = PlainpostNodeTrustReply.JoinRequest(deviceID: "d2", platform: "ios", label: "Olha's iPhone", existingMember: false)
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?x", expiresAt: Date().addingTimeInterval(600))
        for allowed in [false, true] {
            let log = NodeAccountEventLog()
            let (model, runner, _) = try await makeModel(authenticator: Authenticator(allows: allowed, log: log), log: log, replies: [
                .createCode: [PlainpostNodeTrustReply(state: member(), outcome: .code(code))],
                .waitForJoinRequest: [PlainpostNodeTrustReply(state: member(), outcome: .joinRequest(request))],
                .approveJoin(authenticated: true): [PlainpostNodeTrustReply(state: member(), outcome: .approved(request))],
            ])
            await model.startAddDevice()
            try await waitUntil { if case .requested = model.addDevice { true } else { false } }
            await model.approveJoin()
            let commands = await runner.commands
            let events = log.events
            XCTAssertTrue(events.contains("auth:Add Olha's iPhone to your own server"))
            if allowed {
                XCTAssertEqual(model.addDevice, .approved(request))
                let auth = try XCTUnwrap(events.firstIndex(of: "auth:Add Olha's iPhone to your own server"))
                let sent = try XCTUnwrap(events.firstIndex(of: "send:approveJoin(authenticated: true)"))
                XCTAssertLessThan(auth, sent, "authentication comes before the command")
            } else {
                XCTAssertFalse(commands.contains { if case .approveJoin = $0 { true } else { false } }, "nothing is sent without local authentication")
                XCTAssertEqual(model.addDevice, .requested(code, request))
            }
        }
    }

    func testRemoveNeedsLocalAuthenticationBeforeItIsSent() async throws {
        let other = State.Device(id: "d2", platform: "ios", label: "Olha's iPhone", isThisDevice: false)
        for allowed in [false, true] {
            let log = NodeAccountEventLog()
            let (model, runner, _) = try await makeModel(authenticator: Authenticator(allows: allowed, log: log), log: log)
            await model.remove(other)
            let commands = await runner.commands
            XCTAssertTrue(log.events.contains("auth:Remove Olha's iPhone from your own server"))
            XCTAssertEqual(commands.contains { if case .removeDevice = $0 { true } else { false } }, allowed)
            if allowed {
                XCTAssertLessThan(try XCTUnwrap(log.events.firstIndex(of: "auth:Remove Olha's iPhone from your own server")), try XCTUnwrap(log.events.firstIndex(of: "send:removeDevice(authenticated: true)")))
            }
        }
        // This device is never offered for removal.
        let (model, runner, _) = try await makeModel()
        await model.remove(.init(id: "d1", platform: "macos", label: nil, isThisDevice: true))
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state])
    }

    func testEraseNeedsTheTypedConfirmationAndLocalAuthenticationBeforeItIsSent() async throws {
        let (typo, typoRunner, _) = try await makeModel()
        await typo.erase(confirmation: "erase")
        let typoCommands = await typoRunner.commands
        XCTAssertEqual(typoCommands, [.state])
        for allowed in [false, true] {
            let log = NodeAccountEventLog()
            let (model, runner, _) = try await makeModel(authenticator: Authenticator(allows: allowed, log: log), log: log)
            await model.erase(confirmation: "ERASE SYNC NODE")
            let commands = await runner.commands
            XCTAssertTrue(log.events.contains("auth:Erase your own server"))
            XCTAssertEqual(commands.contains { if case .erase = $0 { true } else { false } }, allowed)
            if allowed {
                XCTAssertLessThan(try XCTUnwrap(log.events.firstIndex(of: "auth:Erase your own server")), try XCTUnwrap(log.events.firstIndex(of: "send:erase(authenticated: true)")))
            }
        }
    }

    // MARK: Device changes while the Node's list differs (M2)

    func testDevicesCantChangeWhileForkedOrWaitingForOthers() async throws {
        for sync: State.Sync in [.fork, .rollback(resent: 0, waitingForOtherDevices: true)] {
            let (model, runner, _) = try await makeModel(fallback: member(sync: sync))
            XCTAssertFalse(model.canChangeDevices)
            await model.startAddDevice()
            await model.remove(.init(id: "d2", platform: "ios", label: nil, isThisDevice: false))
            let commands = await runner.commands
            XCTAssertEqual(commands, [.state], "\(sync)")
            XCTAssertEqual(model.addDevice, .idle)
        }
        let (current, _, _) = try await makeModel(fallback: member(sync: .current))
        XCTAssertTrue(current.canChangeDevices)
    }

    // MARK: People and roles (trust v2)

    /// A member removes only their own person's devices, changes no roles and can't erase (the page says why); an
    /// admin does all three. One shared model: both apps.
    func testAMembersPageOffersOnlyWhatAMemberMayDo() async throws {
        let mine = State.Device(id: "d2", platform: "ios", label: "My iPad", isThisDevice: false, role: "member", isSamePerson: true)
        let theirs = State.Device(id: "d3", platform: "android", label: "Admin's Pixel", isThisDevice: false, role: "admin", isSamePerson: false)
        var asMember = member(sync: .current)
        asMember.role = "member"
        asMember.devices = [.init(id: "d1", platform: "macos", label: nil, isThisDevice: true, role: "member", isSamePerson: true), mine, theirs]
        let (model, runner, _) = try await makeModel(fallback: asMember)
        XCTAssertTrue(model.showsRoles)
        XCTAssertTrue(model.canRemove(mine))
        XCTAssertFalse(model.canRemove(theirs))
        XCTAssertFalse(model.canChangeRole(of: theirs))
        XCTAssertFalse(model.canErase)
        XCTAssertFalse(model.hasAdminActions, "export and backup are admin only too")
        await model.remove(theirs)
        await model.changeRole(of: theirs, to: "member")
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state], "nothing a member may not do is sent")
        XCTAssertEqual(TrustedDevicePresentation.name(.init(id: "d4", platform: "android", label: nil, isThisDevice: false)), "Other device")
        XCTAssertEqual(TrustedDevicePresentation.role(theirs, showsRoles: true), "Admin")

        var asAdmin = asMember
        asAdmin.role = "admin"
        let (admin, adminRunner, _) = try await makeModel(fallback: asAdmin)
        XCTAssertTrue(admin.canRemove(theirs))
        XCTAssertTrue(admin.canChangeRole(of: theirs))
        XCTAssertFalse(admin.canChangeRole(of: mine), "a role belongs to a person: not one's own from a device row")
        XCTAssertTrue(admin.canErase)
        XCTAssertTrue(admin.hasAdminActions)
        await admin.changeRole(of: theirs, to: "member")
        let sent = await adminRunner.commands
        XCTAssertTrue(sent.contains(.changeRole(deviceID: "d3", role: "member", authenticated: true)))
    }

    func testAdminNoticesSayWhoAddedWhat() {
        let added = State.Notice(kind: .addedByMember, deviceLabel: "Member's Mac", platform: "macos", byLabel: "Member's iPhone", deviceID: "d9")
        XCTAssertEqual(NodeAccountCopy.notice(added), "Member's Mac was added by Member's iPhone. If you don’t recognise it, remove it.")
        let role = State.Notice(kind: .roleChanged, deviceLabel: nil, platform: nil, byLabel: "Admin's Mac", role: "admin")
        XCTAssertEqual(NodeAccountCopy.notice(role), "Admin's Mac changed a person’s role to admin.")
        XCTAssertEqual(NodeAccountCopy.message(for: .notAdmin), "Only an admin can do this. Ask an admin to do it.")
    }

    // MARK: Add a Device (S1, M6)

    /// Cancel, then a new code: the Cancel reaches the runner first, so it can't cancel the
    /// new code.
    func testCancelReachesTheRunnerBeforeTheNextCode() async throws {
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?x", expiresAt: Date().addingTimeInterval(600))
        let (model, runner, _) = try await makeModel(replies: [.createCode: [PlainpostNodeTrustReply(state: member(), outcome: .code(code))]], cancelDelay: .milliseconds(50))
        await model.startAddDevice()
        model.cancelAddDevice()
        await model.startAddDevice()
        let commands = await runner.commands.filter { $0 == .createCode || $0 == .cancelCode }
        XCTAssertEqual(Array(commands.prefix(3)), [.createCode, .cancelCode, .createCode])
        model.cancelAddDevice()
    }

    /// Cancel while the code is still being made (the sheet's Cancel on "Making a code…", or
    /// onboarding's page going away): the code that arrives afterwards is withdrawn at once and
    /// nothing waits on it.
    func testCancelWhileMakingTheCodeWithdrawsItWhenItArrives() async throws {
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?x", expiresAt: Date().addingTimeInterval(600))
        let (model, runner, _) = try await makeModel(
            replies: [.createCode: [PlainpostNodeTrustReply(state: member(), outcome: .code(code))]], createDelay: .milliseconds(80)
        )
        let start = Task { await model.startAddDevice() }
        try await waitUntil { model.addDevice == .creating }
        model.cancelAddDevice()
        XCTAssertEqual(model.addDevice, .idle)
        await start.value
        XCTAssertEqual(model.addDevice, .idle, "the late code never shows")
        try await Task.sleep(for: .milliseconds(30))
        let commands = await runner.commands
        XCTAssertEqual(commands.filter { $0 == .createCode || $0 == .cancelCode }, [.createCode, .cancelCode])
        XCTAssertFalse(commands.contains(.waitForJoinRequest), "nothing polls for a request")
    }

    /// The withdrawal can't name a code, so a late code from a cancelled start isn't withdrawn
    /// while a newer start is making its own: the newer code would be the one cancelled.
    func testALateCodeIsNotWithdrawnWhileANewerStartIsMakingOne() async throws {
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?x", expiresAt: Date().addingTimeInterval(600))
        let (model, runner, _) = try await makeModel(
            replies: [.createCode: [PlainpostNodeTrustReply(state: member(), outcome: .code(code))]], createDelay: .milliseconds(80)
        )
        let first = Task { await model.startAddDevice() }
        try await waitUntil { model.addDevice == .creating }
        model.cancelAddDevice()
        let second = Task { await model.startAddDevice() }
        try await waitUntil { model.addDevice == .creating }
        await first.value
        await second.value
        try await Task.sleep(for: .milliseconds(30))
        let commands = await runner.commands
        XCTAssertEqual(commands.filter { $0 == .createCode || $0 == .cancelCode }, [.createCode, .createCode])
        XCTAssertEqual(model.addDevice, .showing(code), "the newer start's code shows")
        model.cancelAddDevice()
    }

    /// A start cancelled before it ran makes no code at all.
    func testAStartCancelledBeforeItRunsMakesNoCode() async throws {
        let (model, runner, _) = try await makeModel()
        let start = Task { await model.startAddDevice() }
        start.cancel()
        model.cancelAddDevice()
        await start.value
        XCTAssertEqual(model.addDevice, .idle)
        let commands = await runner.commands
        XCTAssertFalse(commands.contains(.createCode))
    }

    /// A Node that answers "waiting" at once never makes the page ask in a tight loop.
    func testWaitingForARequestNeverSpins() async throws {
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?x", expiresAt: Date().addingTimeInterval(600))
        let (model, runner, _) = try await makeModel(replies: [.createCode: [PlainpostNodeTrustReply(state: member(), outcome: .code(code))]], pollInterval: .milliseconds(50))
        await model.startAddDevice()
        try await Task.sleep(for: .milliseconds(300))
        model.cancelAddDevice()
        let waits = await runner.commands.filter { $0 == .waitForJoinRequest }.count
        XCTAssertGreaterThan(waits, 1)
        XCTAssertLessThan(waits, 12, "one wait per poll interval at most")
    }

    // MARK: Join flow

    func testAJoinWaitsThenConnects() async throws {
        var changes = 0
        let (model, runner, _) = try await makeModel(fallback: State.none, replies: [
            .join(code: "plainpost-join:v1?x", label: "Olha's Mac"): [PlainpostNodeTrustReply(state: State(joinPending: true), outcome: .joinRequested)],
            .pollJoin: [PlainpostNodeTrustReply(state: member(), outcome: .joined)],
        ], membershipChanged: { changes += 1 })
        var hostChanges = 0
        model.onMembershipChanged = { hostChanges += 1 }
        await model.join(code: " plainpost-join:v1?x\n")
        try await waitUntil { model.join == .joined }
        let commands = await runner.commands
        XCTAssertEqual(Array(commands.prefix(3)), [.state, .join(code: "plainpost-join:v1?x", label: "Olha's Mac"), .pollJoin])
        XCTAssertEqual(changes, 1)
        XCTAssertEqual(hostChanges, 1, "the host re-reads the account after a join")
        XCTAssertTrue(model.isNodeAccount)
    }

    /// M3: a Node away for a moment while the code is good doesn't end the join.
    func testAJoinKeepsCheckingThroughAShortOutage() async throws {
        let (model, _, _) = try await makeModel(fallback: State.none, replies: [
            .join(code: "plainpost-join:v1?x", label: "Olha's Mac"): [PlainpostNodeTrustReply(state: State(joinPending: true), outcome: .joinRequested)],
            .pollJoin: [
                PlainpostNodeTrustReply(state: State(joinPending: true), failure: .unreachable),
                PlainpostNodeTrustReply(state: State(joinPending: true), failure: .unavailable),
                PlainpostNodeTrustReply(state: member(), outcome: .joined),
            ],
        ])
        await model.join(code: "plainpost-join:v1?x")
        try await waitUntil { model.join == .joined }
    }

    func testAPastedTextThatIsntACodeIsRefusedBeforeAnythingIsSent() async throws {
        let (model, runner, _) = try await makeModel()
        await model.join(code: "https://example.com")
        let commands = await runner.commands
        XCTAssertEqual(commands, [.state])
        XCTAssertEqual(model.join, .failed(NodeAccountCopy.message(for: .invalidCode)))
        XCTAssertFalse(model.openJoinLink(URL(string: "https://example.com")!))
    }

    // MARK: Join links (B1)

    /// A link starts a join on every device; it only asks first.
    func testAJoinLinkAsksFirst() async throws {
        let (open, openRunner, _) = try await makeModel(fallback: State.none)
        XCTAssertTrue(open.openJoinLink(URL(string: "plainpost-join:v1?x")!))
        XCTAssertEqual(open.join, .confirming("plainpost-join:v1?x"))
        let sent = await openRunner.commands
        XCTAssertEqual(sent, [.state], "opening a link only asks")
        // A removed device joins again.
        let (removed, _, _) = try await makeModel(fallback: State(membership: .removed))
        removed.openJoinLink(URL(string: "plainpost-join:v1?x")!)
        XCTAssertEqual(removed.join, .confirming("plainpost-join:v1?x"))
    }

    func testTheConfirmationNamesTheNodeAndWhatIsReplaced() throws {
        let code = try NodeJoinCode(
            origin: NodeEndpointURL("https://node.example.ts.net:8443"), nodeID: AccountDeviceID("0f0f0f0f-0000-4000-8000-00000000000a"),
            nodeSigningKeyDigest: Data(repeating: 1, count: 32), accountID: PlainpostAccountID("0f0f0f0f-0000-4000-8000-00000000000b"),
            offerID: NodeJoinOfferID("0f0f0f0f-0000-4000-8000-00000000000c"), secret: Data(repeating: 3, count: 32), expiresAt: Date().addingTimeInterval(600)
        )
        XCTAssertEqual(NodeAccountPageModel.host(ofCode: code.url), "node.example.ts.net")
        let lines = NodeAccountCopy.joinConfirmation(host: "node.example.ts.net", replacesEnded: true)
        XCTAssertEqual(lines.first, "Join your server at node.example.ts.net?")
        XCTAssertTrue(lines.contains { $0.contains("stops using the server it was removed from") })
        XCTAssertEqual(NodeAccountCopy.joinConfirmation(host: nil, replacesEnded: false).count, 2)
    }

    /// One presenter shows a link's sheet: the newest that registered.
    func testOneWindowPresentsALink() async throws {
        let (model, _, _) = try await makeModel(fallback: State.none)
        let root = UUID(), settings = UUID()
        model.registerLinkPresenter(root)
        model.registerLinkPresenter(settings)
        XCTAssertEqual(model.linkPresenters.last, settings)
        model.unregisterLinkPresenter(settings)
        XCTAssertEqual(model.linkPresenters, [root])
        // The page's own Join sheet, when up, shows a link instead of a second sheet.
        model.presentJoin()
        model.openJoinLink(URL(string: "plainpost-join:v1?x")!)
        XCTAssertFalse(model.isLinkJoinPresented)
        XCTAssertEqual(model.join, .confirming("plainpost-join:v1?x"))
    }

    // MARK: No trust IPC without a Node account (S3, M5)

    func testWithoutANodeAccountInTheKeychainNothingIsAsked() async throws {
        let (model, runner, _) = try await makeModel(hint: false)
        await model.load()
        await model.checkNow()
        let commands = await runner.commands
        XCTAssertEqual(commands, [])
        XCTAssertEqual(model.state, PlainpostNodeAccountState.none)
        XCTAssertFalse(model.ownsPage)
    }

    func testAnUnreadableConfirmedMembershipShowsAndIsReadAgain() async throws {
        let (model, runner, _) = try await makeModel(fallback: State(membership: .unreadable), hint: true)
        XCTAssertTrue(model.ownsPage)
        XCTAssertEqual(model.state?.membership, .unreadable)
        _ = runner
    }

    // MARK: Mac path

    /// The Mac app's page talks to PlainpostService over XPC, sends nothing at all while its
    /// Keychain has no Node account, and creates the identity in the app
    /// before a join.
    func testTheMacPageUsesTheServiceOnlyForANodeAccountAndCreatesTheIdentityInTheApp() async throws {
        #if os(macOS)
        let client = RecordingServiceClient()
        let secrets = InMemoryAccountSecretStore()
        let credentials = AccountCredentialStore(secretStore: secrets, service: "test.node-account-page")
        let model = DeviceAccountModel.macNodeAccountPage(
            serviceClient: client, credentials: credentials, authenticator: Authenticator(allows: true),
            profileStore: SyncNodeBootstrapProfileStore(secretStore: secrets, accessGroup: nil)
        )
        XCTAssertTrue((model.dependencies.performer as? NodeAccountScopedPerformer)?.base is ServiceNodeTrustPerformer)
        await model.load()
        XCTAssertEqual(client.commands, [], "no Node account in the Keychain: no trust XPC")
        XCTAssertNil(try credentials.loadExistingDeviceIdentity())
        await model.join(code: "plainpost-join:v1?x")
        XCTAssertNotNil(try credentials.loadExistingDeviceIdentity(), "the app made the identity before asking the service")
        XCTAssertTrue(client.commands.contains { if case .join = $0 { true } else { false } })
        #endif
    }

    // MARK: Device account

    func testTheDeviceAccountFollowsTheNodeAccount() async throws {
        let (none, _, _) = try await makeModel(fallback: State.none)
        XCTAssertFalse(DeviceAccountModel(nodeAccountPage: none).isNodeAccount)
        let (joined, runner, _) = try await makeModel(fallback: State.none)
        let account = DeviceAccountModel(nodeAccountPage: joined)
        await runner.setFallback(member())
        await joined.refresh()
        XCTAssertTrue(account.isNodeAccount)
    }

    // MARK: Fixtures

    // MARK: Several memberships (TF-11)

    /// One membership shows no list (the page keeps showing one until team features ship); two list both, the
    /// page's own marked, and one address in two memberships warns.
    func testTheMembershipListShowsOnlyWithTwoAndWarnsAboutAnAddressInTwo() async throws {
        let one = State.MembershipSummary(id: "a", nodeID: "n1", host: "node.example.ts.net", label: "Olha's Mac", audience: "personal", role: "admin", ended: false, isActive: true, addresses: ["me@example.com"])
        var single = member()
        single.memberships = [one]
        let (alone, _, _) = try await makeModel(fallback: single)
        XCTAssertEqual(alone.membershipRows, [])
        XCTAssertNil(alone.sharedAddressWarning)

        var both = member()
        both.memberships = [
            one,
            .init(id: "b", nodeID: "n2", host: nil, label: "Olha's Mac", audience: "team", role: "member", ended: false, isActive: false, addresses: ["me@example.com", "support@example.com"]),
        ]
        both.sharedAddresses = ["me@example.com"]
        let (model, _, _) = try await makeModel(fallback: both)
        XCTAssertEqual(model.membershipRows.map(\.title), ["node.example.ts.net", "Server not connected here"])
        XCTAssertEqual(model.membershipRows.first?.detail, "Personal · Admin · On This Page · me@example.com")
        XCTAssertEqual(model.membershipRows.last?.detail, "Team · Member · me@example.com · support@example.com")
        XCTAssertEqual(model.membershipRows.map(\.isShown), [true, false])
        XCTAssertEqual(model.sharedAddressWarning, "me@example.com is in more than one membership. Each server syncs it on its own, so its mail can show twice and rules can run twice. Remove it from all but one.")
    }

    /// #76: each membership syncs through its own Node client, so each live row says its Node's status; an ended
    /// one says only that it ended.
    func testEachMembershipRowSaysItsNodesStatus() async throws {
        var both = member()
        both.memberships = [
            .init(id: "a", nodeID: "n1", host: "node.example.ts.net", label: "Mac", audience: "personal", role: "admin", ended: false,
                  isActive: true, addresses: ["me@example.com"], status: "connected"),
            .init(id: "b", nodeID: "n2", host: "team.example.ts.net", label: "Mac", audience: "team", role: "member", ended: false,
                  isActive: false, addresses: [], status: "reconnectRequired"),
            .init(id: "c", nodeID: "n3", host: nil, label: "Mac", audience: nil, role: nil, ended: true, isActive: false,
                  addresses: [], status: "connected"),
        ]
        let (model, _, _) = try await makeModel(fallback: both)
        XCTAssertEqual(model.membershipRows.map(\.detail), [
            "Personal · Admin · On This Page · Connected · me@example.com",
            "Team · Member · Needs reconnecting",
            "Ended",
        ])
    }

    /// #76: choosing a membership on the list shows it, and every command from then on names it (the sub-models'
    /// through the same performer); a move goes to it too. A membership that goes shows the active one again.
    func testChoosingAMembershipScopesThePagesCommandsAndTheMove() async throws {
        var both = member()
        both.memberships = [
            .init(id: "a", nodeID: "n1", host: "node.example.ts.net", label: "Olha's Mac", audience: "personal", role: "admin", ended: false, isActive: true, addresses: []),
            .init(id: "b", nodeID: "n2", host: "team.example.ts.net", label: "Olha's Mac", audience: "team", role: "member", ended: false, isActive: false, addresses: []),
        ]
        let (model, runner, _) = try await makeModel(fallback: both)
        let moves = SyncNodeAccountMoveModel { _ in .moved }
        let sync = PlainpostSyncModel(page: model, dependencies: .init(
            central: { nil }, centralOrigin: { nil },
            appleSignIn: { _ in throw HostedCentralError.untrusted }, linkVerify: { _ in throw HostedCentralError.untrusted },
            localNodeID: { nil }, hostedNodeState: { nil }, platform: .macos, turnOnOffered: false,
            sleep: { _ in throw CancellationError() }, moves: moves
        ))
        _ = sync
        XCTAssertNil(moves.targetMembershipID)

        final class Shown { var nodes: [String?] = [] }
        let shown = Shown()
        model.onShownNodeChanged = { shown.nodes.append($0) }
        await model.showMembership("b")
        XCTAssertEqual(model.selectedMembershipID, "b")
        XCTAssertEqual(moves.targetMembershipID, "b", "a move goes to the membership the page shows")
        XCTAssertEqual(model.shownNodeID, "n2")
        XCTAssertEqual(shown.nodes, ["n2"], "the page's Node reads follow the membership it shows")
        let scoped = await runner.commands.dropFirst()
        XCTAssertFalse(scoped.isEmpty)
        XCTAssertTrue(scoped.allSatisfy { if case .forMembership("b", _) = $0 { true } else { false } }, "\(scoped)")
        _ = try await model.dependencies.performer.performNodeTrustCommand(.notificationsState)
        let last = await runner.commands.last
        XCTAssertEqual(last, .forMembership(accountID: "b", command: .notificationsState))

        // The chosen membership went: the active one shows again, and a move goes to it.
        var gone = member()
        gone.memberships = [both.memberships[0]]
        await runner.setFallback(gone)
        await model.refresh()
        XCTAssertNil(model.selectedMembershipID)
        XCTAssertNil(moves.targetMembershipID)
        XCTAssertNil(model.shownNodeID)
        XCTAssertEqual(shown.nodes, ["n2", nil])
        await model.refresh()
        let unscoped = await runner.commands.last
        XCTAssertEqual(unscoped, .state)
    }

    private func v3Profile(purpose: SyncNodeBootstrapProfile.Purpose = .genesis) throws -> SyncNodeBootstrapProfile {
        try SyncNodeBootstrapProfile(
            canonicalOrigin: NodeEndpointURL("https://node.example.ts.net:8443"),
            nodeDeviceID: AccountDeviceID("0f0f0f0f-0000-4000-8000-00000000000a"),
            signingKeyDigest: Data(repeating: 7, count: 32), capabilityID: Data((1 ... 16).map { UInt8($0) }),
            capability: Data(repeating: 9, count: 32), purpose: purpose
        )
    }

    /// A page over a scripted runner, loaded once (`.state`).
    private func makeModel(
        authenticator: Authenticator? = nil,
        log: NodeAccountEventLog = NodeAccountEventLog(),
        fallback: PlainpostNodeAccountState? = nil,
        replies: [PlainpostNodeTrustCommand: [PlainpostNodeTrustReply]] = [:],
        membershipChanged: @escaping @MainActor () -> Void = {},
        hint: Bool = true,
        pollInterval: Duration = .milliseconds(5),
        cancelDelay: Duration = .zero,
        createDelay: Duration = .zero
    ) async throws -> (NodeAccountPageModel, Runner, SyncNodeBootstrapProfileStore) {
        let runner = Runner(replies: replies, fallback: fallback ?? member(), log: log, cancelDelay: cancelDelay, createDelay: createDelay)
        let profiles = SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)
        let model = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: authenticator ?? Authenticator(allows: true, log: log), deviceLabel: "Olha's Mac", profileStore: profiles,
            membershipChanged: membershipChanged, pollInterval: pollInterval, localMembershipHint: { hint }
        ))
        if hint { await model.refresh() }
        return (model, runner, profiles)
    }

    private func waitUntil(_ condition: @MainActor () -> Bool) async throws {
        for _ in 0 ..< 600 where !condition() { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertTrue(condition())
    }
}

private final class NodeAccountEventLog: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [String] = []
    func record(_ event: String) { lock.withLock { stored.append(event) } }
    var events: [String] { lock.withLock { stored } }
}

private actor Runner: PlainpostNodeTrustPerforming {
    private(set) var commands: [PlainpostNodeTrustCommand] = []
    private var replies: [PlainpostNodeTrustCommand: [PlainpostNodeTrustReply]]
    private var fallback: PlainpostNodeAccountState
    private let log: NodeAccountEventLog
    private let cancelDelay: Duration
    private let createDelay: Duration

    init(
        replies: [PlainpostNodeTrustCommand: [PlainpostNodeTrustReply]], fallback: PlainpostNodeAccountState,
        log: NodeAccountEventLog, cancelDelay: Duration, createDelay: Duration = .zero
    ) {
        self.replies = replies
        self.fallback = fallback
        self.log = log
        self.cancelDelay = cancelDelay
        self.createDelay = createDelay
    }

    func setFallback(_ state: PlainpostNodeAccountState) { fallback = state }

    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        if command == .cancelCode, cancelDelay > .zero { try? await Task.sleep(for: cancelDelay) }
        if command == .createCode, createDelay > .zero {
            // Recorded as sent at once; the Node answers later.
            commands.append(command)
            log.record("send:\(command)")
            try? await Task.sleep(for: createDelay)
            return replies[command]?.first ?? PlainpostNodeTrustReply(state: fallback, outcome: .none)
        }
        commands.append(command)
        log.record("send:\(command)")
        if var queue = replies[command], !queue.isEmpty {
            // The last scripted answer repeats.
            let reply = queue.count > 1 ? queue.removeFirst() : queue[0]
            replies[command] = queue
            return reply
        }
        return PlainpostNodeTrustReply(state: fallback, outcome: command == .waitForJoinRequest ? .waitingForRequest : .none)
    }
}

private actor Authenticator: LocalApprovalAuthenticating {
    private let allows: Bool
    private let log: NodeAccountEventLog

    init(allows: Bool, log: NodeAccountEventLog = NodeAccountEventLog()) {
        self.allows = allows
        self.log = log
    }

    func authenticate(reason: String) async throws {
        log.record("auth:\(reason)")
        if !allows { throw LocalApprovalAuthenticationError.denied }
    }
}

private final class RecordingServiceClient: PlainpostServiceClientProtocol, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [PlainpostNodeTrustCommand] = []
    var commands: [PlainpostNodeTrustCommand] { lock.withLock { recorded } }

    func status() async throws -> PlainpostVaultStatus { throw PlainpostServiceClientError.operationFailed }
    func unlock(reason: String) async throws {}
    func lock() async throws {}

    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        lock.withLock { recorded.append(command) }
        return PlainpostNodeTrustReply(state: .none, outcome: command == .state ? .none : .joinRequested)
    }
}
