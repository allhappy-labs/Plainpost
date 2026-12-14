import Foundation
import PlainpostCore
import XCTest
@testable import PlainpostUI

/// P1-6 Task 8: the account checklist — every account ticked, Outlook signing in to Microsoft, Gmail's
/// app-password step and the Mac's Calendar row.
@MainActor
final class PlainpostSyncChecklistModelTests: XCTestCase {
    private final class Journal: PlainpostSyncJournalStoring, @unchecked Sendable {
        var value = PlainpostSyncJournal()
        func load() -> PlainpostSyncJournal { value }
        func save(_ journal: PlainpostSyncJournal) { value = journal }
    }

    /// The host's move closures, scripted per account.
    private final class Host {
        var moves: [AccountID] = []
        var passwordMoves: [(AccountID, String)] = []
        var outcomes: [AccountID: SyncNodeAccountMoveModel.Outcome] = [:]
        var passwordOutcomes: [SyncNodeAccountMoveModel.Outcome] = [.moved]
        var calendarAnswers: [PlainpostSyncCalendarResult] = [.connected]
        var calendarCalls = 0
        var onMove: ((AccountID) -> Void)?
    }

    private let pat = SyncNodeAccountMoveModel.Account(id: AccountID("pat"), email: "pat@gmail.com", kind: .gmail)
    private let ann = SyncNodeAccountMoveModel.Account(id: AccountID("ann"), email: "ann@icloud.com", kind: .password)
    private let ivo = SyncNodeAccountMoveModel.Account(id: AccountID("ivo"), email: "ivo@example.org", kind: .password)
    private let oli = SyncNodeAccountMoveModel.Account(id: AccountID("oli"), email: "oli@outlook.com", kind: .outlook)

    private func checklist(_ accounts: [SyncNodeAccountMoveModel.Account], calendar: Bool = false) -> (PlainpostSyncChecklistModel, Host, Journal) {
        let host = Host()
        let journal = Journal()
        let moves = SyncNodeAccountMoveModel { id in
            host.moves.append(id)
            host.onMove?(id)
            return host.outcomes[id] ?? .moved
        }
        moves.moveWithAppPassword = { id, password in
            host.passwordMoves.append((id, password))
            return host.passwordOutcomes.isEmpty ? .moved : host.passwordOutcomes.removeFirst()
        }
        moves.refresh(directAccounts: accounts)
        var connect: PlainpostSyncCalendarConsent?
        if calendar {
            connect = {
                host.calendarCalls += 1
                return host.calendarAnswers.isEmpty ? .connected : host.calendarAnswers.removeFirst()
            }
        }
        return (PlainpostSyncChecklistModel(moves: moves, connectCalendar: connect, journal: journal), host, journal)
    }

    private func state(_ model: PlainpostSyncChecklistModel, _ id: AccountID) -> PlainpostSyncChecklistModel.Row.State? {
        model.rows.first { $0.id == id }?.state
    }

    func testOutlookRowIsTickedAndEnabledWhenOffered() async {
        let (model, _, _) = checklist([pat, ann, oli])
        XCTAssertEqual(model.rows.map(\.id), [pat.id, ann.id, oli.id])
        XCTAssertTrue(model.rows.allSatisfy(\.isSelected), "every account is ticked")
        XCTAssertTrue(model.rows.allSatisfy(\.isEnabled))
        let outlook = model.rows.first { $0.kind == .outlook }!
        XCTAssertNil(outlook.note)
        XCTAssertEqual(outlook.state, .waiting)
        XCTAssertNil(model.calendar, "no Calendar row without a connect closure (iPhone)")
    }

    func testOutlookRowFinishesAfterSignIn() async {
        let (model, host, _) = checklist([oli])
        await model.connectSelected()
        XCTAssertEqual(host.moves, [oli.id])
        XCTAssertEqual(state(model, oli.id), .connected)
        XCTAssertTrue(model.unfinished.isEmpty)
    }

    func testAConnectedOutlookRowIsRememberedForTheEraseConfirmation() async {
        let (model, _, journal) = checklist([oli, ann])
        await model.connectSelected()
        XCTAssertEqual(journal.load().outlookAccounts, [oli.email])
    }

    func testBlockedConsentShowsAskYourITAdmin() async throws {
        let (model, host, _) = checklist([oli])
        host.outcomes[oli.id] = .adminConsentRequired(tenant: "contoso.example", clientID: "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21")
        await model.connectSelected()
        guard case let .needsAdminConsent(link)? = state(model, oli.id) else { return XCTFail("\(String(describing: state(model, oli.id)))") }
        XCTAssertEqual(link.absoluteString, "https://login.microsoftonline.com/contoso.example/adminconsent?client_id=5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21")
        XCTAssertEqual(model.unfinished.map(\.id), [oli.id])
        XCTAssertFalse(model.isSettled, "the person still has something to do")
        // Once the admin has approved, Connect tries the account again.
        host.outcomes[oli.id] = .moved
        await model.connectSelected()
        XCTAssertEqual(state(model, oli.id), .connected)
        model.leaveOnDevice(oli.id)
        XCTAssertEqual(state(model, oli.id), .connected, "a connected row stays connected")
    }

    func testAdminConsentLinkCarriesTenantAndClient() {
        let url = PlainpostSyncCopy.adminConsentURL(tenant: "11111111-2222-3333-4444-555555555555", clientID: "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21")
        XCTAssertEqual(url?.absoluteString, "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/adminconsent?client_id=5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21")
        XCTAssertNil(PlainpostSyncCopy.adminConsentURL(tenant: "", clientID: "x"))
        XCTAssertEqual(PlainpostSyncCopy.askAdminMessage, "Your organization needs to approve Plainpost Sync before it can use this account. Send your IT admin this link.")
    }

    func testOutlookRowExplainsWhenYourServerHasNotSetItUp() async {
        let (model, host, _) = checklist([oli, ann])
        host.outcomes[oli.id] = .outlookNotSetUp
        await model.connectSelected()
        let row = model.rows.first { $0.id == oli.id }!
        XCTAssertEqual(row.state, .leftOnDevice)
        XCTAssertFalse(row.isEnabled)
        XCTAssertEqual(row.note, "Outlook · your own server hasn’t set this up yet")
        XCTAssertEqual(state(model, ann.id), .connected, "the other accounts carry on")
        model.toggle(oli.id)
        XCTAssertTrue(model.rows.first { $0.id == oli.id }!.isSelected, "a disabled row can't be unticked")
        host.moves.removeAll()
        await model.connectSelected()
        XCTAssertFalse(host.moves.contains(oli.id), "it isn't tried again")
    }

    func testPasswordAccountsMoveWithTheirSavedPassword() async {
        let (model, host, _) = checklist([ann, ivo])
        host.outcomes[ivo.id] = .switchPending
        await model.connectSelected()
        XCTAssertEqual(host.moves, [ann.id, ivo.id], "once each")
        XCTAssertEqual(state(model, ann.id), .connected)
        XCTAssertEqual(state(model, ivo.id), .switchPending)
        XCTAssertTrue(model.unfinished.isEmpty)
        XCTAssertTrue(model.isSettled)

        await model.connectSelected()
        XCTAssertEqual(host.moves, [ann.id, ivo.id], "a connected account isn't moved again")
    }

    func testAnUntickedAccountIsNotMoved() async {
        let (model, host, _) = checklist([ann, ivo])
        model.toggle(ivo.id)
        await model.connectSelected()
        XCTAssertEqual(host.moves, [ann.id])
        XCTAssertEqual(state(model, ivo.id), .waiting)
        XCTAssertTrue(model.isSettled, "only ticked rows count")
    }

    func testAGmailRowAsksForAnAppPasswordAndTakesIt() async {
        let (model, host, journal) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        await model.connectSelected()
        XCTAssertEqual(state(model, pat.id), .needsAppPassword(message: nil))
        XCTAssertFalse(model.isSettled)
        XCTAssertEqual(PlainpostSyncChecklistModel.gmailStep.message, "Gmail needs an app password for Plainpost Sync. Google asks for 2-Step Verification first.")
        XCTAssertEqual(PlainpostSyncChecklistModel.gmailStep.appPasswords.absoluteString, "https://myaccount.google.com/apppasswords")
        XCTAssertEqual(PlainpostSyncChecklistModel.gmailStep.twoStepVerification.absoluteString, "https://myaccount.google.com/signinoptions/twosv")
        XCTAssertEqual(PlainpostSyncChecklistModel.gmailStep.signInAlertNote, "Google may email you about a new sign-in from Germany. That was Plainpost Sync.")

        await model.submitAppPassword("abcd efgh ijkl mnop", for: pat.id)
        XCTAssertEqual(host.passwordMoves.map(\.0), [pat.id])
        XCTAssertEqual(host.passwordMoves.map(\.1), ["abcdefghijklmnop"])
        XCTAssertEqual(state(model, pat.id), .connected)
        XCTAssertEqual(journal.value.appPasswordAccounts, ["pat@gmail.com"])
        XCTAssertTrue(model.isSettled)
    }

    /// Review Focus: a pasted app password in Google's display form.
    func testAppPasswordsArePastedInGooglesFormAndCheckedBeforeSending() async {
        XCTAssertEqual(PlainpostSyncAppPassword.normalize("abcd efgh ijkl mnop"), "abcdefghijklmnop")
        XCTAssertEqual(PlainpostSyncAppPassword.normalize("ABCD EFGH IJKL MNOP\n"), "abcdefghijklmnop")
        XCTAssertEqual(PlainpostSyncAppPassword.normalize("abcd\u{00A0}efgh ijkl mnop"), "abcdefghijklmnop")
        XCTAssertEqual(PlainpostSyncAppPassword.normalize(" abcd\tefgh\r\nijkl mnop \n"), "abcdefghijklmnop")
        for refused in ["abcd efgh ijkl mno", "abcd efgh ijkl mnopq", "abcd1234efgh5678", "abcd-efgh-ijkl-mnop", "abcd efgh ijkl mnöp", ""] {
            XCTAssertNil(PlainpostSyncAppPassword.normalize(refused), refused)
        }

        for accepted in ["ABCD EFGH IJKL MNOP\n", "abcd\u{00A0}efgh ijkl mnop"] {
            let (model, host, _) = checklist([pat])
            host.outcomes[pat.id] = .appPasswordRequired
            await model.connectSelected()
            await model.submitAppPassword(accepted, for: pat.id)
            XCTAssertEqual(host.passwordMoves.map(\.1), ["abcdefghijklmnop"], accepted)
            XCTAssertEqual(state(model, pat.id), .connected)
        }

        let (model, host, journal) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        await model.connectSelected()
        for refused in ["abcd efgh ijkl mno", "abcd efgh ijkl mnopq", "abcd1234efgh5678"] {
            await model.submitAppPassword(refused, for: pat.id)
            XCTAssertEqual(state(model, pat.id), .needsAppPassword(message: "An app password is 16 letters."), refused)
        }
        XCTAssertTrue(host.passwordMoves.isEmpty, "no request sent")
        XCTAssertEqual(journal.value.appPasswordAccounts, [])
    }

    func testGoogleRejectingThePasswordAsksAgainWithTheLinks() async {
        let (model, host, journal) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        host.passwordOutcomes = [.failed("Google didn’t accept that password.", code: "app_password_rejected"), .moved]
        await model.connectSelected()
        await model.submitAppPassword("abcdefghijklmnop", for: pat.id)
        XCTAssertEqual(state(model, pat.id), .needsAppPassword(message: "Google didn’t accept that password."))
        XCTAssertEqual(journal.value.appPasswordAccounts, [])

        await model.submitAppPassword("qrstuvwxyzabcdef", for: pat.id)
        XCTAssertEqual(state(model, pat.id), .connected)
        XCTAssertEqual(host.passwordMoves.map(\.1), ["abcdefghijklmnop", "qrstuvwxyzabcdef"])
    }

    func testAnOlderNodeThatRefusesGmailLeavesTheAccountOnTheDevice() async {
        let (model, host, journal) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        host.passwordOutcomes = [.failed("This account can’t use Plainpost Sync yet.")]
        await model.connectSelected()
        await model.submitAppPassword("abcdefghijklmnop", for: pat.id)
        XCTAssertEqual(state(model, pat.id), .leftOnDevice)
        XCTAssertEqual(model.unfinished.map(\.id), [pat.id])
        XCTAssertEqual(journal.value.appPasswordAccounts, [])
        XCTAssertTrue(model.isSettled)
    }

    func testSkippingTheGmailStepKeepsTheAccountHereAndOffersItLater() async {
        let (model, host, _) = checklist([pat, ann])
        host.outcomes[pat.id] = .appPasswordRequired
        await model.connectSelected()
        model.leaveOnDevice(pat.id)
        XCTAssertEqual(state(model, pat.id), .leftOnDevice)
        XCTAssertTrue(host.passwordMoves.isEmpty, "no move")
        XCTAssertEqual(model.unfinished.map(\.id), [pat.id], "Settings offers Finish connecting accounts")
        XCTAssertEqual(model.unfinished.first?.email, "pat@gmail.com")
        XCTAssertTrue(model.isSettled)
    }

    func testAFailedMoveIsTriedAgainAndKeptUnfinished() async {
        let (model, host, _) = checklist([ann])
        host.outcomes[ann.id] = .failed("Couldn’t reach your own server.")
        await model.connectSelected()
        XCTAssertEqual(state(model, ann.id), .failed("Plainpost Sync couldn’t connect this account. Try again."), "never the move's Plainpost Sync words")
        XCTAssertFalse(model.isSettled, "a failure waits for Try again or Not now")
        XCTAssertEqual(model.unfinished.map(\.id), [ann.id])

        host.outcomes[ann.id] = .moved
        await model.connectSelected()
        XCTAssertEqual(host.moves, [ann.id, ann.id])
        XCTAssertEqual(state(model, ann.id), .connected)
    }

    func testSettlingEveryTickedRowTellsTheFlow() async {
        let (model, host, _) = checklist([pat, ann])
        host.outcomes[pat.id] = .appPasswordRequired
        var settled = 0
        model.onSettled = { settled += 1 }
        await model.connectSelected()
        XCTAssertEqual(settled, 0, "the Gmail step still waits")
        await model.submitAppPassword("abcdefghijklmnop", for: pat.id)
        XCTAssertEqual(settled, 1)
    }

    func testTheCalendarRowRunsTheExistingGoogleConsent() async {
        let (model, host, _) = checklist([ann], calendar: true)
        XCTAssertEqual(model.calendar?.state, .idle)
        XCTAssertEqual(PlainpostSyncChecklistModel.CalendarRow.note, "Google will say Plainpost Sync Calendar isn’t verified yet. Choose Advanced, then continue.")

        host.calendarAnswers = [.failed("Google Calendar access was not allowed.")]
        await model.connectCalendar()
        XCTAssertEqual(model.calendar?.state, .failed("Google Calendar access was not allowed."))

        host.calendarAnswers = [.connected]
        await model.connectCalendar()
        XCTAssertEqual(model.calendar?.state, .connected)
        XCTAssertEqual(host.calendarCalls, 2)
        XCTAssertTrue(host.moves.isEmpty, "the Calendar row moves no account")
    }

    /// Closing Google's page (on either app) isn't a failure: the row is offered again, untouched, and holds nothing.
    func testACancelledCalendarConsentLeavesTheRowAsItWas() async {
        let (model, host, _) = checklist([ann], calendar: true)
        var settled = 0
        model.onSettled = { settled += 1 }
        await model.connectSelected()
        host.calendarAnswers = [.cancelled]
        await model.connectCalendar()
        XCTAssertEqual(model.calendar?.state, .idle, "not Couldn’t connect")
        XCTAssertTrue(model.isSettled, "Continue may pass it")
        XCTAssertEqual(settled, 0)
        host.calendarAnswers = [.connected]
        await model.connectCalendar()
        XCTAssertEqual(model.calendar?.state, .connected)
        XCTAssertEqual(settled, 1)
    }

    // MARK: Fix round 1

    func testAnAccountUntickedWhileOthersMoveIsLeftAlone() async {
        let (model, host, _) = checklist([ann, ivo])
        host.onMove = { id in if id == self.ann.id { model.toggle(self.ivo.id) } }
        await model.connectSelected()
        XCTAssertEqual(host.moves, [ann.id], "ivo was unticked before its turn")
        XCTAssertEqual(state(model, ivo.id), .waiting)
        XCTAssertFalse(model.rows.first { $0.id == ivo.id }!.isSelected)
    }

    func testReTickingAGmailRowBringsBackItsAppPasswordStep() async {
        let (model, host, _) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        await model.connectSelected()
        model.toggle(pat.id)
        XCTAssertTrue(model.unfinished.isEmpty)
        model.toggle(pat.id)
        XCTAssertEqual(state(model, pat.id), .needsAppPassword(message: nil))
        XCTAssertEqual(model.unfinished.map(\.id), [pat.id])
        await model.submitAppPassword("abcdefghijklmnop", for: pat.id)
        XCTAssertEqual(state(model, pat.id), .connected)
    }

    func testHostedFailuresSayPlainpostSync() async {
        let (model, host, _) = checklist([pat])
        host.outcomes[pat.id] = .appPasswordRequired
        host.passwordOutcomes = [.failed("Couldn’t reach your own server.", code: "unreachable")]
        await model.connectSelected()
        await model.submitAppPassword("abcdefghijklmnop", for: pat.id)
        XCTAssertEqual(state(model, pat.id), .needsAppPassword(message: "Plainpost Sync couldn’t connect this account. Try again."))
    }

    /// The Mac's Calendar row holds the move to Ready until it is connected; Continue may pass it.
    func testTheCalendarRowHoldsTheMoveOnUntilItIsConnected() async {
        let (model, host, _) = checklist([ann], calendar: true)
        var settled = 0
        model.onSettled = { settled += 1 }
        await model.connectSelected()
        XCTAssertEqual(settled, 0, "the Calendar row hasn't been used")
        XCTAssertTrue(model.isSettled, "Continue may still pass it")

        host.calendarAnswers = [.failed("Google Calendar access was not allowed.")]
        await model.connectCalendar()
        XCTAssertEqual(settled, 0, "its failure stays on screen")

        host.calendarAnswers = [.connected]
        await model.connectCalendar()
        XCTAssertEqual(settled, 1)
    }
}
