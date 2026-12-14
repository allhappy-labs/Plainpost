#if os(macOS)
import AppKit
import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI
import SwiftUI
import XCTest

/// P1-6 Task 9: the turn-on flow's screens, hosted in a real window and read through accessibility.
@MainActor
final class PlainpostSyncFlowViewTests: XCTestCase {
    private static let erasesAt = Date(timeIntervalSince1970: 1_800_000_000)

    // MARK: Fakes

    /// Central with a ready tenant this device isn't in (a second device).
    private final class Central: HostedCentralServing, @unchecked Sendable {
        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.untrusted }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession { throw HostedCentralError.untrusted }
        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
        func status() async throws -> HostedStatus {
            HostedStatus(account: .trial, entitlements: [], tenant: HostedTenant(
                id: "t-1", state: .ready, step: nil, failure: nil, origin: nil, nodeID: "11111111-1111-4111-8111-111111111111",
                bootstrap: nil, erase: nil, eraseScheduledAt: nil, createdAt: Date(timeIntervalSince1970: 0)
            ), trialEndsAt: nil, renewsAt: nil)
        }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func tenant(id: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}
    }

    private struct Performer: PlainpostNodeTrustPerforming {
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            PlainpostNodeTrustReply(state: .none)
        }
    }

    private struct Authenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }

    private final class Journal: PlainpostSyncJournalStoring, @unchecked Sendable {
        var value = PlainpostSyncJournal()
        func load() -> PlainpostSyncJournal { value }
        func save(_ journal: PlainpostSyncJournal) { value = journal }
    }

    /// `memberNodeID` and `hosted` make a member device with the Node's `hosted` status.
    private func model(memberNodeID: String? = nil, hosted: NodeSyncHostedState? = nil, accounts: [SyncNodeAccountMoveModel.Account] = [], turnOnOffered: Bool = true, connectCalendar: PlainpostSyncCalendarConsent? = nil) -> PlainpostSyncModel {
        let central = Central()
        let page = NodeAccountPageModel(dependencies: .init(
            performer: Performer(), authenticator: Authenticator(), deviceLabel: "Mac",
            profileStore: PlainpostSyncTurnOnPreview.PreviewProfileStore()
        ))
        let moves = SyncNodeAccountMoveModel { _ in .appPasswordRequired }
        moves.refresh(directAccounts: accounts)
        return PlainpostSyncModel(page: page, dependencies: .init(
            central: { central },
            centralOrigin: { nil },
            appleSignIn: { _ in throw HostedCentralError.untrusted },
            linkVerify: { _ in throw HostedCentralError.untrusted },
            localNodeID: { memberNodeID },
            hostedNodeState: { hosted },
            journal: Journal(),
            platform: .macos,
            turnOnOffered: turnOnOffered,
            sleep: { _ in },
            moves: moves,
            connectCalendar: connectCalendar
        ))
    }

    private func host<V: View>(_ view: V, height: CGFloat = 640) -> AcceptanceHost {
        AcceptanceHost(view, size: NSSize(width: 460, height: height))
    }

    private func texts(identifier: String, in hosted: AcceptanceHost) -> [String] {
        hosted.texts(identifier: identifier)
    }

    // MARK: Tests

    func testTheProgressCardShowsTheFourStepsInOrder() async throws {
        let hosted = host(PlainpostSyncProgressCard(stage: .settingUp), height: 220)
        defer { hosted.close() }
        let found = await hosted.waitFor { elements in
            (0 ..< 4).allSatisfy { index in elements.contains { HostedAX.identifier($0) == "plainpost-sync.stage.\(index)" } }
        }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        let order = (0 ..< 4).map { hosted.texts(identifier: "plainpost-sync.stage.\($0)").first ?? "" }
        XCTAssertEqual(order, ["Signing in", "Setting up Plainpost Sync", "Connecting your accounts", "Ready"])
        let frames = try (0 ..< 4).map { try hosted.frame(identifier: "plainpost-sync.stage.\($0)") }
        XCTAssertEqual(frames.map(\.minY), frames.map(\.minY).sorted(by: >), "top to bottom, in order")
        XCTAssertEqual((0 ..< 4).map { PlainpostSyncProgressCard.state(of: $0, at: .settingUp) }, [.done, .current, .pending, .pending])
        XCTAssertEqual((0 ..< 4).map { PlainpostSyncProgressCard.state(of: $0, at: .signingIn) }, [.current, .pending, .pending, .pending])
        XCTAssertEqual((0 ..< 4).map { PlainpostSyncProgressCard.state(of: $0, at: .ready) }, [.done, .done, .done, .done])
    }

    func testEachStepHasItsScreen() async throws {
        let model = model(accounts: [
            .init(id: AccountID("a-gmail"), email: "oleg@gmail.example", kind: .gmail),
            .init(id: AccountID("a-outlook"), email: "ada@outlook.example", kind: .outlook),
        ])
        let steps: [(PlainpostSyncStep, String)] = [
            (.intro(notice: PlainpostSyncCopy.signInCancelled), "intro"),
            (.working(.settingUp), "working"),
            (.invite(message: PlainpostSyncCopy.inviteInvalid), "invite"),
            (.secondDevice, "second-device"),
            (.search, "search"),
            (.accounts, "accounts"),
            (.ready, "ready"),
            (.failed(message: PlainpostSyncCopy.unreachable, retry: .status), "failed"),
            (.erasing, "erasing"),
            (.startOverScheduled(Self.erasesAt), "start-over-scheduled"),
        ]
        for (step, name) in steps {
            let hosted = host(PlainpostSyncStepView(model: model, step: step))
            let identifier = "plainpost-sync.\(name)"
            let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == identifier } }
            XCTAssertTrue(found, "\(identifier)\n" + hosted.axDump().joined(separator: "\n"))
            let all = hosted.allTexts()
            switch step {
            case .intro:
                XCTAssertTrue(all.contains(PlainpostSyncCopy.explainer))
                XCTAssertTrue(all.contains("Turn on Plainpost Sync"))
                XCTAssertTrue(all.contains("Sign-in was cancelled."))
                XCTAssertNil(hosted.element(identifier: "plainpost-sync.stage.0"), "no card before signing in")
            case .invite:
                XCTAssertTrue(all.contains("Enter your invite code"))
                XCTAssertTrue(all.contains("That invite code doesn’t work."))
            case .search:
                XCTAssertTrue(all.contains("Search inside messages"))
                XCTAssertTrue(all.contains(PlainpostSyncCopy.searchDefault))
                XCTAssertTrue(all.contains(PlainpostSyncCopy.searchOn))
                XCTAssertTrue(all.contains(PlainpostSyncCopy.searchOff))
                XCTAssertTrue(all.contains("Skip"))
            case .accounts:
                XCTAssertTrue(all.contains("ada@outlook.example"))
                XCTAssertNotNil(hosted.element(identifier: "plainpost-sync.accounts.continue"), "Continue calls finishAccounts()")
            case .ready:
                XCTAssertTrue(all.contains("Remind Me and Send Later are on."))
                XCTAssertTrue(all.contains("Syncing your mail"))
                XCTAssertTrue(all.contains(PlainpostSyncCopy.recoveryBeta))
                XCTAssertTrue(all.contains("Done"))
            case .failed:
                XCTAssertTrue(all.contains("Couldn’t reach Plainpost Sync."))
                XCTAssertTrue(all.contains("Try Again"))
                XCTAssertTrue(all.contains("Not now"))
            default:
                break
            }
            if case .intro = step {} else {
                XCTAssertNotNil(hosted.element(identifier: "plainpost-sync.stage.0"), "\(name) shows the card")
            }
            hosted.close()
        }
    }

    func testTheGmailStepAsksForTheAppPasswordInline() async throws {
        let model = model(accounts: [.init(id: AccountID("a-gmail"), email: "oleg@gmail.example", kind: .gmail)])
        let checklist = try XCTUnwrap(model.checklist)
        await checklist.connectSelected()
        let hosted = host(PlainpostSyncStepView(model: model, step: .accounts))
        defer { hosted.close() }
        let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.gmail.password" } }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        let all = hosted.allTexts()
        for text in [PlainpostSyncCopy.gmailStep, "Open App passwords", "Turn it on first", PlainpostSyncCopy.signInAlertNote, "Not now", "My organization blocks app passwords"] {
            XCTAssertTrue(all.contains(text), text)
        }
    }

    func testTheStartOverScreensUseTheirWords() async throws {
        // A second device: Central has a ready tenant this Mac isn't in.
        let second = model()
        second.present(.onboarding)
        await second.turnOn()
        XCTAssertEqual(second.step, .secondDevice)
        XCTAssertTrue(second.startOverAvailable)
        let hosted = host(PlainpostSyncStepView(model: second, step: .secondDevice), height: 700)
        let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.start-over" } }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        var all = hosted.allTexts()
        XCTAssertTrue(all.contains(PlainpostSyncCopy.alreadyOn(platform: .mac)))
        XCTAssertTrue(all.contains("Join with a Code"))
        XCTAssertTrue(all.contains(PlainpostSyncCopy.startOverOffer))
        XCTAssertTrue(all.contains("Start Over"))
        try await hosted.press(identifier: "plainpost-sync.start-over")
        let confirmation = await hosted.waitFor { _ in hosted.allTexts().contains("Start over?") }
        XCTAssertTrue(confirmation, "the confirmation is titled Start over?\n" + hosted.axDump().joined(separator: "\n"))
        all = hosted.allTexts()
        XCTAssertTrue(all.contains(PlainpostSyncCopy.startOverMessage))
        hosted.close()

        // The start-over device until the erase: the date, formatted long.
        let scheduled = host(PlainpostSyncStepView(model: second, step: .startOverScheduled(Self.erasesAt)))
        let shown = await scheduled.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.start-over-scheduled" } }
        XCTAssertTrue(shown)
        let date = Self.erasesAt.formatted(date: .long, time: .omitted)
        XCTAssertTrue(scheduled.allTexts().contains("Plainpost Sync will be erased on \(date). If you find one of your devices, open Plainpost on it to keep your data."), scheduled.axDump().joined(separator: "\n"))
        XCTAssertTrue(scheduled.allTexts().contains("After that, you can turn on Plainpost Sync again on this Mac."))
        scheduled.close()

        // A member device: the banner from its own Node's status.
        let member = model(memberNodeID: "11111111-1111-4111-8111-111111111111", hosted: try NodeSyncHostedState(state: "active", eraseScheduledAt: Self.erasesAt, eraseScheduleReason: "start_over"))
        await member.resumeIfNeeded()
        XCTAssertEqual(member.startOverNotice, Self.erasesAt)
        let banner = host(PlainpostSyncStartOverBanner(model: member), height: 200)
        defer { banner.close() }
        let bannerShown = await banner.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.start-over-banner.keep" } }
        XCTAssertTrue(bannerShown, banner.axDump().joined(separator: "\n"))
        XCTAssertTrue(banner.allTexts().contains("Keep My Data"))
        XCTAssertTrue(banner.allTexts().contains("Someone chose Start over for your Plainpost Sync. It will be erased on \(date)."))
    }
    // MARK: Fix round 1

    /// Rulings (Task 8 review, I1): a Calendar row never shows words that name the Sync Node; only
    /// Google's own consent messages pass.
    func testACalendarErrorThatNamesTheSyncNodeNeverReachesTheRow() {
        let nodeWords = CalendarWeekViewModel.message(CalendarNodeDisabled())
        XCTAssertTrue(nodeWords.contains("your server"), "the fixture is the self-host message: \(nodeWords)")
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: nodeWords, connected: false), .failed(PlainpostSyncCopy.couldntConnectAccount))
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: "Calendar unavailable. Update your Sync Node to use Calendar.", connected: false), .failed(PlainpostSyncCopy.couldntConnectAccount))
        let denied = CalendarSettingsModel.authorizationMessage(CalendarOAuthSession.Error.denied)
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: denied, connected: false), .failed(denied))
        for message in PlainpostSyncCalendarMessage.authorizationMessages { XCTAssertFalse(message.contains("Sync Node"), message) }
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: nil, connected: true), .connected)
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: nil, connected: false), .failed(PlainpostSyncCopy.couldntConnectAccount))
        // The browser closed: nothing failed, on either app.
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: nil, connected: false, cancelled: true), .cancelled)
    }

    func testTheMacCalendarRowConnectsAndSaysWhatWentWrong() async throws {
        let denied = CalendarSettingsModel.authorizationMessage(CalendarOAuthSession.Error.denied)
        let model = model(accounts: [.init(id: AccountID("a-icloud"), email: "ada@icloud.example")], connectCalendar: { .failed(denied) })
        let hosted = host(PlainpostSyncStepView(model: model, step: .accounts))
        defer { hosted.close() }
        let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.calendar.connect" } }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        XCTAssertTrue(hosted.allTexts().contains("Google Calendar"))
        XCTAssertTrue(hosted.allTexts().contains(PlainpostSyncCopy.calendarNote))
        try await hosted.press(identifier: "plainpost-sync.calendar.connect")
        let failed = await hosted.waitFor { _ in hosted.allTexts().contains(denied) }
        XCTAssertTrue(failed, hosted.axDump().joined(separator: "\n"))
    }

    func testTheGenesisFailureOffersStartOver() async throws {
        let second = model()
        second.present(.onboarding)
        await second.turnOn()
        XCTAssertTrue(second.startOverAvailable)
        let hosted = host(PlainpostSyncStepView(model: second, step: .failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .genesis)), height: 700)
        defer { hosted.close() }
        let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.start-over" } }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        XCTAssertTrue(hosted.allTexts().contains(PlainpostSyncCopy.startOverOffer))
    }

    /// I2: Join with a Code from the flow speaks of Plainpost Sync; the self-host sheet keeps its words.
    func testJoinWithACodeFromTheFlowNeverSaysSyncNode() async throws {
        let page = model().page
        let hostedSheet = host(NodeAccountJoinSheet(model: page, wording: .hosted), height: 360)
        let found = await hostedSheet.waitFor { _ in hostedSheet.allTexts().contains(PlainpostSyncCopy.joinPasteGuidance(platform: .mac)) }
        XCTAssertTrue(found, hostedSheet.axDump().joined(separator: "\n"))
        XCTAssertFalse(hostedSheet.allTexts().contains { $0.contains("Sync Node") }, hostedSheet.allTexts().joined(separator: "\n"))
        hostedSheet.close()
        let selfHost = host(NodeAccountJoinSheet(model: page), height: 360)
        defer { selfHost.close() }
        let own = await selfHost.waitFor { _ in selfHost.allTexts().contains(NodeAccountJoinSheet.pasteGuidance) }
        XCTAssertTrue(own, "your own server keeps its words")
        for line in PlainpostSyncCopy.joinConfirmation(platform: .mac, replacesEnded: true) + [PlainpostSyncCopy.joinSending, PlainpostSyncCopy.joinFailed, PlainpostSyncCopy.joinConnected(platform: .mac), PlainpostSyncCopy.joinPasteGuidance(platform: .iPhone)] {
            XCTAssertFalse(line.contains("Sync Node"), line)
        }
    }

    /// A view with the hook, and a sheet of its own for the host-presented path.
    private final class Sheet: ObservableObject { @Published var shown = false }
    private struct HookHost: View {
        let model: PlainpostSyncModel
        @ObservedObject var own: Sheet
        let entry: PlainpostSyncTurnOnEntry
        var body: some View {
            var settings = PlainpostSettingsHost()
            settings.plainpostSync = model
            return Color.clear
                .plainpostSyncTurnOn(model)
                .sheet(isPresented: $own.shown) {
                    PlainpostSyncTurnOnFlow(entry: entry).plainpostSettingsHost(settings)
                }
        }
    }

    /// I3 (a), the preferred path: `present(.needsSyncSheet)` and the hook shows the flow; Not now
    /// closes it through the model.
    func testPresentingThroughTheModelShowsTheHooksSheet() async throws {
        UserDefaults.standard.removeObject(forKey: PlainpostSyncPresenting.bannerShownKey)
        let model = model()
        let own = Sheet()
        let hosted = host(HookHost(model: model, own: own, entry: .needsSyncSheet(.remindMe)))
        defer { hosted.close() }
        await hosted.settle()
        model.present(.needsSyncSheet(.remindMe))
        let shown = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.intro" } }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertEqual(model.presentedEntry, .needsSyncSheet(.remindMe))
        try await hosted.press(identifier: "plainpost-sync.intro.not-now")
        let closed = await hosted.waitFor { elements in !elements.contains { HostedAX.identifier($0) == "plainpost-sync.intro" } }
        XCTAssertTrue(closed)
        XCTAssertNil(model.presentedEntry)
    }

    /// I3 (b): the flow in the host's own sheet starts at its first step, a resume doesn't stack the
    /// hook's sheet on it, and Not now closes the host's sheet.
    func testTheFlowInTheHostsOwnSheetClosesIt() async throws {
        let model = model()
        let own = Sheet()
        let hosted = host(HookHost(model: model, own: own, entry: .needsSyncSheet(.sendLater)))
        defer { hosted.close() }
        await hosted.settle()
        own.shown = true
        let shown = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.intro" } }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
        XCTAssertEqual(model.externalEntry, .needsSyncSheet(.sendLater))
        XCTAssertNil(model.presentedEntry, "the hook's sheet stays closed")
        await model.resumeIfNeeded()
        XCTAssertNil(model.presentedEntry, "a resume doesn't stack a second flow")
        try await hosted.press(identifier: "plainpost-sync.intro.not-now")
        let closed = await hosted.waitFor { _ in !own.shown }
        XCTAssertTrue(closed, "Not now closes the host's sheet")
        await hosted.settle()
        XCTAssertNil(model.externalEntry)
    }

    func testAnEntryThatIsntOfferedClosesTheHostsSheet() async throws {
        let model = model(turnOnOffered: false)
        let own = Sheet()
        let hosted = host(HookHost(model: model, own: own, entry: .needsSyncSheet(.followUps)))
        defer { hosted.close() }
        await hosted.settle()
        own.shown = true
        let closed = await hosted.waitFor { _ in !own.shown }
        XCTAssertTrue(closed, "the gate closes the host's sheet")
        XCTAssertNil(model.externalEntry)
    }

    /// The hook shows the member banner once per date, in one window only; the flow takes the sheet
    /// over from the banner.
    func testTheHookShowsTheBannerOncePerDateInOneWindow() async throws {
        UserDefaults.standard.removeObject(forKey: PlainpostSyncPresenting.bannerShownKey)
        defer { UserDefaults.standard.removeObject(forKey: PlainpostSyncPresenting.bannerShownKey) }
        let member = model(memberNodeID: "11111111-1111-4111-8111-111111111111", hosted: try NodeSyncHostedState(state: "active", eraseScheduledAt: Self.erasesAt, eraseScheduleReason: "start_over"))
        let first = host(HookHost(model: member, own: Sheet(), entry: .settings))
        let second = host(HookHost(model: member, own: Sheet(), entry: .settings))
        func banners(_ hosted: AcceptanceHost) -> Int {
            // 1 when this window shows the banner (an element can appear twice in the tree).
            hosted.elements().contains { HostedAX.identifier($0) == "plainpost-sync.start-over-banner.keep" } ? 1 : 0
        }
        let shown = await first.waitFor { _ in banners(first) + banners(second) == 1 }
        XCTAssertTrue(shown, first.axDump().joined(separator: "\n") + "\n" + second.axDump().joined(separator: "\n"))
        await first.settle(20)
        XCTAssertEqual(banners(first) + banners(second), 1, "one window presents")
        let presenter = banners(first) == 1 ? first : second

        // The flow replaces the banner, in the same window.
        member.present(.settings)
        let flow = await presenter.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.intro" } }
        XCTAssertTrue(flow, presenter.axDump().joined(separator: "\n"))
        XCTAssertEqual(member.presentedEntry, .settings)
        member.dismiss()
        await presenter.settle(20)
        XCTAssertEqual(banners(first) + banners(second), 0, "the banner doesn't come back after the flow")
        first.close()
        second.close()

        // Shown once per date: a new window (a relaunch) doesn't show it again.
        let again = host(HookHost(model: model(memberNodeID: "11111111-1111-4111-8111-111111111111", hosted: try NodeSyncHostedState(state: "active", eraseScheduledAt: Self.erasesAt, eraseScheduleReason: "start_over")), own: Sheet(), entry: .settings))
        defer { again.close() }
        await again.settle(30)
        XCTAssertEqual(banners(again), 0, "once per date")
    }

    /// N1: one window presents a model's sheets — the first whose hook appeared — until it goes
    /// away; then the next one does.
    func testTheRegistryKeepsTheFirstWindowAsPresenter() {
        let presenters = PlainpostSyncPresenters()
        let first = UUID(), second = UUID()
        presenters.register(first)
        presenters.register(second)
        presenters.register(first)
        XCTAssertTrue(presenters.isPresenter(first))
        XCTAssertFalse(presenters.isPresenter(second))
        presenters.unregister(first)
        XCTAssertTrue(presenters.isPresenter(second))
        presenters.unregister(second)
        XCTAssertFalse(presenters.isPresenter(first) || presenters.isPresenter(second))
    }

    func testTwoHooksOnOneModelPresentInOneWindowThenTheNext() async throws {
        UserDefaults.standard.removeObject(forKey: PlainpostSyncPresenting.bannerShownKey)
        let model = model()
        let first = host(HookHost(model: model, own: Sheet(), entry: .settings))
        await first.settle()
        let second = host(HookHost(model: model, own: Sheet(), entry: .settings))
        defer { first.close(); second.close() }
        await second.settle()

        model.present(.needsSyncSheet(.remindMe))
        let shown = await first.waitFor { _ in first.window.attachedSheet != nil }
        XCTAssertTrue(shown, first.axDump().joined(separator: "\n"))
        await second.settle(20)
        XCTAssertNil(second.window.attachedSheet, "only the first window presents")

        // The first window's hook goes away: the second takes over the open flow.
        first.window.contentView = nil
        let handedOver = await second.waitFor { _ in second.window.attachedSheet != nil }
        XCTAssertTrue(handedOver, second.axDump().joined(separator: "\n"))
        XCTAssertEqual(model.presentedEntry, .needsSyncSheet(.remindMe))
    }

    /// The pasted app password lives only in the Gmail step's field: it is empty once submitted,
    /// and stays empty when Google refuses it.
    func testTheAppPasswordFieldIsClearedWhenSubmitted() async throws {
        let model = model(accounts: [.init(id: AccountID("a-gmail"), email: "oleg@gmail.example", kind: .gmail)])
        let checklist = try XCTUnwrap(model.checklist)
        var sent: [String] = []
        checklist.moves.moveWithAppPassword = { _, password in
            sent.append(password)
            return .failed(PlainpostSyncCopy.appPasswordRejected)
        }
        await checklist.connectSelected()
        let hosted = host(PlainpostSyncStepView(model: model, step: .accounts))
        defer { hosted.close() }
        let found = await hosted.waitFor { elements in elements.contains { HostedAX.identifier($0) == "plainpost-sync.gmail.password" } }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        let field = try XCTUnwrap(hosted.views().compactMap { $0 as? NSSecureTextField }.first)
        XCTAssertTrue(hosted.window.makeFirstResponder(field))
        let editor = try XCTUnwrap(hosted.window.firstResponder as? NSTextView)
        editor.insertText("abcd efgh ijkl mnop", replacementRange: NSRange(location: 0, length: 0))
        await hosted.settle()
        XCTAssertEqual(field.stringValue, "abcd efgh ijkl mnop")

        try await hosted.press(identifier: "plainpost-sync.gmail.continue")
        let refused = await hosted.waitFor { _ in hosted.texts(identifier: "plainpost-sync.gmail.message").contains(PlainpostSyncCopy.appPasswordRejected) }
        XCTAssertTrue(refused, hosted.axDump().joined(separator: "\n"))
        XCTAssertEqual(sent, ["abcdefghijklmnop"])
        let after = hosted.views().compactMap { $0 as? NSSecureTextField }.first
        XCTAssertEqual(after?.stringValue ?? "", "", "cleared on submit and after the refusal")
    }
}
#endif
