import Foundation
import XCTest
import PlainpostAccountRuntime
@testable import PlainpostAccounts
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class EmailFirstSetupModelTests: XCTestCase {
    func testInvalidEmailKeepsContinueDisabled() async {
        let detector = FixedRouteDetector(.google(workspace: false))
        let model = makeModel(detector: detector)
        for invalid in ["", "ada", "ada@", "@example.com", "ada@example", "ada @example.com", "ada@.com"] {
            model.email = invalid
            XCTAssertFalse(model.canContinue, invalid)
        }
        model.email = "ada@example"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .enterEmail)
        XCTAssertEqual(detector.lookups, [])
        model.email = "  Ada@Example.com "
        XCTAssertTrue(model.canContinue)
    }

    /// Gmail mail connects with a Google app password (SPEC-H §8.1): a Gmail address goes straight to Google's
    /// app-password guide, even in a build with a Google client, and Google sign-in never opens.
    func testGmailAddressGoesStraightToTheAppPasswordGuideAndSavesGmailServers() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)), setup: setup, configure: { model in
            model.googleAuthorization = { _, _ in
                XCTFail("Gmail mail doesn't open Google sign-in")
                return GmailAuthorizationCode(code: "4/c", verifier: String(repeating: "v", count: 43),
                                              redirectURI: "http://127.0.0.1:5000/oauth/mail/google")
            }
        })
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)))
        XCTAssertNil(model.unavailableMessage)
        XCTAssertFalse(model.signsInRightAway)
        XCTAssertFalse(model.isServerSettingsExpanded)
        XCTAssertEqual(model.setup.email, "ada@gmail.com")

        model.setup.appPassword = "abcd efgh ijkl mnop"
        await model.connect()

        let request = try XCTUnwrap(setup.requests.first)
        XCTAssertEqual(request.imapHost, "imap.gmail.com")
        XCTAssertEqual(request.smtpHost, "smtp.gmail.com")
        XCTAssertEqual(request.username, "ada@gmail.com")
        XCTAssertEqual(request.imapPassword, "abcdefghijklmnop")
        XCTAssertEqual(request.smtpPassword, "abcdefghijklmnop")
        XCTAssertTrue(setup.googleAdds.isEmpty)
        XCTAssertEqual(model.phase, .connected(email: "ada@gmail.com"))
    }

    /// Picked Google: the address step continues to the app-password guide (no "Continue with Google"); a Sync
    /// Node still connects its Google mailbox on the Node.
    func testPickedGoogleContinuesToTheAppPasswordGuide() async {
        let detector = FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil))
        let model = makeModel(detector: detector)
        model.choose(.google)
        XCTAssertEqual(model.stepTitle, EmailFirstSetupCopy.connectGmail)
        XCTAssertEqual(model.stepDetail, EmailFirstSetupCopy.gmailAppPasswordDetail)
        XCTAssertEqual(model.addressActionTitle, EmailFirstSetupCopy.continueButton)
        XCTAssertFalse(model.signsInFromAddressStep)
        model.email = "ada@company.example"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)), "Workspace too")
        XCTAssertEqual(detector.lookups, [])
    }

    /// A detected Google route becomes Google's app-password guide, in Sync Node mode too: nothing starts the app's
    /// own Google sign-in for mail.
    func testConnectNeverStartsGoogleSignInForMail() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)), setup: setup, configure: { model in
            model.googleAuthorization = { _, _ in
                XCTFail("Gmail mail doesn't open Google sign-in")
                throw CancellationError()
            }
        })
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)))
        XCTAssertTrue(setup.googleAdds.isEmpty)
        XCTAssertTrue(setup.requests.isEmpty)
    }

    func testOutlookRouteUsesMicrosoftSignIn() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.microsoft(business: false)), setup: setup, configure: { model in
            model.microsoftAuthorization = { hint in
                XCTAssertEqual(hint, "ada@outlook.com")
                return MicrosoftAuthorizationCode(code: "M.C", verifier: String(repeating: "v", count: 43),
                                                  redirectURI: "http://127.0.0.1:5000/oauth/mail/microsoft")
            }
        })
        model.email = "ada@outlook.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.selectedProvider, .microsoft)
        XCTAssertFalse(model.isServerSettingsExpanded)
        XCTAssertNil(model.unavailableMessage)

        await model.connect()

        XCTAssertEqual(setup.microsoftAdds, ["ada@outlook.com"])
        XCTAssertEqual(setup.requests.count, 0)
        XCTAssertEqual(model.phase, .connected(email: "ada@outlook.com"))
    }

    /// Microsoft has basic auth off: a password for outlook.office365.com can't work, so
    /// Server settings stays shut and Connect comes only with it. Google's app passwords do work.
    func testMicrosoftUnavailableKeepsServerSettingsCollapsed() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.microsoft(business: true)), setup: setup)
        model.email = "ada@contoso.com"
        await model.continueWithEmail()

        XCTAssertEqual(model.unavailableMessage, "Outlook sign-in isn't available in this build yet.")
        XCTAssertFalse(model.isServerSettingsExpanded)
        XCTAssertFalse(model.showsConnect, "no Connect until Server settings is opened")
        model.isServerSettingsExpanded = true
        XCTAssertTrue(model.showsConnect)
        XCTAssertEqual(model.setup.imapHost, "outlook.office365.com")
        XCTAssertEqual(model.setup.smtpHost, "smtp.office365.com")
        XCTAssertEqual(model.setup.username, "ada@contoso.com")

        model.setup.imapPassword = "pw"
        await model.connect()
        XCTAssertEqual(setup.microsoftAdds, [])
        XCTAssertEqual(setup.requests.map(\.imapHost), ["outlook.office365.com"])
        XCTAssertEqual(setup.requests.first?.smtpPassword, "pw")
    }

    /// Without a Google client the Gmail route is the same app-password guide: nothing is unavailable.
    func testGmailWithoutAGoogleClientStillConnectsWithAnAppPassword() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)), setup: setup)
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)))
        XCTAssertNil(model.unavailableMessage)
        XCTAssertTrue(model.showsConnect)
    }

    func testICloudAppPasswordSubmitsICloudProfileNormalised() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.icloudGuide(customDomain: false))), setup: setup)
        model.email = "ada@icloud.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.selectedProvider, .icloud)

        model.setup.appPassword = "abcd-efgh"
        XCTAssertTrue(model.setup.isConnectDisabled)
        model.setup.appPassword = "abcd-efgh-ijkl-mn0p"
        XCTAssertTrue(model.setup.isConnectDisabled, "iCloud app passwords are letters only")
        model.setup.appPassword = " abcd-efgh-ijkl-mnop "
        XCTAssertFalse(model.setup.isConnectDisabled)

        await model.connect()

        let request = try XCTUnwrap(setup.requests.first)
        XCTAssertEqual(request.imapHost, "imap.mail.me.com")
        XCTAssertEqual(request.smtpHost, "smtp.mail.me.com")
        XCTAssertEqual(request.imapPassword, "abcd-efgh-ijkl-mnop")
        XCTAssertEqual(request.smtpPassword, "abcd-efgh-ijkl-mnop")
        XCTAssertEqual(request.username, "ada@icloud.com")
        XCTAssertEqual(request.sentMailbox, "Sent Messages")
        XCTAssertEqual(model.phase, .connected(email: "ada@icloud.com"))
    }

    func testICloudCustomDomainSignsInWithTheICloudAddress() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.icloudGuide(customDomain: true))), setup: setup)
        model.email = "ada@ada.dev"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.appPasswordSignInAddress, "ada@ada.dev")
        model.setup.appPasswordSignInAddress = "ada.lovelace@icloud.com"
        model.setup.appPassword = "abcdefghijklmnop"
        await model.connect()
        let request = try XCTUnwrap(setup.requests.first)
        XCTAssertEqual(request.email.rawValue, "ada@ada.dev")
        XCTAssertEqual(request.username, "ada.lovelace@icloud.com")
    }

    func testYahooAppPasswordUsesYahooProfile() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.yahooGuide)), setup: setup)
        model.email = "ada@yahoo.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.selectedProvider, .yahoo)
        model.setup.appPassword = "abcd efgh ijkl mnop"
        await model.connect()
        let request = try XCTUnwrap(setup.requests.first)
        XCTAssertEqual(request.imapHost, "imap.mail.yahoo.com")
        XCTAssertEqual(request.smtpHost, "smtp.mail.yahoo.com")
        XCTAssertEqual(request.smtpPort, 465)
        XCTAssertEqual(request.imapPassword, "abcdefghijklmnop")
    }

    func testDiscoveredServersSubmitWithTemplateUsername() async throws {
        let setup = RecordingSetupHandler()
        let settings = MailServerSettings(
            imap: MailServerEndpoint(host: "mail.example.org", port: 993, security: .ssl),
            smtp: MailServerEndpoint(host: "smtp.example.org", port: 465, security: .ssl),
            username: .localPart)
        let model = makeModel(detector: FixedRouteDetector(.password(settings, providerName: "Example Mail")), setup: setup)
        model.email = "ada@example.org"
        await model.continueWithEmail()
        XCTAssertFalse(model.isServerSettingsExpanded)
        XCTAssertEqual(model.discoveredServersLine, "Connecting to mail.example.org and smtp.example.org")
        let single = makeModel(detector: FixedRouteDetector(.password(MailServerSettings(
            imap: MailServerEndpoint(host: "posteo.de", port: 993, security: .ssl),
            smtp: MailServerEndpoint(host: "posteo.de", port: 465, security: .ssl), username: .emailAddress),
            providerName: "Posteo")))
        single.email = "ada@posteo.de"
        await single.continueWithEmail()
        XCTAssertEqual(single.discoveredServersLine, "Connecting to posteo.de")

        model.setup.imapPassword = "secret"
        await model.connect()

        let request = try XCTUnwrap(setup.requests.first)
        XCTAssertEqual(request.username, "ada")
        XCTAssertEqual(request.imapHost, "mail.example.org")
        XCTAssertEqual(request.imapPort, 993)
        XCTAssertEqual(request.smtpHost, "smtp.example.org")
        XCTAssertEqual(request.smtpPort, 465)
        XCTAssertEqual(request.smtpPassword, "secret")
    }

    func testServerSettingsSameAsIncomingCopiesPassword() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil)), setup: setup)
        model.email = "ada@example.net"
        await model.continueWithEmail()
        XCTAssertTrue(model.isServerSettingsExpanded)
        XCTAssertTrue(model.isSameAsIncoming)
        XCTAssertEqual(model.setup.imapHost, "imap.example.net")
        XCTAssertEqual(model.setup.smtpPort, "587")

        model.setup.imapPassword = "one"
        await model.connect()
        XCTAssertEqual(setup.requests.last?.smtpPassword, "one")

        model.addAnother()
        model.email = "ada@example.net"
        await model.continueWithEmail()
        model.isSameAsIncoming = false
        model.setup.imapPassword = "one"
        model.setup.smtpPassword = "two"
        await model.connect()
        XCTAssertEqual(setup.requests.last?.smtpPassword, "two")
    }

    func testServerSettingsAllowLoopbackBridgeAndRefuseOtherPorts() async throws {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(MailProviderCatalog.protonRoute), setup: setup)
        model.email = "ada@proton.me"
        await model.continueWithEmail()
        XCTAssertEqual(model.note, "Proton Mail works through Proton Mail Bridge. Enter Bridge's details below.")
        XCTAssertTrue(model.isServerSettingsExpanded)
        XCTAssertEqual(model.setup.imapPort, "1143")
        XCTAssertEqual(model.setup.smtpPort, "1025")
        model.setup.imapPassword = "bridge"
        await model.connect()
        XCTAssertEqual(setup.requests.map(\.imapPort), [1143])

        model.addAnother()
        model.email = "ada@example.net"
        await model.continueWithEmail()
        model.setup.imapHost = "imap.example.net"
        model.setup.imapPort = "110"
        model.setup.imapPassword = "pw"
        await model.connect()
        XCTAssertEqual(setup.requests.count, 1, "an unsupported remote port was submitted")
        guard case .failed = model.phase else { return XCTFail("expected a refusal, got \(model.phase)") }
    }

    func testPickedMicrosoftRoutesConsumerAndBusinessAddresses() async {
        let detector = FixedRouteDetector(.google(workspace: false))
        let model = makeModel(detector: detector)
        model.choose(.microsoft)
        model.email = "ada@hotmail.co.uk"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.microsoft(business: false)))
        model.useDifferentEmail()
        model.email = "ada@contoso.example"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.microsoft(business: true)))
        XCTAssertEqual(detector.lookups, [])
    }

    func testOtherMailLooksTheAddressUp() async {
        let detector = FixedRouteDetector(.google(workspace: true))
        let model = makeModel(detector: detector)
        model.choose(.other)
        model.email = "ada@company.example"
        await model.continueWithEmail()
        XCTAssertEqual(detector.lookups.count, 1)
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)), "found on Google: its app password")
    }

    func testAllProvidersAndAddAnotherGoBackToThePicker() async {
        let model = makeModel(detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil)))
        model.choose(.other)
        model.email = "ada@example.net"
        await model.continueWithEmail()
        model.showAllProviders()
        XCTAssertNil(model.provider)
        XCTAssertEqual(model.phase, .enterEmail)
        XCTAssertNil(model.route)

        model.choose(.google)
        model.addAnother()
        XCTAssertNil(model.provider)
    }

    func testTypedNameWinsOverTheDeviceOwner() async {
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)), displayName: { "Device Owner" })
        model.choose(.google)
        model.typedName = "  Ada Lovelace "
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.displayName, "Ada Lovelace")
    }

    func testDisplayNameDefaultsToFullUserName() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil)),
                              setup: setup, displayName: { "Ada Lovelace" })
        model.email = "ada@example.net"
        await model.continueWithEmail()
        XCTAssertEqual(model.setup.displayName, "Ada Lovelace")

        let unnamed = makeModel(detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil)),
                                setup: setup, displayName: { "  " })
        unnamed.email = "ada.l@example.net"
        await unnamed.continueWithEmail()
        XCTAssertEqual(unnamed.setup.displayName, "ada.l")
    }

    func testAddAnotherResetsAndKeepsAddedIDs() async {
        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.fastmailGuide)), setup: setup)
        model.email = "ada@fastmail.com"
        await model.continueWithEmail()
        model.setup.appPassword = "abcd1234efgh5678"
        await model.connect()
        XCTAssertEqual(model.phase, .connected(email: "ada@fastmail.com"))

        model.addAnother()

        XCTAssertEqual(model.phase, .enterEmail)
        XCTAssertEqual(model.email, "")
        XCTAssertEqual(model.setup.appPassword, "")
        XCTAssertNil(model.setup.selectedProvider)
        XCTAssertEqual(model.addedAccountIDs, [AccountID.stableAccountID(email: EmailAddress("ada@fastmail.com"), scope: .personal)])
    }

    func testUseDifferentEmailDuringDetectionIgnoresTheLateRoute() async {
        let detector = SuspendedRouteDetector()
        let model = makeModel(detector: detector)
        model.email = "ada@slow.example"
        let continuing = Task { await model.continueWithEmail() }
        while model.phase == .enterEmail { await Task.yield() }
        XCTAssertEqual(model.phase, .detecting(domain: "slow.example"))
        model.useDifferentEmail()
        detector.resume(with: .google(workspace: true))
        await continuing.value
        XCTAssertEqual(model.phase, .enterEmail)
        XCTAssertNil(model.setup.selectedProvider)
    }

    /// The step's button carries its own progress: the lookup while detecting, the mail check
    /// while connecting, nothing otherwise; a failure is what shows beside it.
    func testBusyActionTitleFollowsThePhase() async {
        let detector = SuspendedRouteDetector()
        let setup = SuspendedSetupHandler()
        let viewModel = AccountSetupViewModel(setup: setup)
        let model = EmailFirstSetupModel(setup: viewModel, detector: detector, displayName: { "Ada" })
        XCTAssertNil(model.busyActionTitle)
        model.email = "ada@slow.example"
        let continuing = Task { await model.continueWithEmail() }
        while model.phase == .enterEmail { await Task.yield() }
        XCTAssertEqual(model.busyActionTitle, EmailFirstSetupCopy.lookingUp("slow.example"))
        detector.resume(with: .appPassword(MailProviderCatalog.fastmailGuide))
        await continuing.value
        XCTAssertNil(model.busyActionTitle)
        XCTAssertNil(model.failureMessage)

        model.setup.appPassword = "abcd1234efgh5678"
        let connecting = Task { await model.connect() }
        while !setup.isWaiting { await Task.yield() }
        XCTAssertEqual(model.phase, .connecting)
        XCTAssertEqual(model.busyActionTitle, EmailFirstSetupCopy.checkingMail)
        setup.release()
        await connecting.value
        XCTAssertNil(model.busyActionTitle)
    }

    /// Once the account is in, the step says so: "You're all set" over the whole address.
    func testConnectedStepTitlesTheReadyAccount() async {
        let model = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.fastmailGuide)))
        model.choose(.other)
        model.email = "ada.lovelace-byron@fastmail.com"
        await model.continueWithEmail()
        model.setup.appPassword = "abcd1234efgh5678"
        await model.connect()
        XCTAssertEqual(model.phase, .connected(email: "ada.lovelace-byron@fastmail.com"))
        XCTAssertEqual(model.stepTitle, EmailFirstSetupCopy.readyTitle)
        XCTAssertEqual(model.stepDetail, EmailFirstSetupCopy.ready("ada.lovelace-byron@fastmail.com"))
        XCTAssertNil(model.failureMessage)
        model.addAnother()
        XCTAssertEqual(model.stepTitle, EmailFirstSetupCopy.otherTitle)
        XCTAssertEqual(model.pickerTitle, EmailFirstSetupCopy.addAnotherTitle, "the list says another one is added")
    }

    /// The address step's lead says the next step shows how to make an app password; the guide
    /// itself has its own heading and steps, so its lead goes.
    func testAppPasswordGuideDropsTheAddressStepsLead() async {
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)))
        XCTAssertEqual(model.pickerTitle, EmailFirstSetupCopy.pickerTitle)
        model.choose(.google)
        XCTAssertEqual(model.stepDetail, EmailFirstSetupCopy.gmailAppPasswordDetail)
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)))
        XCTAssertNil(model.stepDetail)
        XCTAssertTrue(model.showsChangeAddress)
    }

    func testUseDifferentEmailIsRefusedWhilePasswordSubmitRuns() async {
        let setup = SuspendedSetupHandler()
        let viewModel = AccountSetupViewModel(setup: setup)
        let model = EmailFirstSetupModel(
            setup: viewModel, detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "example.net"), note: nil)),
            displayName: { "Ada" })
        model.email = "ada@example.net"
        await model.continueWithEmail()
        model.setup.imapPassword = "pw"
        let connecting = Task { await model.connect() }
        while !setup.isWaiting { await Task.yield() }
        XCTAssertEqual(model.phase, .connecting)
        XCTAssertFalse(model.canUseDifferentEmail)

        model.useDifferentEmail()
        XCTAssertEqual(model.phase, .connecting, "the address changed under a running add")
        try? await viewModel.submit()
        XCTAssertEqual(setup.calls, 1, "a second connect overlapped the first")

        setup.release()
        await connecting.value
        XCTAssertEqual(model.phase, .connected(email: "ada@example.net"))
        XCTAssertTrue(model.canUseDifferentEmail)
    }

    func testServerSettingsTreatOnlyRealLoopbackAsOnThisMac() async {
        XCTAssertEqual(AccountSetupViewModel.serverEndpoint(host: "127.0.0.1", port: "1143", kind: .incoming)?.security, .onThisMac)
        XCTAssertEqual(AccountSetupViewModel.serverEndpoint(host: "localhost", port: "1025", kind: .outgoing)?.security, .onThisMac)
        XCTAssertNil(AccountSetupViewModel.serverEndpoint(host: "127.evil.example", port: "1143", kind: .incoming))
        XCTAssertEqual(AccountSetupViewModel.serverEndpoint(host: "127.evil.example", port: "993", kind: .incoming)?.security, .ssl)
        XCTAssertEqual(AccountSetupViewModel.serverEndpoint(host: "mail.example", port: "587", kind: .outgoing)?.security, .startTLS)
        XCTAssertNil(AccountSetupViewModel.serverEndpoint(host: "mail.example", port: "993", kind: .outgoing))
        XCTAssertEqual(EmailFirstSetupCopy.securityCaption(host: "127.evil.example", port: "1143", kind: .incoming),
                       EmailFirstSetupCopy.unsupported)
        XCTAssertEqual(EmailFirstSetupCopy.securityCaption(host: "127.0.0.1", port: "1143", kind: .incoming),
                       EmailFirstSetupCopy.onThisMac)

        let setup = RecordingSetupHandler()
        let model = makeModel(detector: FixedRouteDetector(.serverSettings(prefill: .guess(domain: "evil.example"), note: nil)), setup: setup)
        model.email = "ada@evil.example"
        await model.continueWithEmail()
        model.setup.imapHost = "127.evil.example"
        model.setup.imapPort = "1143"
        model.setup.imapPassword = "pw"
        await model.connect()
        XCTAssertEqual(setup.requests.count, 0, "a remote name starting 127. was treated as this Mac")
    }

    func testICloudKeepsDashesAndOthersFollowTheirRule() async throws {
        let setup = RecordingSetupHandler()
        let icloud = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.icloudGuide(customDomain: false))), setup: setup)
        icloud.email = "ada@icloud.com"
        await icloud.continueWithEmail()
        icloud.setup.appPassword = " abcd-efgh-ijkl-mnop "
        await icloud.connect()
        XCTAssertEqual(setup.requests.last?.imapPassword, "abcd-efgh-ijkl-mnop")

        let yahoo = makeModel(detector: FixedRouteDetector(.appPassword(MailProviderCatalog.yahooGuide)), setup: setup)
        yahoo.email = "ada@yahoo.com"
        await yahoo.continueWithEmail()
        yahoo.setup.appPassword = "abcd efgh ijkl mnop"
        await yahoo.connect()
        XCTAssertEqual(setup.requests.last?.imapPassword, "abcdefghijklmnop")
    }

    func testAppPasswordGuidesAvoidJargonOutsideQuotedProviderLabels() {
        let guides = [
            MailProviderCatalog.icloudGuide(customDomain: false), MailProviderCatalog.icloudGuide(customDomain: true),
            MailProviderCatalog.googleGuide, MailProviderCatalog.yahooGuide, MailProviderCatalog.aolGuide,
            MailProviderCatalog.fastmailGuide,
        ]
        for guide in guides {
            for string in EmailFirstSetupCopy.appPasswordStrings(guide) {
                let audited = EmailFirstSetupCopy.withoutQuotedProviderLabels(string).lowercased()
                for word in ["imap", "smtp", "server", "sync node", "node", "central", "trust"] {
                    XCTAssertFalse(audited.contains(word), "\(guide.providerName): \"\(string)\" contains \(word)")
                }
            }
        }
        XCTAssertTrue(MailProviderCatalog.fastmailGuide.steps.contains { $0.contains("“Mail (IMAP/SMTP)”") },
                      "Fastmail's own label is quoted")
    }

    func testDefaultPathScreensAvoidServerWords() {
        let forbidden = ["imap", "smtp", "server", "sync node", "node", "central", "trust"]
        let strings = EmailFirstSetupCopy.defaultPathStrings(providers: ["Gmail", "Outlook", "iCloud"])
            + EmailFirstSetupCopy.appPasswordStrings(MailProviderCatalog.icloudGuide(customDomain: false))
            + EmailFirstSetupCopy.appPasswordStrings(MailProviderCatalog.icloudGuide(customDomain: true))
        XCTAssertFalse(strings.isEmpty)
        for string in strings {
            for word in forbidden {
                XCTAssertFalse(string.lowercased().contains(word), "\"\(string)\" contains \(word)")
            }
        }
    }

    // MARK: Helpers

    /// The runtime under Add your email was replaced: the name typed on the old one stays.
    func testAdoptKeepsTheNameTheUserTyped() async {
        let model = makeModel(detector: FixedRouteDetector(.google(workspace: false)), displayName: { "" })
        model.email = "ada@example.test"
        await model.continueWithEmail()
        model.setup.displayName = "Ada Lovelace"
        let replacement = AccountSetupViewModel(setup: RecordingSetupHandler())
        model.adopt(replacement)
        XCTAssertEqual(replacement.displayName, "Ada Lovelace")
    }

    /// The iPhone stores the first account before its check ends and swaps the runtime then: the
    /// page shows the new session's setup while the check runs, and the password and name typed
    /// on it must still be there (the owner saw both fields empty under "Checking your mail…").
    func testAdoptDuringTheCheckKeepsWhatWasTyped() async {
        let setup = SuspendedSetupHandler()
        let viewModel = AccountSetupViewModel(setup: setup)
        let model = EmailFirstSetupModel(
            setup: viewModel, detector: FixedRouteDetector(.google(workspace: false)), displayName: { "" })
        model.choose(.google)
        model.email = "ada@gmail.com"
        await model.continueWithEmail()
        model.setup.displayName = "Ada Lovelace"
        model.setup.appPassword = "abcd efgh ijkl mnop"
        let connecting = Task { await model.connect() }
        while !setup.isWaiting { await Task.yield() }
        XCTAssertEqual(model.phase, .connecting)

        let replacement = AccountSetupViewModel(setup: RecordingSetupHandler())
        model.adopt(replacement)
        XCTAssertTrue(model.setup === replacement, "the page shows the new session's setup")
        XCTAssertEqual(replacement.appPassword, "abcd efgh ijkl mnop", "the password stays on the page")
        XCTAssertEqual(replacement.displayName, "Ada Lovelace")
        XCTAssertEqual(replacement.email, "ada@gmail.com")
        XCTAssertEqual(replacement.imapHost, "imap.gmail.com", "ready for a retry on the new session")
        setup.release()
        await connecting.value
    }

    private func makeModel(
        detector: any ProviderDetecting,
        setup: RecordingSetupHandler = RecordingSetupHandler(),
        displayName: @escaping () -> String = { "Ada" },
        configure: (AccountSetupViewModel) -> Void = { _ in }
    ) -> EmailFirstSetupModel {
        let viewModel = AccountSetupViewModel(setup: setup)
        configure(viewModel)
        return EmailFirstSetupModel(setup: viewModel, detector: detector, displayName: displayName)
    }
}

/// Holds the first add until `release()`.
private final class SuspendedSetupHandler: AccountSetupHandling, @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Never>?
    private var count = 0
    var isWaiting: Bool { lock.withLock { continuation != nil } }
    var calls: Int { lock.withLock { count } }

    func addAccount(
        _ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        lock.withLock { count += 1 }
        await withCheckedContinuation { continuation in lock.withLock { self.continuation = continuation } }
        return AccountSetupResult(
            account: Account(
                id: AccountID.stableAccountID(email: request.email, scope: .personal), displayName: request.displayName,
                email: request.email, username: request.username, imapHost: request.imapHost,
                imapPort: request.imapPort, smtpHost: request.smtpHost, smtpPort: request.smtpPort),
            imapVerified: true, smtpVerified: true)
    }

    func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult { IMAPSyncResult(syncedMessageCount: 0) }

    func release() {
        let waiting = lock.withLock { () -> CheckedContinuation<Void, Never>? in
            defer { continuation = nil }
            return continuation
        }
        waiting?.resume()
    }
}

private final class FixedRouteDetector: ProviderDetecting, @unchecked Sendable {
    private let route: MailSetupRoute
    private let lock = NSLock()
    private var recorded: [String] = []
    var lookups: [String] { lock.withLock { recorded } }

    init(_ route: MailSetupRoute) { self.route = route }

    func route(for email: EmailAddress) async -> MailSetupRoute {
        lock.withLock { recorded.append(email.rawValue) }
        return route
    }
}

private final class SuspendedRouteDetector: ProviderDetecting, @unchecked Sendable {
    private let lock = NSLock()
    private var continuation: CheckedContinuation<MailSetupRoute, Never>?
    private var pending: MailSetupRoute?

    func route(for email: EmailAddress) async -> MailSetupRoute {
        await withCheckedContinuation { continuation in
            let ready: MailSetupRoute? = lock.withLock {
                if let pending { return pending }
                self.continuation = continuation
                return nil
            }
            if let ready { continuation.resume(returning: ready) }
        }
    }

    func resume(with route: MailSetupRoute) {
        let waiting: CheckedContinuation<MailSetupRoute, Never>? = lock.withLock {
            defer { continuation = nil }
            if continuation == nil { pending = route }
            return continuation
        }
        waiting?.resume(returning: route)
    }
}

@MainActor private final class HintRecorder {
    var values: [String] = []
}

private final class RecordingSetupHandler: AccountSetupHandling, @unchecked Sendable {
    private let lock = NSLock()
    private var recordedRequests: [AccountSetupRequest] = []
    private var recordedGoogle: [String] = []
    private var recordedMicrosoft: [String] = []
    var requests: [AccountSetupRequest] { lock.withLock { recordedRequests } }
    var googleAdds: [String] { lock.withLock { recordedGoogle } }
    var microsoftAdds: [String] { lock.withLock { recordedMicrosoft } }

    func addAccount(
        _ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        lock.withLock { recordedRequests.append(request) }
        return AccountSetupResult(
            account: Account(
                id: AccountID.stableAccountID(email: request.email, scope: .personal), displayName: request.displayName,
                email: request.email, username: request.username, imapHost: request.imapHost,
                imapPort: request.imapPort, smtpHost: request.smtpHost, smtpPort: request.smtpPort),
            imapVerified: true, smtpVerified: true)
    }

    func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult { IMAPSyncResult(syncedMessageCount: 0) }

    func addGoogleAccount(
        displayName: String, email: EmailAddress, authorization: GmailAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        lock.withLock { recordedGoogle.append(email.rawValue) }
        return AccountSetupResult(
            account: MailProviderProfile.gmail.makeGoogleAccount(displayName: displayName, email: email),
            imapVerified: true, smtpVerified: true)
    }

    func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        lock.withLock { recordedMicrosoft.append(email.rawValue) }
        return AccountSetupResult(
            account: MailProviderProfile.microsoft.makeOAuthAccount(displayName: displayName, email: email),
            imapVerified: true, smtpVerified: true)
    }
}
