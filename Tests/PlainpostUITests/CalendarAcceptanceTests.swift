import PlainpostCalendarPresentation
import PlainpostAccountRuntime
import PlainpostCore
import XCTest

@testable import PlainpostNodeTransport
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

#if os(macOS)
    import AppKit
    import SwiftUI

    /// Release acceptance for the macOS calendar through the real app views:
    /// `PlainpostRootView` is hosted in a native window with
    /// a `TestAccountCalendar` over a fixture calendar (production's is the core's).
    /// Every step is driven through the hosted AppKit/SwiftUI accessibility
    /// tree or native controls, never by mutating view models directly.
    @MainActor
    final class CalendarAcceptanceTests: XCTestCase {
        private var artifacts: AcceptanceArtifacts!

        override func setUp() async throws {
            CalendarModeTestDefaults.isolate()
            artifacts = try AcceptanceArtifacts(test: name)
            // These steps read the selected mailbox from the folder drawer, so it is pinned.
            UserDefaults.standard.set(true, forKey: MailShellLayout.drawerPinnedKey)
        }

        override func tearDown() async throws {
            UserDefaults.standard.removeObject(forKey: MailShellLayout.drawerPinnedKey)
            CalendarModeTestDefaults.restore()
        }

        func testWeekNavigationFiltersTimezoneLayoutAndEditorThroughRootView() async throws {
            try await reportingThrownStep { try await weekNavigationFiltersTimezoneLayoutAndEditor() }
        }

        func testInvitationResponseShowInCalendarAndBackToThreadThroughRootView() async throws {
            try await reportingThrownStep { try await invitationResponseShowInCalendarAndBackToThread() }
        }

        func testCreateEventThroughRootView() async throws {
            try await reportingThrownStep { try await createEventFromSlot() }
        }

        func testNewEventFromConversationThroughRootView() async throws {
            try await reportingThrownStep { try await newEventFromConversation() }
        }

        func testWithoutPlainpostSyncCalendarAndBSayWhatIsNeeded() async throws {
            try await reportingThrownStep { try await withoutPlainpostSync() }
        }

        private func newEventFromConversation() async throws {
            let records = LinkedCalendarRecords(resolved: MessageID(AcceptanceMailbox.rows[3].id))
            let scenario = try AcceptanceScenario(
                initialDestination: .allInboxes, conversationStores: CalendarRecordStores(preferences: records, links: records)
            )
            let hosted = scenario.hosted
            defer { scenario.close() }
            // The create's receipt moves when the core's follow pass announces it, as in the app (client-runtime B4d).
            let following = scenario.followLikeTheCore()
            defer { following.cancel() }
            let subject = AcceptanceMailbox.rows[3].subject
            await hosted.settle(30)
            try await hosted.openMessageRow(containing: subject)
            let opened = await hosted.waitFor { _ in hosted.window.title == subject }
            XCTAssertTrue(opened, "the conversation is open")

            // The hosted window can't count on being key, so this goes through "…" rather than
            // the B key (`MailKeyMapTests`); both run the root view's `beginEventFromConversation`.
            try await hosted.toggleMenuItem("New Event from Conversation", inMenu: "More", identifier: "conversation.action.more")
            let coordinator = CalendarCreateCoordinator.shared(authority: scenario.authority, stores: scenario.stores)
            let appeared = await hosted.waitFor { _ in coordinator.form != nil }
            XCTAssertTrue(appeared, "the form opened\n" + hosted.axDump().joined(separator: "\n"))
            let form = try XCTUnwrap(coordinator.form)
            XCTAssertEqual(form.draft.title, subject)
            XCTAssertEqual(form.draft.guests, ["nadia@example.test", "omar@example.test"], "the people, without the user")
            XCTAssertEqual(form.draft.sourceEmail?.messageID, "<\(AcceptanceMailbox.rows[3].id)@example.test>")
            let anchored = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.create.conversationAnchor" } }
            XCTAssertTrue(anchored, "over the conversation, in Mail")
            XCTAssertNil(hosted.element(identifier: "calendar.week"), "the user stays in Mail")
            let hints = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "hintStrip" && HostedAX.texts($0).joined().contains("Save event") } }
            XCTAssertTrue(hints, "the strip shows the form's keys")

            form.beginSave()
            await hosted.settle(20)
            let sent = await scenario.node.commands.compactMap(\.create)
            XCTAssertEqual(sent.map(\.guests), [["nadia@example.test", "omar@example.test"]], "one create, without the user's address")
            XCTAssertEqual(sent.first?.notes, "", "no mail text in the provider event")
            let operationID = await scenario.node.commands.last?.operationID ?? ""
            let eventID = "created-" + operationID
            // A plain success says nothing; the event links back to the email once confirmed.
            let linked = await hosted.waitFor(seconds: 15) { _ in records.link(eventID: eventID) != nil }
            XCTAssertTrue(linked, "saved on confirmation")
            XCTAssertEqual(records.link(eventID: eventID)?.messageID, "<\(AcceptanceMailbox.rows[3].id)@example.test>")
            XCTAssertNil(hosted.element(identifier: "calendar.toast"), "no toast for a plain success")
            // The hosted window shows no event popover here (the seeded app does, by hand);
            // `testPopoverShowsOpenEmailForLinkedEvent` presses its button.
            XCTAssertEqual(records.link(eventID: eventID).flatMap(records.resolve)?.messageID.rawValue, AcceptanceMailbox.rows[3].id)
        }

        func testBWhileStillConnectingPreparesTheCalendarAndOffersRetry() async throws {
            try await reportingThrownStep { try await stillConnecting() }
        }

        private func stillConnecting() async throws {
            let node = AcceptanceCalendarNode(now: AcceptanceCalendarNode.fixedNow)
            let authority = TestAccountCalendar(node, accountID: "connecting-account")
            nonisolated(unsafe) var attempts = 0
            let account = DeviceAccountModel(isNodeAccount: true, calendarAuthorityFactory: {
                attempts += 1
                if attempts == 1 { throw NodeCalendarError.unavailable }
                return authority
            })
            let session = MailSession.make(
                viewModel: AcceptanceMailbox.inbox(), deviceAccount: account,
                viewModelProvider: { selected in await MainActor.run { AcceptanceMailbox.inbox(selectedMessageID: selected) } }
            )
            session.conversationMessages = { AcceptanceMailbox.messages(id: $0) }
            session.mailbox.setDestination(.allInboxes)
            let hosted = AcceptanceHost(PlainpostRootView(session: session, inputs: PlainpostRootView.Inputs()), size: NSSize(width: 1_440, height: 900))
            defer { hosted.close(); Task { await authority.invalidate() } }
            await hosted.settle(30)
            try await hosted.openMessageRow(containing: AcceptanceMailbox.rows[2].subject)

            try await hosted.toggleMenuItem("New Event from Conversation", inMenu: "More", identifier: "conversation.action.more")
            let sheet = await hosted.waitFor { _ in hosted.window.attachedSheet != nil }
            XCTAssertTrue(sheet, "the attempt failed, and says so")
            XCTAssertEqual(attempts, 1, "B tried to start the calendar")
            XCTAssertTrue(hosted.allTexts().contains("Plainpost Sync is still connecting."))

            try await hosted.press(identifier: "calendar.access.retry")
            let coordinator = CalendarCreateCoordinator.shared(authority: authority, stores: nil)
            let form = await hosted.waitFor { _ in coordinator.form != nil }
            XCTAssertTrue(form, "Retry starts it and opens the form\n" + hosted.axDump().joined(separator: "\n"))
            XCTAssertEqual(attempts, 2)
            coordinator.form?.discard()
        }

        private func withoutPlainpostSync() async throws {
            let root = PlainpostRootView(viewModel: AcceptanceMailbox.inbox(), initialDestination: .allInboxes,
                                         viewModelProvider: { selected in await MainActor.run { AcceptanceMailbox.inbox(selectedMessageID: selected) } })
            let hosted = AcceptanceHost(root, size: NSSize(width: 1_440, height: 900))
            defer { hosted.close() }
            await hosted.settle(30)
            let subject = AcceptanceMailbox.rows[1].subject
            try await hosted.openMessageRow(containing: subject)

            try await hosted.toggleMenuItem("New Event from Conversation", inMenu: "More", identifier: "conversation.action.more")
            let sheet = await hosted.waitFor { _ in hosted.window.attachedSheet != nil }
            XCTAssertTrue(sheet, "B says what is needed")
            XCTAssertTrue(hosted.allTexts().contains("Calendar needs Plainpost Sync"), hosted.allTexts().joined(separator: "|"))
            try artifacts.capture(window: try XCTUnwrap(hosted.window.attachedSheet), name: "needs-sync-sheet")
            try await hosted.press(identifier: "calendar.access.notNow")
            let closed = await hosted.waitFor { _ in hosted.window.attachedSheet == nil }
            XCTAssertTrue(closed, "and nothing is held")

            try await hosted.selectRailItem("calendar")
            let page = await hosted.waitFor { $0.contains { HostedAX.texts($0).contains("Calendar needs Plainpost Sync") } }
            XCTAssertTrue(page, "Calendar on the rail says it too\n" + hosted.axDump().joined(separator: "\n"))
            XCTAssertNil(hosted.element(identifier: "calendar.week"))
            try artifacts.capture(hosted, name: "needs-sync-page")
            _ = SettingsSectionRequests.shared.take()
            try await hosted.press(identifier: "calendar.access.ownServer")
            // The Settings window, on the Sync Node page; the mail window stays as it is.
            let settings = await hosted.waitFor { _ in SettingsSectionRequests.shared.pending == .section(.syncNode) }
            XCTAssertTrue(settings, "it leads to setting the server up")
            _ = SettingsSectionRequests.shared.take()
        }

        private func createEventFromSlot() async throws {
            let scenario = try AcceptanceScenario()
            let hosted = scenario.hosted
            defer { scenario.close() }
            // The create's receipt moves when the core's follow pass announces it, as in the app (client-runtime B4d).
            let following = scenario.followLikeTheCore()
            defer { following.cancel() }
            await hosted.settle(20)
            try await hosted.selectRailItem("calendar")
            try await hosted.chooseTimezone("Europe/Zurich")
            try await hosted.waitForEvent("standup")

            // The hosted, unfocused test app shows no gesture from a synthesized click and no
            // popover from this anchor (both are checked by hand in the seeded app), so
            // this drives the root view's own form model from the toolbar button on.
            try await hosted.press(identifier: "calendar.newEvent")
            let hints = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "hintStrip" && HostedAX.texts($0).joined().contains("Save event") } }
            XCTAssertTrue(hints, "the strip shows the form's keys")
            let anchored = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.create.anchor" } }
            XCTAssertTrue(anchored, "the form has its slot in the week")
            XCTAssertNil(hosted.element(identifier: "calendar.create.conversationAnchor"), "one form, one popover: the week's")
            let form = try XCTUnwrap(CalendarCreateCoordinator.shared(authority: scenario.authority, stores: .transient).form)
            form.draft.title = "Lunch with Ana"
            XCTAssertTrue(form.canSave)
            form.beginSave()
            _ = await hosted.waitFor(seconds: 20) { _ in form.receipt?.calendar == .confirmed }
            let sent = await scenario.node.commands.compactMap(\.create)
            XCTAssertEqual(sent.map(\.title), ["Lunch with Ana"], "one create reached the Node")
            let appeared = await hosted.waitFor(seconds: 20) { $0.contains { HostedAX.identifier($0)?.hasPrefix("calendar.event.created-") == true } }
            XCTAssertTrue(appeared, "the event appears after the refresh\n" + hosted.axDump().joined(separator: "\n"))
            XCTAssertNil(form.toast, "a plain success says nothing: the event is in the week")
            try artifacts.capture(hosted, name: "created")
        }

        /// XCTest does not print a thrown Swift error's description; record it.
        private func reportingThrownStep(_ body: () async throws -> Void, file: StaticString = #filePath, line: UInt = #line) async throws {
            do { try await body() } catch {
                XCTFail("acceptance step failed: \(error)", file: file, line: line)
            }
        }

        private func weekNavigationFiltersTimezoneLayoutAndEditor() async throws {
            let scenario = try AcceptanceScenario()
            let hosted = scenario.hosted
            defer { scenario.close() }

            // Open Calendar from the rail.
            await hosted.settle(20)
            try await hosted.selectRailItem("calendar")
            let week = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.week" } }
            XCTAssertTrue(week, "Calendar week view did not open from the rail")
            try await hosted.chooseTimezone("Europe/Zurich")
            try await hosted.waitForEvent("standup")

            // Overlaps: three events on the same day render side by side with equal widths.
            let overlapping = try ["review", "planning", "design"].map { try hosted.eventFrame($0) }
            XCTAssertEqual(Set(overlapping.map { $0.minX.rounded() }).count, 3, "overlapping events share a column: \(overlapping)")
            for frame in overlapping.dropFirst() { XCTAssertEqual(frame.width, overlapping[0].width, accuracy: 1.5) }
            let threeColumnDay = try hosted.dayColumnWidth()
            XCTAssertLessThan(overlapping.map(\.maxX).max()! - overlapping.map(\.minX).min()!, threeColumnDay + 1)
            // All-day: the two-day span sits above the timed grid and covers two day columns.
            let allDay = try hosted.eventFrame("offsite")
            XCTAssertEqual(allDay.width, try hosted.dayColumnWidth() * 2 - 6, accuracy: 3)
            XCTAssertTrue(hosted.label(ofEvent: "offsite")?.contains("All day") == true)
            try artifacts.capture(hosted, name: "01-week-overlap-all-day")

            // Week navigation: next week shows only the next occurrence; previous returns.
            try await hosted.press(label: "Next week")
            try await hosted.waitForEvent("product-review-w1")
            XCTAssertNil(hosted.eventElement("review"), "last week's events stay out of the next week")
            let nextWeekRequests = await scenario.node.windowRequests
            XCTAssertTrue(nextWeekRequests.contains { $0.window.start == scenario.node.windowStart(weekOffset: 1, zone: "Europe/Zurich") && $0.window.timezone == "Europe/Zurich" })
            try await hosted.press(label: "Previous week")
            try await hosted.waitForEvent("review")

            // Filter: hiding Personal removes its event and re-lays out the overlap.
            try await hosted.toggleCalendar("Personal")
            let filtered = await hosted.waitFor { _ in hosted.eventElement("design") == nil }
            XCTAssertTrue(filtered, "hidden calendar's event is still visible")
            let twoColumns = try ["review", "planning"].map { try hosted.eventFrame($0) }
            XCTAssertEqual(Set(twoColumns.map { $0.minX.rounded() }).count, 2, "remaining overlap re-lays out in two columns: \(twoColumns)")
            XCTAssertEqual(try hosted.dayColumnWidth(), threeColumnDay, accuracy: 1, "days keep their width whatever overlaps")
            try artifacts.capture(hosted, name: "02-week-filtered-personal-hidden")
            try await hosted.toggleCalendar("Personal")
            try await hosted.waitForEvent("design")

            // Timezone: the Node is asked for the Tokyo week and events relabel in Tokyo time.
            try await hosted.chooseTimezone("Asia/Tokyo")
            // The app keeps the week containing "now" in the new zone; the Node is asked for exactly that window.
            let tokyoNowWeek = scenario.node.windowStart(containing: scenario.node.now, zone: "Asia/Tokyo")
            await hosted.settle(20)
            let tokyoRequests = await scenario.node.windowRequests
            XCTAssertTrue(tokyoRequests.contains { $0.window.timezone == "Asia/Tokyo" && $0.window.start == tokyoNowWeek }, "no Asia/Tokyo window request for \(tokyoNowWeek)")
            let fixtureWeek = scenario.node.windowStart(weekOffset: 0, zone: "Asia/Tokyo")
            if fixtureWeek != tokyoNowWeek { try await hosted.press(label: fixtureWeek < tokyoNowWeek ? "Previous week" : "Next week") }
            let tokyo = await hosted.waitFor { _ in hosted.label(ofEvent: "review")?.contains(scenario.node.clock("review", zone: "Asia/Tokyo")) == true }
            XCTAssertTrue(tokyo, "event label is not shown in Asia/Tokyo: \(hosted.label(ofEvent: "review") ?? "missing")")
            try artifacts.capture(hosted, name: "03-week-asia-tokyo")
            try await hosted.chooseTimezone("Europe/Zurich")
            try await hosted.press(identifier: "calendar.today")
            try await hosted.waitForEvent("standup")
            XCTAssertTrue(hosted.label(ofEvent: "standup")?.contains(scenario.node.clock("standup", zone: "Europe/Zurich")) == true)

            // Editor Cancel without changes: closes, nothing submitted.
            try await hosted.openEditor(event: "standup")
            try artifacts.capture(window: try XCTUnwrap(hosted.window.attachedSheet), name: "04-editor-open")
            try await hosted.press(label: "Cancel", in: hosted.window.attachedSheet)
            let closedClean = await hosted.waitFor { _ in hosted.window.attachedSheet == nil }
            XCTAssertTrue(closedClean, "unchanged editor did not close on Cancel")

            // Editor Cancel with a draft: asks, discards, nothing submitted.
            try await hosted.openEditor(event: "standup")
            try await hosted.enter("Discarded title", intoFieldLabeled: "Title")
            try await hosted.press(label: "Cancel", in: hosted.window.attachedSheet)
            try await hosted.pressAnywhere(label: "Discard draft")
            let discarded = await hosted.waitFor { _ in hosted.window.attachedSheet == nil }
            XCTAssertTrue(discarded, "discarded draft did not close the editor")
            let afterCancel = await scenario.node.commands
            XCTAssertEqual(afterCancel, [], "Cancel must never submit a command")

            // Editor Save: one edit command at the displayed revision; the week shows the durable result.
            try await hosted.openEditor(event: "standup")
            try await hosted.enter("Team check-in (Room 5)", intoFieldLabeled: "Title")
            try artifacts.capture(window: try XCTUnwrap(hosted.window.attachedSheet), name: "05-editor-draft")
            try await hosted.press(label: "Save", in: hosted.window.attachedSheet)
            let saved = await hosted.waitFor { _ in hosted.window.attachedSheet == nil && hosted.label(ofEvent: "standup")?.hasPrefix("Team check-in (Room 5),") == true }
            XCTAssertTrue(saved, "saved title is not visible: \(hosted.label(ofEvent: "standup") ?? "missing")")
            let commands = await scenario.node.commands
            XCTAssertEqual(commands.count, 1)
            let edit = try XCTUnwrap(commands.first)
            XCTAssertEqual(edit.eventID, "standup"); XCTAssertEqual(edit.connectionID, "conn-a"); XCTAssertEqual(edit.generation, 4)
            XCTAssertEqual(edit.revision, "v1"); XCTAssertEqual(edit.scope, .occurrence); XCTAssertNil(edit.response)
            XCTAssertEqual(edit.edit?.title, "Team check-in (Room 5)")
            XCTAssertEqual(edit.edit?.location, "Room 4", "unchanged fields are sent verbatim")
            XCTAssertEqual(edit.edit?.start.value, "", "an unchanged time is not rewritten")
            let durable = try await scenario.authority.receipts(operationIDs: [edit.operationID])
            XCTAssertEqual(durable.map(\.calendar), [.confirmed])
            XCTAssertEqual(durable.first?.revision, "v2")
            let stored = await scenario.node.event("standup")
            XCTAssertEqual(stored?.title, "Team check-in (Room 5)")
            try artifacts.capture(hosted, name: "06-week-after-save")
            try artifacts.writeAccessibility(hosted, name: "week-after-save")
        }

        private func invitationResponseShowInCalendarAndBackToThread() async throws {
            let scenario = try AcceptanceScenario(initialDestination: .allInboxes)
            let hosted = scenario.hosted
            defer { scenario.close() }
            let target = await scenario.node.targetOccurrence
            let invitation = await scenario.node.invitation
            let subject = AcceptanceMailbox.invitationRow.subject

            // Mail context: All Inboxes (not the launch default), a
            // 40-conversation list scrolled down, and a conversation that is not first.
            await hosted.settle(30)
            XCTAssertEqual(try hosted.selectedSidebarRowText(), "All Inboxes")
            try hosted.scrollMessageList(toRowContaining: subject)
            await hosted.settle(30)
            let listOffsetBefore = try hosted.messageListOffset()
            XCTAssertGreaterThan(listOffsetBefore, 300, "the message list is scrolled away from the top")
            let listAnchorBefore = try hosted.firstVisibleMessageSubject()
            XCTAssertNotEqual(listAnchorBefore, AcceptanceMailbox.rows[0].subject)
            try await hosted.openMessageRow(containing: subject)

            // The real reader renders the invitation card for its message.
            let card = await hosted.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.invitation.respond.accepted" } }
            XCTAssertTrue(card, "thread invitation card did not render")
            XCTAssertEqual(hosted.window.title, subject, "the selected conversation is open in the reader")
            XCTAssertEqual(hosted.texts(identifier: "calendar.invitation.status"), ["Response status: Awaiting your response"])
            XCTAssertTrue(hosted.allTexts().contains("Work"), "destination calendar is stated before responding")
            try artifacts.writeAccessibility(hosted, name: "07-thread-invitation-card")

            // Respond once; the durable receipt progresses and the card reports it truthfully.
            // The core follows a response (decision 12) and announces `calendarChanged{receipts}` (and the window, whose
            // event changed) only when a step changed; the fixture's follower does that and nothing else (R7: no blind
            // announcements, so a card that waited on anything but the announcement would stall here).
            let following = scenario.followLikeTheCore()
            defer { following.cancel() }
            try await hosted.press(identifier: "calendar.invitation.respond.accepted")
            let sent = await hosted.waitFor(seconds: 20) { _ in hosted.texts(identifier: "calendar.invitation.status") == ["Response status: Response sent"] }
            XCTAssertTrue(sent, "card status: \(hosted.texts(identifier: "calendar.invitation.status"))")
            let commands = await scenario.node.commands
            XCTAssertEqual(commands.count, 1, "exactly one response command")
            let response = try XCTUnwrap(commands.first)
            XCTAssertEqual(response.response, .accepted)
            XCTAssertEqual(response.invitationID, invitation.id)
            XCTAssertEqual(response.eventID, invitation.eventID, "responses name the invitation identity")
            XCTAssertEqual(response.revision, invitation.revision)
            XCTAssertEqual(response.connectionID, "conn-a"); XCTAssertEqual(response.generation, 4); XCTAssertEqual(response.scope, .occurrence)
            let durable = try await scenario.authority.receipts(operationIDs: [response.operationID])
            XCTAssertEqual(durable, [NodeCalendarReceipt(operationID: response.operationID, owner: .email, calendar: .confirmed, delivery: .confirmed, code: "submission_accepted", eventID: invitation.eventID, revision: "v2")])
            // The core keeps the durable ledger (decision 12); the app's shared one is the card's and the popover's.
            let ledger = CalendarResponseIntentStore.shared(for: scenario.authority)
            XCTAssertEqual(ledger[invitation.id]?.command.operationID, response.operationID, "the intent is the calendar's")
            XCTAssertEqual(ledger[invitation.id]?.receipt?.delivery, .confirmed)
            // The chosen response stays selected and inert; a different response would be a new intent.
            let acceptAgain = try XCTUnwrap(hosted.element(identifier: "calendar.invitation.respond.accepted"))
            XCTAssertFalse(HostedAX.enabled(acceptAgain), "a sent response cannot be sent again")
            _ = HostedAX.press(acceptAgain)
            await hosted.settle(20)
            let afterRepeat = await scenario.node.commands
            XCTAssertEqual(afterRepeat.map(\.response), [.accepted], "repeating Accept admits nothing new")
            try artifacts.writeAccessibility(hosted, name: "08-thread-response-sent")

            // Show the exact occurrence in Calendar. The reader's stack is lazy (a card scrolled far away isn't built,
            // so it can't be pressed there); Back to thread opens the reader afresh and must bring it down to the card,
            // which sits well below the top.
            let readerOffsetBefore: CGFloat = 0
            try await hosted.press(identifier: "calendar.invitation.show")
            let shown = await hosted.waitFor { _ in hosted.element(identifier: "calendar.backToThread") != nil && hosted.eventElement(target.id) != nil }
            XCTAssertTrue(shown, "Show in calendar did not open the occurrence's week")
            XCTAssertNil(hosted.elements().first { ["calendar.event.product-review-w1", "calendar.event.product-review-w3"].contains(HostedAX.identifier($0) ?? "") }, "only the exact occurrence's week is shown")
            let popover = await hosted.waitFor { _ in NSApp.windows.contains { $0.isVisible && String(describing: type(of: $0)).contains("Popover") } }
            XCTAssertTrue(popover, "the selected occurrence opens its details")
            let accepted = await hosted.waitFor { _ in hosted.label(ofEvent: target.id)?.hasSuffix("Accepted") == true }
            XCTAssertTrue(accepted, "calendar shows the same durable response: \(hosted.label(ofEvent: target.id) ?? "missing")")
            let occurrenceRequests = await scenario.node.windowRequests
            XCTAssertTrue(occurrenceRequests.contains { $0.window.start == scenario.node.windowStart(weekOffset: 2, zone: TimeZone.current.identifier) })
            try artifacts.capture(hosted, name: "09-calendar-exact-occurrence")
            if let popoverWindow = NSApp.windows.first(where: { $0.isVisible && String(describing: type(of: $0)).contains("Popover") }) {
                try artifacts.capture(window: popoverWindow, name: "10-calendar-occurrence-popover")
            }

            // Back to thread: same mailbox, same conversation, card scrolled into view.
            try await hosted.press(identifier: "calendar.backToThread", in: hosted.window)
            let returned = await hosted.waitFor { _ in hosted.element(identifier: "calendar.invitation.show") != nil && hosted.element(identifier: "calendar.week") == nil }
            XCTAssertTrue(returned, "Back to thread did not restore the reader")
            XCTAssertEqual(try hosted.selectedSidebarRowText(), "All Inboxes", "mailbox selection is preserved")
            XCTAssertEqual(hosted.window.title, subject, "the same conversation is open")
            XCTAssertTrue(hosted.allTexts().contains(subject), "reader shows the selected conversation")
            XCTAssertEqual(hosted.texts(identifier: "calendar.invitation.status"), ["Response status: Response sent"])
            let scrolled = await hosted.waitFor { _ in (try? hosted.readerScrollOffset()) ?? 0 > readerOffsetBefore + 200 }
            XCTAssertTrue(scrolled, "reader did not scroll back to the invitation: \((try? hosted.readerScrollOffset()) ?? -1)")
            let cardFrame = try hosted.frame(identifier: "calendar.invitation.show")
            XCTAssertTrue(try hosted.readerVisibleScreenFrame().intersects(cardFrame), "invitation card is not within the visible reader")
            try artifacts.writeAccessibility(hosted, name: "11-back-to-thread")

            // Back to the list: the same mailbox list, scroll position and selected conversation.
            try await hosted.press(label: "Back", in: hosted.window)
            let listShown = await hosted.waitFor { _ in (try? hosted.messageList()) != nil && hosted.element(identifier: "calendar.invitation.show") == nil }
            XCTAssertTrue(listShown, "Back did not return to the message list")
            let offsetRestored = await hosted.waitFor { _ in abs(((try? hosted.messageListOffset()) ?? -1_000) - listOffsetBefore) < 2 }
            XCTAssertTrue(offsetRestored, "message list scroll offset \((try? hosted.messageListOffset()) ?? -1) != \(listOffsetBefore)")
            XCTAssertEqual(try hosted.firstVisibleMessageSubject(), listAnchorBefore, "the same rows are at the top of the list")
            XCTAssertEqual(try hosted.selectedMessageSubject(), subject, "the conversation stays selected")
            XCTAssertEqual(try hosted.selectedSidebarRowText(), "All Inboxes")
            try artifacts.writeAccessibility(hosted, name: "12-back-to-list")
            let finalCommands = await scenario.node.commands
            XCTAssertEqual(finalCommands.count, 1, "navigation never re-sends a response")
        }
    }

    // MARK: Scenario

    @MainActor
    final class AcceptanceScenario {
        let node: AcceptanceCalendarNode
        let authority: TestAccountCalendar
        let appData: URL
        let hosted: AcceptanceHost
        let stores: CalendarRecordStores
        /// `conversationStores`: the session has real conversations and these records.
        init(initialDestination: PlainpostDestination = .smartInbox, conversationStores: CalendarRecordStores? = nil) throws {
            let now = AcceptanceCalendarNode.fixedNow
            node = AcceptanceCalendarNode(now: now)
            authority = TestAccountCalendar(node, accountID: "acceptance-account")
            appData = FileManager.default.temporaryDirectory.appendingPathComponent("plainpost-calendar-acceptance-" + UUID().uuidString, isDirectory: true)
            try FileManager.default.createDirectory(at: appData, withIntermediateDirectories: true)
            stores = conversationStores ?? .transient
            guard let conversationStores else {
                let root = PlainpostRootView(
                    viewModel: AcceptanceMailbox.inbox(),
                    initialDestination: initialDestination,
                    viewModelProvider: { selected in await MainActor.run { AcceptanceMailbox.inbox(selectedMessageID: selected) } },
                    calendarAuthority: authority,
                    calendarAppDataRoot: appData,
                    calendarClock: { now }
                )
                hosted = AcceptanceHost(root, size: NSSize(width: 1_440, height: 900))
                return
            }
            let session = MailSession.make(
                viewModel: AcceptanceMailbox.inbox(),
                viewModelProvider: { selected in await MainActor.run { AcceptanceMailbox.inbox(selectedMessageID: selected) } },
                accountForMessage: { _ in AcceptanceMailbox.account }
            )
            session.calendarRecordStores = conversationStores
            session.conversationMessages = { AcceptanceMailbox.messages(id: $0) }
            var inputs = PlainpostRootView.Inputs()
            inputs.calendarAuthority = authority
            inputs.calendarAppDataRoot = appData
            inputs.calendarClock = { now }
            session.mailbox.setDestination(initialDestination)
            hosted = AcceptanceHost(PlainpostRootView(session: session, inputs: inputs), size: NSSize(width: 1_440, height: 900))
        }
        /// The core's follow pass over the calendar operations still on their way (decision 12): each moves one step,
        /// and the core announces `calendarChanged{receipts}` (and the window, whose events changed) only when a step
        /// changed something. Nothing else moves a receipt (R7: no blind announcements), so a form or card that waited
        /// on anything but the announcement would stall.
        func followLikeTheCore() -> Task<Void, Never> {
            Task { [authority, node] in
                while !Task.isCancelled {
                    let changed = await node.follow()
                    if !changed.isEmpty { await authority.announceReceipts(operationIDs: changed); await authority.emit(.window) }
                    try? await Task.sleep(for: .milliseconds(250))
                }
            }
        }

        func close() {
            hosted.close()
            let authority = authority
            Task { await authority.invalidate() }
            try? FileManager.default.removeItem(at: appData)
        }
    }

    /// Readable native artifacts: window bitmaps and the hosted AX tree text.
    /// AppKit content caching does not render the mail reader's canvas
    /// material (the bitmap is blank), so reader steps record the AX tree.
    @MainActor
    final class AcceptanceArtifacts {
        let directory: URL
        init(test: String) throws {
            let base: URL
            if let configured = ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_ACCEPTANCE_ARTIFACTS"], !configured.isEmpty {
                base = URL(fileURLWithPath: configured, isDirectory: true)
            } else {
                base = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
                    .appendingPathComponent(".build/verification/calendar-acceptance", isDirectory: true)
            }
            let testName = test.components(separatedBy: " ").last?.trimmingCharacters(in: CharacterSet(charactersIn: "]")) ?? "test"
            directory = base.appendingPathComponent(testName, isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            print("Calendar acceptance artifacts: " + directory.path)
        }
        func capture(_ hosted: AcceptanceHost, name: String) throws { try capture(window: hosted.window, name: name) }
        func capture(window: NSWindow, name: String) throws {
            window.layoutIfNeeded()
            let view = try XCTUnwrap(window.contentView?.superview ?? window.contentView)
            view.layoutSubtreeIfNeeded()
            let rep = try XCTUnwrap(view.bitmapImageRepForCachingDisplay(in: view.bounds))
            view.cacheDisplay(in: view.bounds, to: rep)
            let data = try XCTUnwrap(rep.representation(using: .png, properties: [:]))
            XCTAssertGreaterThan(data.count, 10_000, "\(name) capture is empty")
            try data.write(to: directory.appendingPathComponent(name + ".png"))
        }
        func writeAccessibility(_ hosted: AcceptanceHost, name: String) throws {
            let lines = hosted.axDump().filter { !$0.hasSuffix("|  | ") }
            try (lines.joined(separator: "\n") + "\n").write(to: directory.appendingPathComponent(name + "-ax.txt"), atomically: true, encoding: .utf8)
        }
    }

    // MARK: Native host

    enum AcceptanceFailure: LocalizedError, CustomStringConvertible {
        case missing(String)
        var description: String { if case let .missing(what) = self { return "missing " + what }; return "" }
        var errorDescription: String? { description }
    }

    @MainActor
    final class AcceptanceHost {
        let window: NSWindow
        let hostingView: NSHostingView<AnyView>
        /// Whether `close()` has put the remembered calendar view back (CalendarModeTestDefaults).
        private var restoredCalendarMode = false
        init<V: View>(_ view: V, size: NSSize) {
            // A hosted calendar opens on the app's default view, not on what an earlier run left behind.
            CalendarModeTestDefaults.isolate()
            // SwiftUI publishes its hosted AX tree only for assistive clients.
            _ = NSApplication.shared.perform(NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface")
            hostingView = NSHostingView(rootView: AnyView(view.frame(width: size.width, height: size.height)))
            hostingView.frame = NSRect(origin: .zero, size: size)
            window = NSWindow(contentRect: NSRect(origin: NSPoint(x: 40, y: 40), size: size), styleMask: [.titled, .closable, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
            window.animationBehavior = .none
            window.isReleasedWhenClosed = false
            window.contentView = hostingView
            window.makeKeyAndOrderFront(nil)
            window.layoutIfNeeded()
            hostingView.layoutSubtreeIfNeeded()
        }
        func close() {
            for sheet in [window.attachedSheet].compactMap({ $0 }) { window.endSheet(sheet) }
            NSApp.windows.filter { $0.isVisible && String(describing: type(of: $0)).contains("Popover") }.forEach { $0.orderOut(nil) }
            window.orderOut(nil)
            if !restoredCalendarMode { restoredCalendarMode = true; CalendarModeTestDefaults.restore() }
        }
        func settle(_ rounds: Int = 10) async {
            for _ in 0..<rounds { try? await Task.sleep(for: .milliseconds(20)) }
            window.layoutIfNeeded()
        }
        /// One wheel event over `scroll`, as a person scrolls, and a moment for it. AppKit scrolls a window by wheel
        /// events only while the window is on screen: with the screen locked or the display asleep the clip view stays
        /// where it is, so a test that scrolls as a person does can't run there and is skipped, saying why (#16).
        func wheel(_ scroll: NSScrollView, by delta: Int32) async throws {
            let before = scroll.contentView.bounds.origin
            let event = try XCTUnwrap(CGEvent(scrollWheelEvent2Source: nil, units: .pixel, wheelCount: 1, wheel1: delta, wheel2: 0, wheel3: 0))
            scroll.scrollWheel(with: try XCTUnwrap(NSEvent(cgEvent: event)))
            await settle(2)
            if scroll.contentView.bounds.origin == before, !window.occlusionState.contains(.visible) {
                throw XCTSkip("The window isn't on screen (the screen is locked or the display asleep), and AppKit doesn't scroll it by wheel events then.")
            }
        }
        func waitFor(seconds: Double = 8, _ condition: ([NSObject]) -> Bool) async -> Bool {
            let deadline = Date().addingTimeInterval(seconds)
            while Date() < deadline {
                if condition(elements()) { return true }
                await settle(3)
            }
            return condition(elements())
        }

        // Native views and accessibility

        func views(in root: NSView? = nil) -> [NSView] {
            let roots = root.map { [$0] } ?? visibleWindows().compactMap { $0.contentView?.superview ?? $0.contentView }
            return roots.flatMap { base in base.subviews.flatMap { [$0] + views(in: $0) } }
        }
        func visibleWindows() -> [NSWindow] {
            [window] + NSApp.windows.filter { $0 !== window && $0.isVisible && ($0.sheetParent === window || $0.sheetParent?.sheetParent === window || String(describing: type(of: $0)).contains("Popover")) }
        }
        func elements(in target: NSWindow? = nil) -> [NSObject] { (target.map { [$0] } ?? visibleWindows()).flatMap { HostedAX.elements($0) } }
        func axDump() -> [String] {
            elements().map { element in
                [HostedAX.role(element) ?? "?", HostedAX.identifier(element) ?? "", HostedAX.texts(element).joined(separator: " / ")].joined(separator: " | ")
            }
        }
        func allTexts() -> [String] { elements().flatMap(HostedAX.texts) }
        func element(identifier: String, in target: NSWindow? = nil) -> NSObject? { elements(in: target).first { HostedAX.identifier($0) == identifier } }
        func texts(identifier: String) -> [String] { elements().filter { HostedAX.identifier($0) == identifier }.flatMap(HostedAX.texts) }
        func frame(identifier: String) throws -> NSRect {
            guard let element = element(identifier: identifier), let frame = HostedAX.frame(element) else { throw AcceptanceFailure.missing(identifier) }
            return frame
        }
        func press(identifier: String, in target: NSWindow? = nil) async throws {
            guard let element = element(identifier: identifier, in: target) else { throw AcceptanceFailure.missing(identifier + "\n" + axDump().joined(separator: "\n")) }
            XCTAssertTrue(HostedAX.enabled(element), identifier + " is disabled")
            _ = HostedAX.press(element)
            await settle()
        }
        func press(label: String, in target: NSWindow? = nil) async throws {
            guard let element = elements(in: target).first(where: { HostedAX.role($0) == "AXButton" && HostedAX.texts($0).contains(label) }) else {
                throw AcceptanceFailure.missing("button " + label + "\n" + axDump().joined(separator: "\n"))
            }
            XCTAssertTrue(HostedAX.enabled(element), label + " is disabled")
            _ = HostedAX.press(element)
            await settle()
        }
        func pressAnywhere(label: String) async throws {
            let found = await waitFor { elements in elements.contains { HostedAX.role($0) == "AXButton" && HostedAX.texts($0).contains(label) } }
            guard found else { throw AcceptanceFailure.missing("button " + label) }
            try await press(label: label)
        }

        // Shell: the rail and the drawer

        private func rowText(_ outline: NSTableView, _ row: Int) -> [String] {
            outline.view(atColumn: 0, row: row, makeIfNecessary: true).map { HostedAX.elements($0).flatMap(HostedAX.texts) } ?? []
        }
        /// Presses a rail item ("calendar", "mail"), as a click does.
        func selectRailItem(_ item: String) async throws {
            let identifier = "shell.rail." + item
            let found = await waitFor { $0.contains { HostedAX.identifier($0) == identifier } }
            guard found else { throw AcceptanceFailure.missing("rail item " + identifier + "\n" + axDump().joined(separator: "\n")) }
            try await press(identifier: identifier)
            await settle(20)
            let selected = element(identifier: identifier).map(HostedAX.selected) ?? false
            XCTAssertTrue(selected, "rail item " + item + " is not selected after pressing it")
        }
        /// The drawer row that is selected, by its title ("Personal"). The row reads its title
        /// then its count ("Personal, 4").
        func selectedSidebarRowText() throws -> String? {
            let rows = elements().filter { HostedAX.identifier($0).map { $0.hasPrefix("mailboxes.row.") || $0.hasPrefix("mailboxes.folder.") } == true }
            guard !rows.isEmpty else { throw AcceptanceFailure.missing("drawer rows\n" + axDump().joined(separator: "\n")) }
            return rows.first(where: HostedAX.selected)
                .flatMap { HostedAX.texts($0).first?.components(separatedBy: ", ").first }
        }
        /// Sends Down (125), Up (126) or Return (36) to the window.
        private func key(_ code: UInt16) {
            let characters = code == 36 ? "\r" : String(Character(UnicodeScalar(code == 125 ? 0xF701 : 0xF700)!))
            for type in [NSEvent.EventType.keyDown, .keyUp] {
                let event = NSEvent.keyEvent(with: type, location: .zero, modifierFlags: code == 36 ? [] : [.numericPad, .function], timestamp: 0, windowNumber: window.windowNumber, context: nil, characters: characters, charactersIgnoringModifiers: characters, isARepeat: false, keyCode: code)!
                window.sendEvent(event)
            }
        }

        // Message list

        /// The mail list's table (the Mac list is an AppKit table; the sidebar is an outline).
        func messageList() throws -> NSTableView {
            let outlines = views(in: hostingView).compactMap { $0 as? NSTableView }.filter { !($0 is NSOutlineView) }
            guard let list = outlines.first(where: { outline in (0..<outline.numberOfRows).contains { rowText(outline, $0).contains { $0.contains(AcceptanceMailbox.rows[0].subject) } } }) else {
                throw AcceptanceFailure.missing("message list; tables: " + outlines.map { "\(type(of: $0)) rows=\($0.numberOfRows) first=\($0.numberOfRows > 0 ? rowText($0, 0) : [])" }.joined(separator: "; "))
            }
            return list
        }
        func rowTexts(_ outline: NSTableView, _ row: Int) -> [String] { rowText(outline, row) }
        func messageRowIndex(containing subject: String) throws -> Int {
            let list = try messageList()
            guard let row = (0..<list.numberOfRows).first(where: { rowText(list, $0).contains { $0.contains(subject) } }) else { throw AcceptanceFailure.missing("message row " + subject) }
            return row
        }
        /// Scrolls the native list so the row sits in the lower half of the viewport, away from the top.
        func scrollMessageList(toRowContaining subject: String) throws {
            let list = try messageList()
            let row = try messageRowIndex(containing: subject)
            guard let scrollView = list.enclosingScrollView else { throw AcceptanceFailure.missing("message list scroll view") }
            let rect = list.rect(ofRow: row)
            let y = max(0, rect.midY - scrollView.contentView.bounds.height * 0.6)
            scrollView.contentView.scroll(to: NSPoint(x: scrollView.contentView.bounds.origin.x, y: y))
            scrollView.reflectScrolledClipView(scrollView.contentView)
        }
        func firstVisibleMessageSubject() throws -> String? {
            let list = try messageList()
            let visible = list.rows(in: list.visibleRect)
            return (visible.location..<(visible.location + visible.length)).lazy
                .filter { list.rect(ofRow: $0).minY >= list.visibleRect.minY - 1 }
                .compactMap { self.rowText(list, $0).first(where: { $0.hasPrefix("Nadia Rieben, ") }) }
                .first.map { String($0.dropFirst("Nadia Rieben, ".count)) }
        }
        func selectedMessageSubject() throws -> String? {
            let list = try messageList()
            guard list.selectedRow >= 0, let text = rowText(list, list.selectedRow).first(where: { $0.hasPrefix("Nadia Rieben, ") }) else { return nil }
            return String(text.dropFirst("Nadia Rieben, ".count))
        }
        func messageListOffset() throws -> CGFloat {
            guard let scrollView = try messageList().enclosingScrollView else { throw AcceptanceFailure.missing("message list scroll view") }
            return scrollView.contentView.bounds.origin.y
        }
        /// Selects the row in the native list and opens it with Return, as a
        /// keyboard user does. A synthesized click is not used: AppKit drops it
        /// when the window cannot become key (as while the screen is locked),
        /// which would make the step depend on the machine's session state
        /// rather than on the app.
        func openMessageRow(containing subject: String) async throws {
            let list = try messageList()
            let row = try messageRowIndex(containing: subject)
            guard list.rowView(atRow: row, makeIfNecessary: false) != nil else { throw AcceptanceFailure.missing("visible row " + subject) }
            window.makeKeyAndOrderFront(nil)
            XCTAssertTrue(window.makeFirstResponder(list))
            list.selectRowIndexes(IndexSet(integer: row), byExtendingSelection: false)
            await settle(3)
            XCTAssertEqual(list.selectedRow, row, "the list did not select " + subject)
            key(36)
            await settle(20)
        }

        // Calendar controls

        func eventElement(_ id: String) -> NSObject? { elements(in: window).first { HostedAX.identifier($0) == "calendar.event." + id } }
        func label(ofEvent id: String) -> String? { eventElement(id).flatMap(HostedAX.label) }
        func eventFrame(_ id: String) throws -> NSRect {
            guard let element = eventElement(id), let frame = HostedAX.frame(element) else { throw AcceptanceFailure.missing("event " + id) }
            return frame
        }
        func waitForEvent(_ id: String) async throws {
            let found = await waitFor { _ in eventElement(id) != nil }
            if !found { throw AcceptanceFailure.missing("event " + id + "\n" + axDump().filter { $0.contains("calendar.") }.joined(separator: "\n")) }
        }
        func dayColumnWidth() throws -> CGFloat {
            // The day's name in the reader's words: "Thursday, November 5" or "Thursday, 5 November".
            let pattern = try NSRegularExpression(pattern: "^[A-Z][a-z]+day, ([A-Z][a-z]+ [0-9]+|[0-9]+ [A-Z][a-z]+)$")
            let headers = elements(in: window).filter { element in
                HostedAX.texts(element).contains { pattern.firstMatch(in: $0, range: NSRange($0.startIndex..., in: $0)) != nil }
            }.compactMap(HostedAX.frame).sorted { $0.midX < $1.midX }
            guard headers.count == 7, let first = headers.first, let last = headers.last else { throw AcceptanceFailure.missing("seven day headers \(headers)") }
            return (last.midX - first.midX) / 6
        }
        /// Chooses a pop-up (SwiftUI `Picker`) item. Before macOS 27 SwiftUI
        /// backs the picker with an `NSPopUpButton`; from macOS 27 it draws its
        /// own control, exposed only as an `AXPopUpButton` whose menu exists
        /// only while it tracks, so the item is chosen from the tracked menu.
        /// The calendar's time zone and calendars sit in one popover behind the toolbar's
        /// Calendars glyph: opens it, runs `body`, and closes it again.
        func inCalendarOptions(_ body: () async throws -> Void) async throws {
            try await press(identifier: "calendar.calendars")
            let opened = await waitFor { elements in elements.contains { HostedAX.identifier($0) == "calendar.timezone" } }
            guard opened else { throw AcceptanceFailure.missing("calendar options popover\n" + axDump().joined(separator: "\n")) }
            try await body()
            try await press(identifier: "calendar.calendars")
            await settle(10)
        }
        func chooseTimezone(_ zone: String) async throws {
            try await inCalendarOptions { try await choose(zone, inPopUpContaining: "Asia/Tokyo") }
        }
        func toggleCalendar(_ name: String) async throws {
            try await inCalendarOptions {
                guard let box = elements().first(where: { HostedAX.role($0) == "AXCheckBox" && HostedAX.texts($0).contains(name) }) else {
                    throw AcceptanceFailure.missing("calendar checkbox " + name + "\n" + axDump().joined(separator: "\n"))
                }
                _ = HostedAX.press(box)
                await settle(20)
            }
        }
        func choose(_ title: String, inPopUpContaining marker: String) async throws {
            // Popovers too: the calendar's time zone picker sits in one.
            if let popup = views().compactMap({ $0 as? NSPopUpButton }).first(where: { !$0.pullsDown && $0.itemTitles.contains(marker) }),
               let menu = popup.menu {
                let index = popup.indexOfItem(withTitle: title)
                guard index >= 0 else { throw AcceptanceFailure.missing("pop-up item " + title) }
                menu.performActionForItem(at: index)
                await settle(20)
                XCTAssertEqual(popup.titleOfSelectedItem, title)
                return
            }
            var seen: [[String]] = []
            for element in elements() where HostedAX.role(element) == "AXPopUpButton" {
                let tracked = await chooseInTrackedMenu(title, when: { $0.contains(marker) }, opening: { _ = HostedAX.press(element) })
                seen.append(tracked.titles)
                guard tracked.titles.contains(marker) else { continue }
                guard tracked.chosen else { throw AcceptanceFailure.missing("pop-up item " + title) }
                await settle(20)
                let selected = elements().contains { HostedAX.role($0) == "AXPopUpButton" && HostedAX.texts($0).contains(title) }
                XCTAssertTrue(selected, "pop-up does not show \(title)")
                return
            }
            throw AcceptanceFailure.missing("pop-up with \(marker) among \(seen.map { $0.prefix(3) })")
        }
        /// Clicks a SwiftUI menu button (SwiftUI builds the NSMenu only while it
        /// tracks), chooses the item while the menu is open, and ends tracking.
        /// Before macOS 27 the button is a pull-down `NSPopUpButton`; from
        /// macOS 27 SwiftUI draws it itself as an `AXMenuButton` that carries
        /// its identifier but not its label.
        func toggleMenuItem(_ title: String, inMenu label: String, identifier: String) async throws {
            let open: () -> Void
            if let popup = views(in: hostingView).compactMap({ $0 as? NSPopUpButton }).first(where: { $0.pullsDown && HostedAX.texts($0).contains(label) }) {
                open = { popup.performClick(nil) }
            } else if let button = elements(in: window).first(where: { HostedAX.role($0) == "AXMenuButton" && (HostedAX.identifier($0) == identifier || HostedAX.texts($0).contains(label)) }) {
                open = { _ = HostedAX.press(button) }
            } else {
                throw AcceptanceFailure.missing("menu " + label)
            }
            let tracked = await chooseInTrackedMenu(title, when: { _ in true }, opening: open)
            guard tracked.chosen else { throw AcceptanceFailure.missing("menu item \(title) in \(tracked.titles)") }
            await settle(20)
        }
        /// Opens a menu and, while it tracks, records its items and, if `when`
        /// accepts them, performs the item titled `title`; then ends tracking.
        /// The item is performed inside tracking because a SwiftUI-drawn menu
        /// is torn down once tracking ends.
        private func chooseInTrackedMenu(_ title: String, when accept: @escaping ([String]) -> Bool, opening open: () -> Void) async -> (titles: [String], chosen: Bool) {
            final class Tracking: @unchecked Sendable { var titles: [String] = []; var chosen = false }
            let tracking = Tracking()
            let observer = NotificationCenter.default.addObserver(forName: NSMenu.didBeginTrackingNotification, object: nil, queue: nil) { note in
                guard let menu = note.object as? NSMenu else { return }
                CFRunLoopPerformBlock(CFRunLoopGetMain(), CFRunLoopMode.commonModes.rawValue) {
                    let titles = menu.items.map(\.title)
                    tracking.titles = titles
                    menu.cancelTrackingWithoutAnimation()
                    if accept(titles), let index = titles.firstIndex(of: title) {
                        menu.performActionForItem(at: index)
                        tracking.chosen = true
                    }
                }
                CFRunLoopWakeUp(CFRunLoopGetMain())
            }
            defer { NotificationCenter.default.removeObserver(observer) }
            open()
            // A SwiftUI-drawn control starts tracking on a later run-loop turn.
            for _ in 0..<50 where tracking.titles.isEmpty { await settle(1) }
            return (tracking.titles, tracking.chosen)
        }
        func openEditor(event id: String) async throws {
            guard let element = eventElement(id) else { throw AcceptanceFailure.missing("event " + id) }
            _ = HostedAX.press(element)
            let popover = await waitFor { elements in elements.contains { HostedAX.role($0) == "AXButton" && HostedAX.texts($0).contains("Edit event") } }
            guard popover else { throw AcceptanceFailure.missing("Edit event in popover\n" + axDump().joined(separator: "\n")) }
            try await press(label: "Edit event")
            let sheet = await waitFor { _ in window.attachedSheet != nil }
            guard sheet else { throw AcceptanceFailure.missing("editor sheet") }
            await settle(10)
        }
        /// Types into the editor field that follows its visible label, through the field editor.
        func enter(_ text: String, intoFieldLabeled label: String) async throws {
            guard let sheet = window.attachedSheet else { throw AcceptanceFailure.missing("editor sheet") }
            let sheetElements = elements(in: sheet)
            guard let labelIndex = sheetElements.firstIndex(where: { HostedAX.role($0) == "AXStaticText" && HostedAX.texts($0) == [label] }),
                  let field = (sheetElements[labelIndex...].first(where: { HostedAX.role($0) == "AXTextField" }) as? NSCell)?.controlView as? NSTextField else {
                throw AcceptanceFailure.missing("text field " + label)
            }
            sheet.makeKeyAndOrderFront(nil)
            XCTAssertTrue(sheet.makeFirstResponder(field))
            guard let editor = field.currentEditor() as? NSTextView else { throw AcceptanceFailure.missing("field editor for " + label) }
            editor.selectAll(nil)
            editor.insertText(text, replacementRange: editor.selectedRange())
            await settle(10)
            XCTAssertEqual(field.stringValue, text)
        }

        // Reader scrolling

        /// The reader's scroll view: the one holding the invitation card, else (the reader's stack is lazy, so the card
        /// scrolled away may not be built) the one holding a message's header.
        private func readerScrollView() throws -> NSScrollView {
            guard let anchor = element(identifier: "calendar.invitation.show", in: window)
                    ?? element(identifier: "conversation.message.sender", in: window),
                  let target = HostedAX.frame(anchor) else { throw AcceptanceFailure.missing("invitation card") }
            let scrollViews = views(in: hostingView).compactMap { $0 as? NSScrollView }.filter { view in
                guard view.window === window, let document = view.documentView else { return false }
                let screen = window.convertToScreen(document.convert(document.bounds, to: nil))
                return screen.contains(NSPoint(x: target.midX, y: target.midY))
            }
            guard let scrollView = scrollViews.min(by: { ($0.documentView?.bounds.height ?? 0) < ($1.documentView?.bounds.height ?? 0) }) else { throw AcceptanceFailure.missing("reader scroll view") }
            return scrollView
        }
        /// Distance scrolled down from the top of the reader.
        func readerScrollOffset() throws -> CGFloat {
            let scrollView = try readerScrollView()
            let origin = scrollView.contentView.bounds.origin.y
            return scrollView.documentView?.isFlipped == true ? origin : max(0, (scrollView.documentView?.bounds.height ?? 0) - scrollView.contentView.bounds.height - origin)
        }
        func readerVisibleScreenFrame() throws -> NSRect {
            let scrollView = try readerScrollView()
            return window.convertToScreen(scrollView.convert(scrollView.bounds, to: nil))
        }
    }

    extension HostedAX {
        /// Whether the element carries the selected trait, as a selected drawer row or rail item does.
        static func selected(_ object: NSObject) -> Bool {
            if let element = object as? any NSAccessibilityProtocol { return element.isAccessibilitySelected() }
            let selector = NSSelectorFromString("isAccessibilitySelected")
            guard object.responds(to: selector) else { return false }
            typealias Getter = @convention(c) (NSObject, Selector) -> Bool
            return unsafeBitCast(object.method(for: selector), to: Getter.self)(object, selector)
        }
        static func frame(_ object: NSObject) -> NSRect? {
            if let element = object as? any NSAccessibilityProtocol { return element.accessibilityFrame() }
            let selector = NSSelectorFromString("accessibilityFrame")
            guard object.responds(to: selector) else { return nil }
            typealias Getter = @convention(c) (NSObject, Selector) -> NSRect
            return unsafeBitCast(object.method(for: selector), to: Getter.self)(object, selector)
        }
    }

    // MARK: Mailbox fixture

    /// Forty Personal conversations with unique subjects. Only the invitation
    /// conversation (not first, lower in the list) contains the invitation
    /// message; each conversation's reader thread is resolved by the selected
    /// message through the root view's model provider, as in the app.
    enum AcceptanceMailbox {
        static let invitationMessageID = "calendar-invitation"
        static let invitationRowIndex = 24
        static let rows: [MessageRowModel] = (0..<40).map { index in
            let id = index == invitationRowIndex ? "thread-roadmap" : String(format: "thread-%02d", index)
            let subject = index == invitationRowIndex ? "Quarterly roadmap review" : String(format: "Personal note %02d", index)
            return MessageRowModel(
                id: id, sender: "Nadia Rieben", subject: subject, preview: "Conversation \(index)", category: .personal, categoryLabel: "Personal",
                smartPriority: .normal, requiresAction: false, smartConfidence: 0.9, isUnread: false, isPinned: false, dateLabel: "Jul \(index % 28 + 1)",
                sentAt: Date(timeIntervalSince1970: 1_784_000_000 - Double(index) * 3_600), actions: MessageRowActionModel.defaultActions(isUnread: false), threadMessageCount: 1)
        }
        static var invitationRow: MessageRowModel { rows[invitationRowIndex] }
        static let account = Account(id: AccountID("mine"), displayName: "Me", email: EmailAddress("me@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")

        /// A conversation with the user in it, for B.
        static func messages(id: String) -> [MessageSummary] {
            guard let row = rows.first(where: { $0.id == id }) else { return [] }
            return [MessageSummary(
                id: MessageID(id), threadID: ThreadID(id), from: EmailAddress("nadia@example.test"), subject: "Re: " + row.subject, preview: "",
                smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "Private words", sentAt: row.sentAt,
                rfcMessageID: "<\(id)@example.test>", to: [EmailAddress("ME@example.test"), EmailAddress("omar@example.test")], cc: []
            )]
        }

        static func thread(selectedMessageID: String?) -> ThreadDetailModel {
            guard let row = rows.first(where: { $0.id == selectedMessageID }) else {
                return ThreadDetailModel(subject: "No conversation selected", participants: [], summaryStatus: "Not summarized", actionItems: [], availableActions: [])
            }
            guard row.id == invitationRow.id else {
                return ThreadDetailModel(
                    subject: row.subject, participants: [row.sender], summaryStatus: "Not summarized", actionItems: [], availableActions: ["Reply", "Archive"],
                    messages: [ThreadMessageModel(id: row.id, sender: "nadia@example.test", senderDisplayName: row.sender, dateLabel: row.dateLabel, body: .plainText("Note \(row.subject)."))])
            }
            // Long and read, so the invitation sits well below the fold and the reader lands on it,
            // the newest (`ConversationOpenPolicy.landingMessageID`).
            let filler = (1...5).map { index in
                let message = ThreadMessageModel(
                    id: "roadmap-\(index)", sender: "nadia@example.test", senderDisplayName: "Nadia Rieben", dateLabel: "Jul \(10 + index)",
                    body: .plainText((1...40).map { "Agenda note \(index).\($0): keep the roadmap review focused on shipped outcomes." }.joined(separator: "\n")))
                return message
            }
            let invitation = ThreadMessageModel(
                id: invitationMessageID, sender: "anna@example.test", senderDisplayName: "Anna Organizer", dateLabel: "8:20 AM",
                body: .plainText("You are invited to the weekly product review."))
            return ThreadDetailModel(
                subject: row.subject, participants: ["Anna Organizer", "Nadia Rieben"], summaryStatus: "Not summarized",
                actionItems: [], availableActions: ["Reply", "Archive"], messages: filler + [invitation])
        }

        @MainActor static func inbox(selectedMessageID: String? = nil) -> InboxViewModel {
            let preview = InboxViewModel.designPreview()
            return InboxViewModel(
                chrome: preview.chrome, sidebarItems: preview.sidebarItems, classicRows: rows,
                selectedThread: thread(selectedMessageID: selectedMessageID), aiIndexStatus: preview.aiIndexStatus, accountIdentity: preview.accountIdentity)
        }
    }

    // MARK: Fixture Sync Node

    /// Serves the calendar with durable per-operation receipts behind a `TestAccountCalendar`, so the app's real
    /// models and views run unchanged.
    actor AcceptanceCalendarNode: CalendarServing {
        static let zone = TimeZone(identifier: "Europe/Zurich")!
        nonisolated let now: Date
        /// The scenarios' now, for the app's week and the fixture alike: a Wednesday at 10:00 in
        /// Zurich. The week opens its hours on now, so on the wall clock a night run scrolled the
        /// afternoon's events out of view and their popover never showed.
        static let fixedNow = ISO8601DateFormatter().date(from: "2026-09-16T08:00:00Z")!
        private(set) var windowRequests: [NodeCalendarWindowRequest] = []
        private(set) var commands: [NodeCalendarCommand] = []
        private(set) var receiptReads = 0
        private var receipts: [String: NodeCalendarReceipt] = [:]
        private var receiptProgress: [String: Int] = [:]
        private var events: [String: NodeCalendarEvent] = [:]

        /// Fixed events sit mid-week in the Europe/Zurich week containing `now`
        /// (in the display locale's first weekday), so layouts never clip at a
        /// week boundary; the invitation series recurs weekly after it.
        init(now: Date) {
            self.now = now
            var calendar = Calendar.current
            calendar.timeZone = Self.zone
            let weekStart = CalendarWeekLayout.interval(containing: now, calendar: calendar)!.start
            func at(_ day: Int, _ hour: Int, _ minute: Int = 0) -> Date {
                let midnight = calendar.date(byAdding: .day, value: day, to: weekStart)!
                return calendar.date(bySettingHour: hour, minute: minute, second: 0, of: midnight)!
            }
            var all: [NodeCalendarEvent] = [
                Self.event("review", "Product review prep", "work", at(2, 9), at(2, 11, 30)),
                Self.event("planning", "Weekly planning", "work", at(2, 9, 30), at(2, 11)),
                Self.event("design", "Design discussion", "personal", at(2, 10), at(2, 12), response: .needsAction),
                Self.allDay("offsite", "Team offsite", "work", at(2, 0), at(4, 0)),
                Self.event("standup", "Team check-in", "work", at(2, 14), at(2, 14, 30), editable: true),
            ]
            for week in 1...3 {
                var occurrence = Self.event("product-review-w\(week)", "Product review", "work", at(7 * week + 3, 15), at(7 * week + 3, 15, 45), response: .needsAction)
                occurrence.recurring = true
                occurrence.recurrenceID = Self.utc(at(7 * week + 3, 15))
                occurrence.messageID = AcceptanceMailbox.invitationMessageID
                occurrence.threadID = "thread-product-review"
                all.append(occurrence)
            }
            events = Dictionary(uniqueKeysWithValues: all.map { ($0.id, $0) })
            initial = events
        }
        private let initial: [String: NodeCalendarEvent]

        /// The window start the app requests for the week `weekOffset` weeks after the fixture week, in `zone`.
        nonisolated func windowStart(weekOffset: Int, zone: String) -> String {
            var calendar = Calendar.current
            calendar.timeZone = TimeZone(identifier: zone)!
            let anchor = Self.instant(initial["review"]!.start)!.addingTimeInterval(TimeInterval(weekOffset * 7 * 86_400))
            return ISO8601DateFormatter().string(from: CalendarWeekLayout.interval(containing: anchor, calendar: calendar)!.start)
        }
        nonisolated func windowStart(containing date: Date, zone: String) -> String {
            var calendar = Calendar.current
            calendar.timeZone = TimeZone(identifier: zone)!
            return ISO8601DateFormatter().string(from: CalendarWeekLayout.interval(containing: date, calendar: calendar)!.start)
        }
        /// An event's start wall-clock time as the week view labels it in `zone`.
        nonisolated func clock(_ id: String, zone: String) -> String {
            let formatter = DateFormatter()
            formatter.locale = Locale(identifier: "en_US"); formatter.timeZone = TimeZone(identifier: zone)
            formatter.dateFormat = "EEEE, MMMM d, HH:mm"
            return formatter.string(from: Self.instant(initial[id]!.start)!)
        }

        static let connection = NodeCalendarConnection(
            id: "conn-a", generation: 4, kind: .caldav, sendingMailbox: "mailbox-a", attendeeAddress: "me@example.test", delivery: .email, enabled: true,
            calendars: [
                .init(id: "work", name: "Work", color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: false),
                .init(id: "personal", name: "Personal", color: "#488A78", timezone: "Europe/Zurich", writable: true, scheduling: false),
            ])

        var targetOccurrence: NodeCalendarEvent { events["product-review-w2"]! }
        var invitation: NodeCalendarInvitation {
            let target = targetOccurrence
            return .init(
                id: "invitation-product-review-w2", eventID: "identity-product-review-w2", messageID: AcceptanceMailbox.invitationMessageID,
                uid: "uid-product-review", organizer: "anna@example.test", attendeeAddress: "me@example.test", recurrenceID: target.recurrenceID,
                method: "REQUEST", revision: "invitation-r1", state: .actionable, sequence: 2, stamp: "20260913T080000Z",
                title: target.title, location: target.location, start: target.start, end: target.end, meetingURL: nil, calendarEventID: target.id)
        }
        func event(_ id: String) -> NodeCalendarEvent? { events[id] }

        func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.caldav], enabled: true) }
        func connections() async throws -> [NodeCalendarConnection] { [Self.connection] }
        func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
        func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
        func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
            windowRequests.append(request)
            let formatter = ISO8601DateFormatter()
            guard let start = formatter.date(from: request.window.start), let end = formatter.date(from: request.window.end) else { throw NodeCalendarError.invalidResponse }
            let visible = events.values.filter { event in
                guard let from = Self.instant(event.start), let to = Self.instant(event.end) else { return false }
                return from < end && to > start
            }.sorted { $0.id < $1.id }
            return NodeCalendarWindowSnapshot(events: visible, window: request.window, coverage: "complete", refreshedAt: formatter.string(from: now), failures: [:], nextCursor: "")
        }
        func event(id: String) async throws -> NodeCalendarEvent {
            guard let event = events[id] else { throw NodeCalendarError.conflict }
            return event
        }
        func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] {
            messageIDs.contains(AcceptanceMailbox.invitationMessageID) ? [invitation] : []
        }
        func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { admit(command) }
        /// The durable receipts, as they stand: a create or a response moves only through `follow`, as the core's
        /// follow pass moves it. An operation the fixture never admitted throws `unknownOperation` (the Node's answer),
        /// rather than being listed as unknown.
        func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
            receiptReads += 1
            guard operationIDs.allSatisfy({ receipts[$0] != nil }) else { throw NodeCalendarError.unknownOperation }
            return operationIDs.map { receipts[$0]! }
        }

        /// The core's follow pass over the creates and responses still on their way: each moves one step; answers the
        /// operations whose receipt changed (what the core announces as `calendarChanged{receipts}`).
        func follow() -> [String] {
            var changed: [String] = []
            for command in commands where command.create != nil || command.response != nil {
                let id = command.operationID
                let before = receipts[id]
                let finished = command.create != nil ? before?.calendar == .confirmed : before?.delivery == .confirmed
                guard !finished, advance(id) != before else { continue }
                changed.append(id)
            }
            return changed
        }

        /// Edits confirm at admission (provider write, no delivery). Creates and
        /// responses are admitted pending and progress one durable phase per `follow`.
        private func admit(_ command: NodeCalendarCommand) -> NodeCalendarReceipt {
            if let existing = receipts[command.operationID] { return existing }
            commands.append(command)
            if command.create != nil {
                let receipt = NodeCalendarReceipt(operationID: command.operationID, owner: .email, calendar: .pending, delivery: .notNeeded, code: "", eventID: "created-" + command.operationID, revision: "")
                receipts[command.operationID] = receipt
                return receipt
            }
            if let edit = command.edit, var event = events[command.eventID], event.revision == command.revision {
                event.title = edit.title; event.location = edit.location; event.notes = edit.notes
                if !edit.start.value.isEmpty { event.start = edit.start; event.end = edit.end }
                event.revision = "v\(Int(event.revision.dropFirst()).map { $0 + 1 } ?? 2)"; event.sequence += 1
                events[event.id] = event
                let receipt = NodeCalendarReceipt(operationID: command.operationID, owner: .email, calendar: .confirmed, delivery: .notNeeded, code: "", eventID: event.id, revision: event.revision)
                receipts[command.operationID] = receipt
                return receipt
            }
            let receipt = NodeCalendarReceipt(operationID: command.operationID, owner: .email, calendar: .pending, delivery: .pending, code: "", eventID: command.eventID, revision: command.revision)
            receipts[command.operationID] = receipt
            return receipt
        }

        private func advance(_ id: String) -> NodeCalendarReceipt {
            if let create = commands.first(where: { $0.operationID == id })?.create, var receipt = receipts[id] {
                receipt.calendar = .confirmed; receipt.revision = "v1"
                receipts[id] = receipt
                let eventID = receipt.eventID
                var event = Self.event(eventID, create.title, create.calendarID, now, now)
                event.start = create.start; event.end = create.end
                events[eventID] = event
                return receipt
            }
            guard var receipt = receipts[id], let command = commands.first(where: { $0.operationID == id }), let response = command.response else { return receipts[id]! }
            let step = (receiptProgress[id] ?? 0) + 1
            receiptProgress[id] = step
            if step == 1, receipt.calendar == .pending {
                receipt.calendar = .confirmed; receipt.delivery = .inFlight
                let target = invitation.calendarEventID ?? ""
                if var event = events[target] {
                    event.response = response; event.revision = "v2"
                    events[target] = event
                    receipt.revision = event.revision
                }
            } else if step >= 2, receipt.delivery == .inFlight {
                receipt.delivery = .confirmed; receipt.code = "submission_accepted"
            }
            receipts[id] = receipt
            return receipt
        }

        static func utc(_ date: Date) -> String { ISO8601DateFormatter().string(from: date) }
        static func local(_ date: Date) -> String {
            let formatter = DateFormatter()
            formatter.locale = Locale(identifier: "en_US_POSIX"); formatter.timeZone = zone
            formatter.dateFormat = "yyyy-MM-dd'T'HH:mm:ssXXX"
            return formatter.string(from: date)
        }
        static func day(_ date: Date) -> String {
            let formatter = DateFormatter()
            formatter.locale = Locale(identifier: "en_US_POSIX"); formatter.timeZone = zone
            formatter.dateFormat = "yyyy-MM-dd"
            return formatter.string(from: date)
        }
        static func instant(_ time: NodeCalendarTime) -> Date? {
            var calendar = Calendar(identifier: .gregorian)
            calendar.timeZone = zone
            return CalendarTimes.instant(time, calendar: calendar)
        }
        static func event(_ id: String, _ title: String, _ calendarID: String, _ start: Date, _ end: Date, response: NodeCalendarParticipation = .accepted, editable: Bool = false) -> NodeCalendarEvent {
            .init(
                id: id, connectionID: "conn-a", calendarID: calendarID, recurrenceID: "", organizer: "anna@example.test", revision: "v1", sequence: 1, stamp: "",
                title: title, location: "Room 4", notes: "", start: .init(kind: .dateTime, value: local(start), timezone: zone.identifier),
                end: .init(kind: .dateTime, value: local(end), timezone: zone.identifier), recurring: false, cancelled: false, attendeeAddress: "me@example.test",
                response: response, canEditOccurrence: editable, canEditSeries: false, canRespond: true, disabledReason: editable ? "" : "Only the organizer can edit this event.",
                threadID: "", messageID: "", providerLink: "")
        }
        static func allDay(_ id: String, _ title: String, _ calendarID: String, _ start: Date, _ end: Date) -> NodeCalendarEvent {
            var event = event(id, title, calendarID, start, end)
            event.start = .init(kind: .date, value: day(start), timezone: zone.identifier)
            event.end = .init(kind: .date, value: day(end), timezone: zone.identifier)
            return event
        }
    }
#endif
