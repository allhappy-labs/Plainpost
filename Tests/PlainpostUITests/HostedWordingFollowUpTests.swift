import Foundation
import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI

/// P1-6 Task 11c: the words left after 11b (calendar, Send Later and Snooze, invitations, the
/// mailbox status line, Mailboxes, rules, templates, the composer's snackbar) say "Plainpost
/// Sync" to hosted users, never "Sync Node", "Node" or Tailscale; your own server's words are
/// byte for byte what they were.
@MainActor
final class HostedWordingFollowUpTests: XCTestCase {
    private static let selfHostTerms = ["Sync Node", "Node", "Tailscale", "tailnet", "your server"]

    /// Runs `body` with the shared wording set, then puts it back (XCTest runs these one at a time).
    private func with<T>(_ wording: NodeWording, _ body: () -> T) -> T {
        let previous = NodeWordingStore.shared.wording
        NodeWordingStore.shared.wording = wording
        defer { NodeWordingStore.shared.wording = previous }
        return body()
    }

    private static func texts() -> [String] {
        var texts: [String] = [
            CalendarAvailability.disabled.settingsMessage ?? "", CalendarAvailability.updateRequired.settingsMessage ?? "",
            CalendarGoogleSetup.notConfigured.settingsMessage ?? "",
            CalendarWeekViewModel.message(NodeCalendarError.unsupported),
            ScheduledMailModel.genericFailure, ScheduledMailModel.sendLaterHiddenNotice,
            ScheduledMailModel.unconfirmedReturnedNotice, ScheduledMailModel.unconfirmedActionNotice,
            ThreadInvitationViewModel.unreachableMessage(NodeCalendarError.unsupported),
            ThreadInvitationViewModel.unreachableMessage(CancellationError()),
            AccountSyncStatus.syncNodeUnreachable.message ?? "", AccountSyncStatus.noLongerOnSyncNode.message ?? "",
            AccountSyncStatus.syncNodeProblem.message ?? "",
            DeviceNodeInboxMailActionHandler.unavailableMessage,
            DeviceNodeInboxMailActionHandler.outdatedNodeMessage(MailIntentRouterRefusal.genericMessage, kind: .move),
            DeviceNodeInboxMailActionHandler.outdatedNodeMessage(MailIntentRouterRefusal.genericMessage, kind: .flag),
            WaitingForSyncNodeBadge.title, WaitingForSyncNodeBadge.accessibilityText,
            SnoozedMailModel.notNodeBacked, SnoozedMailModel.genericFailure, SnoozedMailModel.unsnoozeUncertain,
            SnoozedMailModel.changeTimeUncertain, SnoozedMailModel.failureText(SnoozedMailModel.extraFoldersReason),
            ScheduledSendError.scheduleUncertain.message, ScheduledSendService.reminderRefusedMessage,
            UndoSendToast.queuedMessage, UndoSendToast.undoUnconfirmedMessage,
            UndoSendBatchSummary(total: 3, sent: 3, queued: 1).message(for: .queuedForSyncNode) ?? "",
            UndoSendBatchSummary(total: 2, unconfirmed: 1).message(for: .undoUnconfirmed) ?? "",
        ]
        for state in [PlainpostNodeMailModeStatus.State.connectedDirectly, .updateRequired, .reconnectRequired, .clockWrong, .appUpdateRequired] {
            texts.append(NodeMailModeStatusLine.text(for: PlainpostNodeMailModeStatus(state: state, nodeBackedAccountCount: 1, waitingIntentCount: 0)) ?? "")
        }
        return texts
    }

    func testHostedWordsNeverNameASyncNode() {
        let hosted = with(.hosted) { Self.texts() }
        for text in hosted {
            XCTAssertFalse(text.isEmpty)
            for term in Self.selfHostTerms where text.localizedCaseInsensitiveContains(term) {
                XCTFail("hosted text says \"\(term)\": \(text)")
            }
        }
        XCTAssertEqual(with(.hosted) { NodeMailModeStatusLine.text(for: PlainpostNodeMailModeStatus(state: .reconnectRequired, nodeBackedAccountCount: 1, waitingIntentCount: 0)) },
                       "Reconnect Plainpost Sync")
        XCTAssertEqual(with(.hosted) { ScheduledMailModel.genericFailure }, "Plainpost Sync couldn't do that. Try again.")
        // Plainpost Sync offers these: a refusal or an off answer is said as passing, never "not on Plainpost Sync".
        for text in hosted where text.contains("Plainpost Sync") {
            XCTAssertFalse(text.contains("isn’t available on Plainpost Sync"), text)
            XCTAssertFalse(text.contains("needs an update"), text)
        }
        // A refused move or flag is a real refusal on Plainpost Sync: said as one.
        XCTAssertEqual(with(.hosted) { DeviceNodeInboxMailActionHandler.outdatedNodeMessage(MailIntentRouterRefusal.genericMessage, kind: .move) },
                       "Plainpost Sync didn’t make this change. Try again later.")
        XCTAssertEqual(with(.hosted) { NodeMailModeStatusLine.text(for: PlainpostNodeMailModeStatus(state: .updateRequired, nodeBackedAccountCount: 1, waitingIntentCount: 0)) },
                       "Plainpost Sync isn’t available right now")
        XCTAssertEqual(with(.hosted) { CalendarGoogleSetup.notConfigured.settingsMessage },
                       "Google Calendar can’t be connected right now. You can use CalDAV instead.")
    }

    /// The refusals made in PlainpostCore and the router follow the process wording too (I4).
    func testCoreAndRouterRefusalsFollowTheWording() {
        let texts = { [MailIntentRouterRefusal.genericMessage, MailActionRefusal.noPermanentDeleteWithSyncNode.message,
                       MailActionRefusal.noSourceMailboxWithSyncNode.message] }
        for text in with(.hosted, texts) {
            XCTAssertFalse(text.localizedCaseInsensitiveContains("Node"), text)
        }
        XCTAssertEqual(with(.selfHost, texts), [
            "Your server didn’t make this change. Try again; if it keeps happening, update your server.",
            "Delete Permanently isn't available while your server handles this account.",
            "A source mailbox can't be chosen while your server handles this account. Leave it out; your server picks the copy.",
        ])
    }

    /// Your own server's words.
    func testSelfHostWordsSayYourServer() {
        XCTAssertEqual(with(.selfHost) { Self.texts() }, [
            "Calendar isn’t available on your server.", "Calendar unavailable. Update your server to use Calendar.",
            "Your server has no Google Calendar client configured.",
            "Calendar unavailable. Update your server to use Calendar.",
            "Your own server couldn't do that. Try again.",
            "A scheduled message is back in Drafts because Send Later isn't available for its account now. It may still be scheduled on your own server.",
            "It may still be scheduled on your own server. Check Scheduled before sending it.",
            "Your own server hasn't confirmed this message. Return it to Drafts, or try again once it answers.",
            "Calendar is unavailable. Update your server to respond to invitations.",
            "Can’t reach your own server. Showing the last known invitation status.",
            "Plainpost Sync unreachable", "No longer on your own server", "Problem on your own server",
            "This account syncs through your own server, which isn't connected on this device.",
            "Update your server to move messages.", "Update your server to flag messages.",
            "Waiting for Plainpost Sync", "Waiting for Plainpost Sync to confirm this change",
            "Remind Me needs an account on your own server.", "Your own server couldn't set that reminder. Try again.",
            "Your own server didn't answer. The conversation may already be coming back.",
            "Your own server didn't answer. The reminder may still be at its old time.",
            "Couldn't set a reminder: your server doesn't sync extra folders for this account.",
            "Your own server didn't answer. It may already be scheduled. Check Scheduled before sending it.",
            "Your own server refused it.",
            "Queued for Plainpost Sync", "Couldn’t undo: your own server didn’t answer. It may still send. Check Scheduled.",
            "2 of 3 sent. 1 queued for Plainpost Sync",
            "Couldn’t undo 1 of 2: your own server didn’t answer. It may still send. Check Scheduled.",
            "Plainpost Sync unavailable — connected directly", "Update your server", "Reconnect Plainpost Sync",
            "Check this device’s date and time to sync with your server",
            "Update Plainpost to sync with your server",
        ])
    }

    /// The words made below the views follow the app's wording through `PlainpostNodeWording.process`.
    func testTheSharedWordingSetsTheProcessWording() {
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        with(.hosted) { XCTAssertEqual(PlainpostNodeWording.process, .hosted) }
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        // Another store (a test's, a second model's) never moves this process's words.
        let other = NodeWordingStore()
        other.wording = .hosted
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
    }

    /// Final review I3: the unreachable reason for Send Later, Remind Me and Snooze, the iPhone's switch messages and the pending-switch problems.
    private static func finalReviewTexts() -> [String] {
        let email = "pat@example.test"
        let switchErrors: [Error] = [
            NodeAttachAdmission.Refusal.nodeAccountNotReady, NodeAttachAdmission.Refusal.providerKind,
            NodeAttachAdmission.Refusal.identityMismatch, VerifiedNodeAttachContextLoader.Refusal.noMembership,
            VerifiedNodeAttachContextLoader.Refusal.storedSessionMismatch, AccountRuntimeError.untrustedResponse,
            AccountRuntimeError.transportFailure, NodeMailModeStoreError.nodeSendUnresolved,
        ]
        return [
            SyncNodeFeatureAvailability.unreachableReason,
        ] + switchErrors.map { NodeAccountSwitchDiagnosis.message(for: $0, email: email) ?? "" } + [
            NodePendingSwitchRunner.message(for: .missingOnNode), NodePendingSwitchRunner.message(for: .ambiguousOnNode),
        ]
    }

    func testFinalReviewWordsFollowTheWording() {
        let hosted = with(.hosted) { Self.finalReviewTexts() }
        for text in hosted {
            XCTAssertFalse(text.isEmpty)
            for term in Self.selfHostTerms where text.localizedCaseInsensitiveContains(term) {
                XCTFail("hosted text says \"\(term)\": \(text)")
            }
        }
        XCTAssertEqual(hosted.first, "Plainpost Sync isn't reachable")
        XCTAssertEqual(with(.selfHost) { Self.finalReviewTexts() }, [
            "Your own server isn't reachable",
            "Your own server is still catching up with pat@example.test. It switches once it’s ready.",
            "Your own server has pat@example.test in a form this version of Plainpost can’t switch to. Update Plainpost, then try again.",
            "Your own server’s copy of pat@example.test is for a different address, so it stays on this iPhone.",
            "This iPhone isn’t connected to a server. In Settings ▸ Plainpost Sync, set one up or join with a code, then try again.",
            "This iPhone’s connection to your own server needs to be renewed. In Settings ▸ Plainpost Sync, check that it’s connected, then try again.",
            "Plainpost couldn’t confirm your own server’s answer about pat@example.test, so nothing was switched.",
            "The connection to your own server dropped. Try again; nothing is moved twice.",
            "A message from pat@example.test is still being sent by your own server. It switches once that’s done.",
            "Your own server no longer lists this account, so it stays on this \(ThisDevice.name). Move it again to try once more.",
            "Your own server has more than one copy of this account. Remove the extra one from your own server, then move it again.",
        ])
    }
}
