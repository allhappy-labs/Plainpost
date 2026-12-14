@testable import PlainpostUI
import XCTest

/// The pieces both apps' onboarding draws from: the tour recap (a card over the Mac's mail, the
/// iPhone tutorial's last page), the Devices page's per-device copy and links.
@MainActor
final class OnboardingSharedPartsTests: XCTestCase {
    func testKeyboardRecapIsTheMacCard() {
        let recap = TutorialRecap.keyboard([(keys: "E", title: "Done"), (keys: "⌘K", title: "Everything else")])
        XCTAssertEqual(recap.style, .card)
        XCTAssertEqual(recap.title, "You're set")
        XCTAssertEqual(recap.rows, [
            .init(lead: .keys("E"), title: "Done"),
            .init(lead: .keys("⌘K"), title: "Everything else"),
        ])
        XCTAssertNil(recap.note)
        XCTAssertEqual(recap.buttonTitle, OnboardingCopy.Tutorial.getStarted)
        // UI tests find the card and its button by these.
        XCTAssertEqual(recap.identifier, "tutorial.recap")
        XCTAssertEqual(recap.buttonIdentifier, "tutorial.recap.continue")
    }

    #if os(macOS)
    func testCoachRowsFeedTheCard() {
        let rows = [TutorialCoach.RecapRow(keys: "H", title: OnboardingCopy.Tutorial.recapRemind)]
        let recap = TutorialRecap.keyboard(rows.map { (keys: $0.keys, title: $0.title) })
        XCTAssertEqual(recap.rows, [.init(lead: .keys("H"), title: "Remind Me")])
    }
    #endif

    func testSwipeRecapIsTheTutorialsLastPage() {
        let recap = TutorialRecap.swipe
        XCTAssertEqual(recap.style, .page)
        XCTAssertEqual(recap.title, "You're set")
        XCTAssertEqual(recap.rows, [
            .init(lead: .symbol("clock"), title: "Swipe right: Remind Me"),
            .init(lead: .symbol("checkmark"), title: "Swipe left: Done"),
        ])
        XCTAssertEqual(recap.note, "Change what a swipe does in Settings › Inbox › Customize Actions.")
        XCTAssertEqual(recap.buttonTitle, "Continue")
        XCTAssertEqual(recap.identifier, "onboarding.tutorial.recap")
        XCTAssertEqual(recap.buttonIdentifier, "onboarding.tutorial.continue")
    }

    func testSwipeTutorialCopyIsAudited() {
        let all = Set(OnboardingCopy.allStrings)
        for line in OnboardingCopy.SwipeTutorial.allStrings {
            XCTAssertTrue(all.contains(line), line)
        }
        XCTAssertEqual(OnboardingCopy.SwipeTutorial.remindAction, "Remind Me")
        XCTAssertEqual(OnboardingCopy.SwipeTutorial.doneAction, "Done")
    }

    func testDevicesPageCopyPerDevice() {
        // The Mac's page has a lead and a Notifications heading; the iPhone's page is titled
        // Notifications and has neither.
        XCTAssertEqual(OnboardingCopy.Devices.pageLead(isPhone: false), OnboardingCopy.Devices.lead)
        XCTAssertNil(OnboardingCopy.Devices.pageLead(isPhone: true))
        XCTAssertEqual(OnboardingCopy.Devices.notificationsHeading(isPhone: false), "Notifications")
        XCTAssertNil(OnboardingCopy.Devices.notificationsHeading(isPhone: true))
        #if os(macOS)
        XCTAssertEqual(OnboardingCopy.title(.devices), "Your iPhone and this Mac")
        XCTAssertNotNil(OnboardingCopy.Devices.pageLead())
        #else
        XCTAssertEqual(OnboardingCopy.title(.devices), "Notifications")
        XCTAssertNil(OnboardingCopy.Devices.pageLead())
        #endif
    }

    func testDevicesLinksPerDevice() {
        #if os(macOS)
        XCTAssertEqual(OnboardingDevicesModel.notificationSettingsURL?.absoluteString,
                       "x-apple.systempreferences:com.apple.Notifications-Settings.extension")
        XCTAssertEqual(OnboardingDevicesModel.defaultIPhoneApp, PlainpostLinks.iPhoneApp)
        #else
        XCTAssertNotNil(OnboardingDevicesModel.notificationSettingsURL)
        // An iPhone shows no code to get the iPhone app.
        XCTAssertNil(OnboardingDevicesModel.defaultIPhoneApp)
        #endif
    }

    func testPhoneButtonsSpanTheColumn() {
        #if os(iOS)
        XCTAssertTrue(OnboardingLayout.buttonsFillWidth)
        #else
        XCTAssertFalse(OnboardingLayout.buttonsFillWidth)
        #endif
        XCTAssertEqual(OnboardingView.contentWidth, OnboardingLayout.contentWidth)
    }
}
