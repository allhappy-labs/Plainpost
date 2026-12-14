import Foundation
import PlainpostCore
import PlainpostAI
#if os(iOS)
import UIKit
#endif

/// Every onboarding string, in one place so the jargon audit can read them. The Add your email
/// page's own strings live in `EmailFirstSetupCopy`.
public enum OnboardingCopy {
    /// What the copy calls this device: "this iPhone", "this iPad" or "this Mac". The copy is read
    /// by views, on the main actor.
    static let thisDevice: String = {
        #if os(iOS)
        deviceWord(isPad: MainActor.assumeIsolated { UIDevice.current.userInterfaceIdiom == .pad })
        #else
        "this Mac"
        #endif
    }()

    static func deviceWord(isPad: Bool) -> String { isPad ? "this iPad" : "this iPhone" }

    /// iOS (iPhone or iPad), where settings are in Settings rather than System Settings.
    static var thisDeviceIsAPhone: Bool {
        #if os(iOS)
        true
        #else
        false
        #endif
    }

    public static let wordmark = "Plainpost"
    public static let tagline = "Mail that's fast, private and yours."
    /// Welcome's title over the app icon.
    public static let welcomeTitle = "Welcome to Plainpost"
    /// Welcome's three lines on what Plainpost is: a symbol, a title and a line each.
    public static let welcomeFeatures: [(symbol: String, title: String, detail: String)] = [
        ("tray.full.fill", "Important mail first", "Splits set newsletters, receipts and updates aside."),
        ("hand.raised.fill", "Private by design", "Plainpost never tells senders when you read their mail."),
        ("envelope.badge.fill", "All your accounts", "Gmail, Outlook, iCloud and any other mail, in one inbox."),
    ]
    public static let getStarted = "Get started"
    public static let skip = "Skip"
    public static let back = "Back"
    public static let continueButton = "Continue"
    /// Add your email, when an account is already there (a relaunch, Back).
    public static let continueWithAccounts = "Continue with the accounts you added"
    /// A second window while setup shows in another.
    public static let elsewhere = "Finish setting up Plainpost in the other window."
    public static let continueHere = "Continue Here"

    /// The page title of a step that has one.
    public static func title(_ step: OnboardingStep) -> String {
        switch step {
        case .welcome: wordmark
        case .addEmail: EmailFirstSetupCopy.title
        case .ai: "Choose how AI works"
        case .splits: "Choose your splits"
        case .sync: "Plainpost Sync"
        case .devices: thisDeviceIsAPhone ? Devices.notificationsTitle : "Your iPhone and this Mac"
        case .tutorial, .swipeTutorial: "Tutorial"
        case .defaultMailApp: Devices.defaultMailTitle
        case .getMeToZero: "Get Me To Zero"
        }
    }

    /// "Step 2 of 5", for the dots' accessibility value.
    public static func stepOf(_ index: Int, _ count: Int) -> String { "Step \(index) of \(count)" }

    /// The AI step.
    public enum AI {
        public static let lead = "Summaries, drafts and sorting can run on \(thisDevice), with your own API key, or not at all. You can change this later in Settings."
        public static func choiceTitle(_ choice: OnboardingAIChoice) -> String {
            switch choice {
            case .foundation: "On \(thisDevice)"
            case .ownKey: "Your own API key"
            case .off: "Off"
            }
        }
        /// `vendor` is the one chosen under Your own API key.
        public static func privacyLine(_ choice: OnboardingAIChoice, vendor: RemoteAIVendor = .anthropic) -> String {
            switch choice {
            case .foundation: "Mail stays on \(thisDevice)."
            case .ownKey: "Conversations you open and mail being sorted are sent to \(vendor.displayName) with your key."
            case .off: "No AI features."
            }
        }
        public static let autoDrafts = AutoDraftsCopy.title
        public static let autoDraftsDetail = AutoDraftsCopy.detail
        public static func autoDraftsPrivacy(providerID: String, modelID: String, cap: Int) -> String {
            AutoDraftsCopy.privacyLine(providerID: providerID, modelID: modelID, cap: cap)
        }
        public static let turnOnAppleIntelligence = "Turn on Apple Intelligence in \(thisDeviceIsAPhone ? "Settings" : "System Settings")"
        public static let unsupported = "\(thisDevice.prefix(1).uppercased() + thisDevice.dropFirst()) doesn't support Apple Intelligence"
        public static let notReady = "Apple Intelligence is still getting ready on \(thisDevice)"

        /// Why On this Mac can't be chosen; nil when it can.
        public static func unavailableReason(_ availability: FoundationModelsAvailability) -> String? {
            switch availability {
            case .available: nil
            case .appleIntelligenceDisabled: turnOnAppleIntelligence
            case .modelNotReady: notReady
            case .deviceNotEligible, .requiresNewerOS, .unavailable: unsupported
            }
        }

        /// Which service Your own API key uses.
        public static let vendorPicker = "Provider"
        /// OpenRouter's model placeholder; the other vendors show their preset.
        public static let modelPrompt = "anthropic/claude-sonnet-5.5"

        public static let profileTitle = "So drafts sound like you"
        public static let name = "Name"
        public static let jobTitle = "Job title"
        public static let company = "Company"
        public static let about = "About your company"
        public static let aboutPrompt = "What it does, in a sentence or two"
        /// What Continue asks for while `vendor`'s key (or, without a preset, its model) is missing.
        public static func keyMissing(_ vendor: RemoteAIVendor) -> String {
            vendor.defaultModelID == nil
                ? "Enter your \(vendor.displayName) API key and model, or choose another option."
                : "Enter your \(vendor.displayName) API key, or choose another option."
        }
        public static let keyNotSaved = "Your key couldn't be saved. Try again, or choose another option."
        public static let profileTooLong = "Keep each field under 80 characters, and About your company under 500."
        public static let profileSaveFailed = "Your profile couldn't be saved. Try again."

        public static let demoTitle = "Write with AI"
        public static let demoRun = "Draft a reply"
        public static let demoRunning = "Writing…"
        public static let demoAgain = "Try again"
        public static let demoHint = "Fill in your profile, pick a tone, and see how your reply sounds."
        public static let demoPlaceholder = "Your reply appears here."
        /// Under a reply: what the tinted words are.
        public static let demoFromProfile = "Highlighted: from your profile"
        /// Under a reply written without a profile.
        public static let demoAddProfile = "Add your name and company, and the reply signs with them."
        /// The tone chips' group, for VoiceOver.
        public static let demoTone = "Tone"
        /// The sample thread, for VoiceOver.
        public static let demoSample = "Sample email"
        public static let demoYou = "You"
        public static func demoToneTitle(_ tone: DraftTone) -> String {
            switch tone {
            case .friendly: "Friendly"
            case .formal: "Formal"
            case .concise: "Brief"
            case .neutral: "Neutral"
            }
        }
        public static func demoFailure(_ error: Error) -> String {
            if case AIUnavailableError.off? = error as? AIUnavailableError { return AIProviderSelection.offReason }
            return (error as? LocalizedError)?.errorDescription ?? "AI couldn't write a reply. Try again."
        }

        static var allStrings: [String] {
            [lead, turnOnAppleIntelligence, unsupported, notReady, keyNotSaved, vendorPicker, profileTitle, name, jobTitle,
             company, about, aboutPrompt, profileTooLong, profileSaveFailed, demoTitle, demoRun, demoRunning, demoAgain, demoHint,
             demoPlaceholder, demoFromProfile, demoAddProfile, demoTone, demoSample, demoYou]
                + WriteWithAIDemo.tones.map(demoToneTitle)
                + [autoDrafts, autoDraftsDetail, autoDraftsPrivacy(providerID: "foundation", modelID: "", cap: 30)]
                + OnboardingAIChoice.allCases.map(choiceTitle)
                + RemoteAIVendor.allCases.flatMap { vendor -> [String] in
                    let fields = RemoteAIProviderSettingsModel(vendor: vendor, store: nil, checkConnection: { _ in })
                    return [keyMissing(vendor), vendor.displayName, fields.apiKeyTitle, fields.modelTitle, fields.getKeyTitle,
                            autoDraftsPrivacy(providerID: vendor.providerID, modelID: "", cap: 30)]
                        + OnboardingAIChoice.allCases.map { privacyLine($0, vendor: vendor) }
                }
        }
    }

    /// Choose your splits.
    public enum Splits {
        public static let lead = "Important comes first, then All, your whole Inbox. Pick the others; you can change them later in Settings › Inbox."
        /// A split only AI can fill, with AI off.
        public static let needsAI = "Needs AI"
        public static let splitFailed = "Your splits couldn't be saved. Try again."
        public static let loadFailed = "Your splits couldn't be read."
        public static let tryAgain = "Try Again"

        static var allStrings: [String] { [lead, needsAI, splitFailed, loadFailed, tryAgain] }
    }

    /// Plainpost Sync.
    public enum Sync {
        public static let lead = "Plainpost Sync adds Remind Me, Send Later, follow-ups, your snippets, labels and rules on every device, and instant iPhone notifications."
        public static let turnOn = "Turn on Plainpost Sync"
        public static let useOwnServer = "Use my own server"
        public static let notNow = "Not now"
        public static let isOn = "Plainpost Sync is on."
        public static let ownServerTitle = "Use my own server"
        public static let ownServerLead = "Set up your own server from its setup file, or join one you already use with a code from your other device."
        public static let cancel = "Cancel"

        static var allStrings: [String] { [lead, turnOn, useOwnServer, notNow, isOn, ownServerTitle, ownServerLead, cancel] }
    }

    /// Your iPhone and this Mac.
    public enum Devices {
        public static let lead = "Choose what Plainpost tells you about, and where email links open."
        public static let scanWithIPhone = "Scan with Plainpost on your iPhone"
        public static let scanLead = "On your iPhone, open Plainpost and choose Join with a Code, then scan this. You'll approve it here."
        public static let getForIPhone = "Get Plainpost for iPhone"
        public static let getForIPhoneLead = "Scan with your iPhone's camera."
        public static let makingCode = "Making a code…"
        public static let codeExpired = "The code expired."
        public static let newCode = "Show a New Code"
        public static let showCode = "Show Code"

        public static let notificationsTitle = "Notifications"
        public static let notifyMeAbout = "Notify me about"
        public static let policyChoices: [(policy: InboxNotificationPolicy, title: String)] = [
            (.important, "Important"), (.all, "All mail"), (.none, "None"),
        ]
        public static let policyFooter = "Important means mail in your Important split. You can choose for each account in Settings › Inbox."
        public static let policyFailed = "Your choice couldn't be saved. Try again."
        public static let turnOnNotifications = "Turn On Notifications"
        public static let notificationsOn = "Notifications are on"
        public static let notificationsDenied = "Notifications are off for Plainpost. You can turn them on in \(thisDeviceIsAPhone ? "Settings" : "System Settings")."
        public static let openSystemSettings = thisDeviceIsAPhone ? "Open Settings" : "Open System Settings"

        public static let defaultMailTitle = "Default mail app"
        public static let makeDefault = "Make Plainpost your default mail app"
        public static let isDefaultMailApp = "Plainpost is your default mail app"
        public static let defaultMailLead = "Email links on websites and in other apps open a new message here."
        public static let defaultMailFailed = "Plainpost couldn't be made your default mail app. Try again."

        public static let privacyPromise = "Plainpost never tells senders when you read their mail and never tracks the people you write to."

        /// The page's lead: the Mac's page is also about where email links open; the iPhone's
        /// page is Notifications alone and has none.
        static func pageLead(isPhone: Bool = OnboardingCopy.thisDeviceIsAPhone) -> String? { isPhone ? nil : lead }
        /// The notifications block's heading: none on the iPhone, whose page is titled Notifications.
        static func notificationsHeading(isPhone: Bool = OnboardingCopy.thisDeviceIsAPhone) -> String? {
            isPhone ? nil : notificationsTitle
        }

        static var allStrings: [String] {
            [lead, scanWithIPhone, scanLead, getForIPhone, getForIPhoneLead, makingCode, codeExpired, newCode, showCode,
             notificationsTitle, notifyMeAbout, policyFooter, policyFailed, turnOnNotifications, notificationsOn,
             notificationsDenied, openSystemSettings, defaultMailTitle, makeDefault, isDefaultMailApp, defaultMailLead,
             defaultMailFailed, privacyPromise]
                + policyChoices.map(\.title)
        }
    }

    /// The keyboard tour, its recap and Replay the tour.
    public enum Tutorial {
        public static let waiting = "Your mail is on its way…"
        public static let done = "Hit E to mark Done."
        public static let doneExplained = "Marked Done. It's in Done — G then E takes you there."
        public static let remind = "Hit H to come back to it later"
        public static let star = "Hit S to star it"
        public static let open = "Hit ↩ to open it"
        public static let reply = "Hit ↩ to reply"
        public static let replyAll = "Hit ↩ to reply all"
        public static let commandCenter = "Hit ⌘K for everything else."
        public static let closeReplyThenCommand = "Esc closes the reply. Then hit ⌘K for everything else."
        public static let continueTitle = "Continue"
        public static let endTour = "End Tour"

        public static let recapTitle = "You're set"
        public static let recapDone = "Done"
        public static let recapRemind = "Remind Me"
        public static let recapStar = "Star"
        public static let recapCommand = "Everything else"
        public static let recapShortcuts = "All shortcuts"
        public static let getStarted = "Get started"

        public static let replayTour = "Replay the tour"

        static var allStrings: [String] {
            [waiting, done, doneExplained, remind, star, open, reply, replyAll, commandCenter, closeReplyThenCommand, continueTitle,
             endTour, recapTitle, recapDone, recapRemind, recapStar, recapCommand, recapShortcuts, getStarted, replayTour]
        }
    }

    /// The iPhone's swipe tutorial, on demo cards.
    public enum SwipeTutorial {
        public static let remindTitle = "Swipe right to come back later"
        public static let remindLead = "Remind Me takes a conversation away and brings it back when you choose."
        public static let remindCardSender = "Maya Ortiz"
        public static let remindCardSubject = "Notes for next week"
        /// The swipe action, and the title of the demo picker it opens.
        public static let remindAction = "Remind Me"
        public static let pickerRow = "Tomorrow morning"
        public static let remindToast = "It comes back tomorrow morning"
        public static let doneTitle = "Swipe left to mark Done"
        public static let doneLead = "Done moves it out of your Inbox. Nothing is deleted."
        public static let doneCardSender = "Tom Reed"
        public static let doneCardSubject = "Your receipt"
        public static let doneAction = "Done"
        public static let doneToast = "Marked Done"
        public static let draftsTitle = "Replies, ready to send"
        public static let draftsLead = "Plainpost can draft a reply before you open a conversation. Tap one to see it."
        public static let recapRemind = "Swipe right: Remind Me"
        public static let recapDone = "Swipe left: Done"
        public static let recapCustomize = "Change what a swipe does in Settings › Inbox › Customize Actions."

        static var allStrings: [String] {
            [remindTitle, remindLead, remindCardSender, remindCardSubject, remindAction, pickerRow, remindToast, doneTitle,
             doneLead, doneCardSender, doneCardSubject, doneAction, doneToast, draftsTitle, draftsLead, recapRemind, recapDone,
             recapCustomize]
        }
    }

    /// Every string the onboarding shell shows.
    public static var allStrings: [String] {
        [wordmark, tagline, welcomeTitle, getStarted, skip, back, continueButton, continueWithAccounts, elsewhere, continueHere]
            + welcomeFeatures.flatMap { [$0.title, $0.detail] }
            + OnboardingStep.allCases.map(title)
            + [stepOf(1, OnboardingStep.dotSteps.count)]
            + AI.allStrings + Splits.allStrings + Sync.allStrings + Devices.allStrings + Tutorial.allStrings
            + SwipeTutorial.allStrings
    }
}
