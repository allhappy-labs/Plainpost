import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore

/// Every word the Plainpost Sync screens say. Apostrophes are U+2019. The text says "Plainpost Sync" and
/// "Your own server", never the internal names for either.
public enum PlainpostSyncCopy {
    public enum Platform: Equatable, Sendable {
        case iPhone, mac

        /// The word used in "this <device>".
        public var deviceName: String { self == .iPhone ? "iPhone" : "Mac" }
    }

    // Intro and progress
    public static let explainer = "Plainpost Sync keeps a copy of your mail on Plainpost’s servers in the EU so it can work while your devices are off."
    public static let turnOn = "Turn on Plainpost Sync"
    public static let notNow = "Not now"
    public static let stages = ["Signing in", "Setting up Plainpost Sync", "Connecting your accounts", "Ready"]
    public static let signInCancelled = "Sign-in was cancelled."
    public static let inviteTitle = "Enter your invite code"
    public static let inviteInvalid = "That invite code doesn’t work."
    public static let unreachable = "Couldn’t reach Plainpost Sync."
    public static let setupDidntFinish = "Setting up didn’t finish."
    public static let tryAgain = "Try Again"
    /// A relaunch stopped before the link: nothing failed, the person continues.
    public static let finishSettingUp = "Finish setting up"

    // Buttons and labels of the flow's screens
    public static let continueButton = "Continue"
    public static let skip = "Skip"
    public static let done = "Done"
    public static let joinWithCode = "Join with a Code"
    public static let privacyLink = "Privacy"
    public static let googleCalendar = "Google Calendar"
    public static let connectGoogleCalendar = "Connect Google Calendar"
    /// Connect Google Calendar's label beside the row that names it (its accessibility label stays the long one).
    public static let connectShort = "Connect"

    // Connecting accounts
    public static let finishConnecting = "Finish connecting accounts"
    public static let appPasswordRejected = "Google didn’t accept that password."
    public static let cantUseYet = "This account can’t use Plainpost Sync yet."
    public static let couldntConnectAccount = "Plainpost Sync couldn’t connect this account. Try again."
    public static let outlookNotSetUp = "Outlook · your own server hasn’t set this up yet"
    public static func outlookNotSetUpDetail(email: String) -> String {
        "Your server hasn’t set up Outlook accounts yet, so \(email) stays on this \(ThisDevice.name)."
    }
    public static func microsoftRefused(email: String) -> String {
        "Microsoft didn’t let \(NodeWording.current.yourName) sign in to \(email). Try again, and allow mail access when Microsoft asks. If it keeps happening, your organization may have turned off this kind of sign-in."
    }
    public static let askAdminTitle = "Ask your IT admin"
    public static let askAdminMessage = "Your organization needs to approve Plainpost Sync before it can use this account. Send your IT admin this link."
    /// The same on your own server, which isn't called Plainpost Sync.
    public static let askAdminMessageOwnServer = "Your organization needs to approve your own server before it can use this account. Send your IT admin this link."
    public static let shareAdminLink = "Share Link"
    /// The page where an organization's admin approves the Node's Microsoft app. Nil for a
    /// tenant or client that doesn't make a URL.
    public static func adminConsentURL(tenant: String, clientID: String) -> URL? {
        var components = URLComponents(string: "https://login.microsoftonline.com")!
        components.path = "/\(tenant)/adminconsent"
        components.queryItems = [URLQueryItem(name: "client_id", value: clientID)]
        return tenant.isEmpty || clientID.isEmpty ? nil : components.url
    }
    // The warning email (P2-13).
    public static let warningEmailTitle = "Where should we warn you?"
    public static let warningEmailExplanation = "If your Plainpost Sync subscription ends, we’ll email you before your data is erased. We use this address for nothing else, and delete it when your data is erased."
    public static let warningEmailField = "Email address"
    public static let warningEmailSendCode = "Send Code"
    public static let warningEmailCodeField = "Code"
    public static let warningEmailVerify = "Continue"
    public static let warningEmailSendNew = "Send a new code"
    /// Send a new code's short label beside Continue (its accessibility label stays the long one).
    public static let warningEmailNewCode = "New Code"
    public static let warningEmailWrongCode = "That code doesn’t match."
    public static let warningEmailExpiredCode = "That code has expired. Send a new one."
    public static let warningEmailInvalid = "Check that address and try again."
    public static let warningEmailTryLater = "That didn’t work. Try again in a little while."
    public static let warningEmailAdd = "Add an email for important warnings"
    public static let warningEmailChange = "Change"
    public static let warningEmailRemove = "Remove"
    public static func warningEmailEnterCode(address: String) -> String { "Enter the code we sent to \(address)." }
    public static func warningEmailRow(address: String) -> String { "Warning email: \(address)" }
    public static func warningEmailUndeliverable(address: String) -> String { "We couldn’t reach \(address). Check it or use another." }

    public static let gmailStep = "Gmail needs an app password for Plainpost Sync. Google asks for 2-Step Verification first."
    public static let openAppPasswords = "Open App passwords"
    public static let turnItOnFirst = "Turn it on first"
    public static let organizationBlocks = "My organization blocks app passwords"
    public static let appPasswordPrompt = "16-letter app password"
    public static let appPasswordLocalCheck = "An app password is 16 letters."
    public static let signInAlertNote = "Google may email you about a new sign-in from Germany. That was Plainpost Sync."
    public static let calendarNote = "Google will say Plainpost Sync Calendar isn’t verified yet. Choose Advanced, then continue."
    public static let revokeAppPassword = "Revoke the Gmail app password"
    public static let microsoftPermissionsPersonal = "Review app permissions for a personal Microsoft account"
    public static let microsoftPermissionsWork = "Review app permissions for a work or school account"
    public static let microsoftPermissionsPersonalURL = URL(string: "https://account.live.com/consent/Manage")!
    public static let microsoftPermissionsWorkURL = URL(string: "https://myapplications.microsoft.com")!
    public static func staysOnDevice(email: String, platform: Platform) -> String {
        "\(email) stays on this \(platform.deviceName) for now."
    }
    public static func needsAppPassword(email: String) -> String {
        "\(email) needs a Gmail app password. Use Finish connecting accounts."
    }
    public static func addAgain(email: String) -> String { "Add \(email) again to read it here." }

    // Second device and recovery
    public static func alreadyOn(platform: Platform) -> String {
        switch platform {
        case .iPhone: return "Plainpost Sync is already on for your Apple ID. Open Plainpost on your Mac or other iPhone to add this iPhone."
        case .mac: return "Plainpost Sync is already on for your Apple ID. Open Plainpost on your iPhone or other Mac to add this Mac."
        }
    }
    // Join with a Code, reached from Plainpost Sync (the self-host sheet keeps its own words)
    public static let joinSending = "Asking Plainpost Sync…"
    public static func joinConnected(platform: Platform) -> String { "This \(platform.deviceName) is connected to Plainpost Sync." }
    public static func joinConfirmation(platform: Platform, replacesEnded: Bool) -> [String] {
        var lines = ["Join Plainpost Sync from this link?"]
        if replacesEnded { lines.append("This \(platform.deviceName) stops using the account it was removed from.") }
        return lines
    }
    public static let joinFailed = "Plainpost Sync didn’t accept this code. Ask for a new one on a device that’s already connected."
    public static func joinPasteGuidance(platform: Platform) -> String {
        switch platform {
        case .mac: return "On a device that’s already connected, choose Add a Device in Settings › Plainpost Sync, then AirDrop the link to this Mac or paste it here."
        case .iPhone: return "Or paste the link from Add a Device in Settings › Plainpost Sync on a device that’s already connected."
        }
    }
    /// This device, for the words above.
    public static var thisPlatform: Platform {
        #if os(macOS)
        .mac
        #else
        .iPhone
        #endif
    }

    private static func recoveryKeyName(_ hosted: Bool) -> String { (hosted ? NodeWording.hosted : NodeWording.selfHost).yourName }
    public static func recoveryKeyExplain(hosted: Bool) -> String {
        return "If you lose all your devices, a recovery key gets you back into \(recoveryKeyName(hosted)). It’s a page you print or save and keep somewhere safe. Only you hold it: Plainpost can’t see it or make another."
    }
    public static let recoveryKeySave = "Save a recovery key"
    public static let recoveryKeyPageTitle = "Plainpost recovery key"
    public static let recoveryKeyPageWords = "Your 24 words"
    public static func recoveryKeyPageWarning(hosted: Bool) -> String {
        "Keep this page somewhere safe. Anyone who has it can get into \(recoveryKeyName(hosted)). To use it, install Plainpost and choose Use a recovery key."
    }
    public static let recoveryKeyPageAddress = "Your server’s address"
    public static let recoveryKeyPrint = "Print"
    public static let recoveryKeySavePDF = "Save as PDF"
    public static let recoveryKeyPDFName = "Plainpost recovery key.pdf"
    public static func recoveryKeyReady(hosted: Bool) -> String {
        "This is the only time you’ll see this key. Print it or save it now."
    }
    public static let recoveryKeyPDFWarning = "A saved PDF isn’t encrypted, and may reach iCloud Drive. Printing is safer: if you save it, keep it somewhere only you can open."
    public static let recoveryKeyReplaceLeftNone = "Your old key no longer works, and the new one wasn’t saved. You have no recovery key now: save a new one."
    public static let recoveryKeyLeaveTitle = "Leave without saving?"
    public static let recoveryKeyLeaveMessage = "This key can’t be shown again. Without a copy it won’t help you, and you’ll need to replace it."
    public static let recoveryKeyLeave = "Leave"
    public static let recoveryKeyStay = "Stay"
    public static let recoveryKeyLeftUnsaved = "You didn’t save your recovery key. Replace it to get one you can keep."
    public static func recoveryKeySavedOn(_ date: Date?) -> String {
        guard let date else { return "Recovery key saved" }
        return "Recovery key saved on \(date.formatted(date: .abbreviated, time: .omitted))"
    }
    public static let recoveryKeyNone = "No recovery key"
    /// The Settings section's title, its status and its buttons.
    public static let recoveryKeyTitle = "Recovery key"
    public static func recoveryKeySavedStatus(_ date: Date?) -> String {
        guard let date else { return "Saved" }
        return "Saved on \(date.formatted(date: .abbreviated, time: .omitted))"
    }
    public static let recoveryKeyNotSaved = "Not saved"
    public static let recoveryKeyWorking = "Updating…"
    public static let recoveryKeySaveButton = "Save a Recovery Key…"
    public static let recoveryKeyReplaceButton = "Replace…"
    public static let recoveryKeyRemoveButton = "Remove…"
    public static let recoveryKeyReplace = "Replace"
    public static let recoveryKeyRemove = "Remove"
    public static let recoveryKeyRemoveTitle = "Remove your recovery key?"
    public static let recoveryKeyRemoveMessage = "If you lose all your devices you won’t be able to get back in. Your page stops working."
    public static let recoveryKeyReplaceMessage = "Your old page stops working."
    public static let recoveryKeyFailed = "That didn’t work. Try again."
    public static func recoveryKeyAddReason(hosted: Bool) -> String { "Save a recovery key for \(recoveryKeyName(hosted))" }
    public static func recoveryKeyRemoveReason(hosted: Bool) -> String { "Remove the recovery key for \(recoveryKeyName(hosted))" }
    public static let useRecoveryKey = "Use a Recovery Key"
    public static let useRecoveryKeyPrompt = "Type the 24 words from your page, or scan its code."
    public static let useRecoveryKeyScan = "Scan the Code"
    public static let useRecoveryKeyContinue = "Continue"
    public static let useRecoveryKeyAddress = "Your server’s address"
    public static let useRecoveryKeyAddressPrompt = "It’s printed on your page."
    public static let useRecoveryKeyWrongWords = "Those words aren’t right. Check each one against your page."
    public static let useRecoveryKeyWrongCode = "That isn’t a recovery key’s code."
    public static let useRecoveryKeyWrongAddress = "That address doesn’t look right. Check it against your page."
    public static func useRecoveryKeyNotAccepted(hosted: Bool) -> String {
        "\((hosted ? NodeWording.hosted : NodeWording.selfHost).yourNameCapitalized) doesn’t recognize that key. It may have been used or replaced\(hosted ? "" : ", or the address may be wrong")."
    }
    public static let useRecoveryKeyWorking = "Getting you back in…"
    public static let useRecoveryKeyFailed = "Couldn’t finish. Check your connection and try again."
    public static let useRecoveryKeyAlreadyMember = "This device is already connected."
    public static let useRecoveryKeyLimitTitle = "Choose a device to remove"
    public static let useRecoveryKeyLimitMessage = "You’re at the limit of ten devices. Choose one you’ve lost to remove."
    public static let securityBannerTitle = "Check your devices"
    public static let securityBannerReplaceTitle = "Replace your recovery key"
    public static let securityBannerSeen = "I’ve seen this"
    public static let securityBannerLater = "Later"
    public static let useRecoveryKeyPendingTitle = "Finish getting back in?"
    public static let useRecoveryKeyPendingMessage = "A recovery key was being used on this device, and it never finished. If that was you, finish it. If not, cancel."
    public static let useRecoveryKeyShowWords = "Show words"
    public static let useRecoveryKeyHideWords = "Hide words"
    public static let useRecoveryKeyFinish = "Finish"
    public static let useRecoveryKeyDoneTitle = "You’re back in"
    public static let useRecoveryKeyDoneMessage = "That key has now been used and no longer works. Save a new one, and reconnect your accounts."
    private static func noticeWhen(_ date: Date?) -> String { date.map { " on \($0.formatted(.dateTime.day().month(.abbreviated)))" } ?? "" }
    /// On every other device, at once, when a key is used. The date is this device's, the name is
    /// what the new device calls itself, and the key that came with the finder is theirs to replace.
    public static func recoveryKeyUsedNotice(platform: String, chosenName: String?, date: Date?) -> String {
        let called = chosenName.map { " It calls itself “\($0)”." } ?? ""
        return "A recovery key added a new \(platform)\(noticeWhen(date)).\(called) If this wasn’t you, remove that device and replace your recovery key."
    }
    public static func recoveryKeyAddedNotice(by device: String?, date: Date?) -> String {
        "\(device ?? "One of your devices") saved a new recovery key\(noticeWhen(date)). If this wasn’t you, remove that device and replace the key."
    }
    public static func recoveryKeyRemovedNotice(by device: String?, date: Date?) -> String {
        "\(device ?? "One of your devices") removed your recovery key\(noticeWhen(date)). If this wasn’t you, remove that device and save a new key."
    }
    public static let recoveryKeyMadeByRemovedDevice = "Your recovery key was saved by a device you’ve since removed, so whoever had that device may hold it. Replace it."
    public static let recoveryKeyReplaceAfterRemoval = "If you didn’t trust that device, replace your recovery key too: it may have saved its own."
    /// Where a key is saved, in place of `recoveryBeta`.
    public static let recoveryKeySavedReassurance = "If you lose all your devices, your recovery key gets you back in."
    public static let recoveryBeta = "If you lose all your devices you’ll need to start over; your mail stays in your email account."

    // Search
    public static let searchTitle = "Search inside messages"
    public static let searchDefault = "Plainpost Sync searches sender, recipients and subject. Message bodies are encrypted on the server and aren’t indexed."
    public static let searchOn = "On: Plainpost Sync keeps a search index of message text, so search is fast and the same on every device. The index is readable on the server."
    public static let searchOff = "Off: search inside messages uses Gmail’s or your mail server’s own search, plus this device."
    public static let searchLater = "You can change this later in Settings › Plainpost Sync."
    /// The search note, on the last page of a search that asked the Node to search inside
    /// messages. `places` names the mail providers that searched (`searchPlaces`); nil when the
    /// Node's own index did.
    public static func searchedInsideMessages(at places: String?) -> String {
        places.map { "Searched inside messages at \($0)" } ?? "Searched inside messages"
    }
    public static func couldntSearchInsideMessages(at places: String?) -> String {
        let at = places.map { " at \($0)" } ?? ""
        return "Couldn’t search inside messages\(at). Search again later to find more."
    }
    /// Spinner label shown while remote provider search (Sync Node body search or Direct IMAP search) runs.
    public static let searchingMoreMessages = "Searching more messages…"
    /// Direct windowed accounts whose older mail on the server was searched cleanly.
    public static func searchedOlderMail(on places: String) -> String {
        "Searched older mail on \(places)."
    }
    /// Windowed Direct accounts whose remote search succeeded but hit the per-search cap.
    public static func moreMatchesOnServer(on places: String) -> String {
        "Showing the newest matches. Older messages on \(places) may not appear."
    }
    /// Windowed accounts whose older mail on the server could not be searched (offline, timeout,
    /// or unsupported filter): shown with a link to Sync Settings.
    public static func onlyDownloadedMailSearched(on places: String) -> String {
        "Only downloaded mail was searched. Older messages on \(places) may not appear."
    }
    public static let syncSettingsButton = "Sync Settings"
    /// The providers' names in order, each once; an account without a known provider name is
    /// "your mail server", said once and last: "Gmail", "Gmail and your mail server".
    public static func searchPlaces(_ names: [String?]) -> String {
        var places: [String] = []
        for name in names.compactMap({ $0 }) where !places.contains(name) { places.append(name) }
        if names.contains(where: { $0 == nil }) { places.append("your mail server") }
        guard let last = places.popLast() else { return "your mail server" }
        return places.isEmpty ? last : "\(places.joined(separator: ", ")) and \(last)"
    }

    public static let settingsTitle = "Plainpost Sync"
    public static let statusOn = "On"
    public static let statusLabel = "Status"
    public static let sameAsDefault = "Same as default"
    public static let overrideOn = "On"
    public static let overrideOff = "Off"
    public static let downloadMyData = "Download My Data…"
    public static let eraseButton = "Erase Plainpost Sync"
    /// Settings' described rows for Download and Erase: a title and what it does, then the button.
    public static let downloadRowTitle = "Download your data"
    public static let downloadRowDetail = "One file with what Plainpost Sync keeps for your account, and who accessed it."
    public static let eraseRowTitle = "Erase Plainpost Sync"
    public static let eraseRowDetail = "Deletes everything Plainpost Sync keeps for you. Your mail stays in your email accounts."
    public static var eraseRowButton: String { FormPlatform.current == .mac ? "Erase…" : "Erase Plainpost Sync…" }
    public static let searchSectionTitle = "Search"
    public static let warningEmailLabel = "Warning email"
    public static let warningEmailNone = "None"
    public static let warningEmailAddButton = "Add Email…"
    public static let warningEmailChangeButton = "Change…"
    public static let eraseConfirm = "Erase"
    public static let erasing = "Erasing…"
    public static let cancel = "Cancel"

    // Ready and state
    public static let ready = "Remind Me and Send Later are on."
    public static let syncingMail = "Syncing your mail"
    public static let paused = "Plainpost Sync is paused."
    public static let renew = "Renew"
    public static let dismissBanner = "Dismiss"
    /// The second line under "Plainpost Sync is paused." With no date there's nothing yet to erase.
    public static func pausedDetail(erasesAt: Date?) -> String {
        let mail = "Your mail stays in your email account."
        guard let erasesAt else { return mail }
        return "\(mail) Your Plainpost Sync data is erased on \(date(erasesAt)) unless you renew."
    }
    public static func grace(pausesAt: Date) -> String {
        "We couldn’t renew Plainpost Sync. It keeps working until \(date(pausesAt))."
    }
    public static let updatePayment = "Update Payment"
    /// Central refused to create a tenant for an account whose access has lapsed.
    public static let accessLapsed = "Your Plainpost Sync subscription has ended, so it can’t be turned on right now."
    public static let accountSuspended = "Plainpost Sync is turned off for this account. Email support@plainpost.dev."
    public static let suspendedBannerTitle = "Plainpost Sync is turned off for this account."
    public static let suspendedBannerDetail = "Your mail stays in your email account. Email support@plainpost.dev."
    public static let emailSupport = "Email Support"
    public static let supportEmailURL = URL(string: "mailto:support@plainpost.dev")!
    public static let openSettings = "Open Settings"

    // Erase
    public static let eraseFinishing = "Finishing up: returning snoozed mail to your inbox."
    public static let eraseDone = "Your messages are deleted now. Backup copies are deleted within 30 days."
    public static let eraseTitle = "Erase Plainpost Sync?"
    public static let eraseMessage = "Mail with a reminder goes back to your inbox and scheduled messages are saved as drafts. Your mail stays in your email accounts."
    public static let eraseFailed = "Erasing didn’t finish. Try again."
    public static let downloadFailed = "Couldn’t download your data. Try again."

    // Start over
    public static let startOverOffer = "Don’t have your other devices? You can start over. Plainpost Sync will be erased 7 days later, unless you open Plainpost on one of them first."
    public static let startOverButton = "Start Over"
    public static let startOverTitle = "Start over?"
    public static let startOverMessage = "Plainpost Sync will be erased in 7 days. Your mail stays in your email accounts. If you find one of your devices before then, open Plainpost on it to keep your data."
    public static let startOverFailed = "Couldn’t start over. Try again."
    public static func startOverScheduled(erasesAt: Date) -> String {
        "Plainpost Sync will be erased on \(date(erasesAt)). If you find one of your devices, open Plainpost on it to keep your data."
    }
    public static func turnOnAgain(platform: Platform) -> String {
        "After that, you can turn on Plainpost Sync again on this \(platform.deviceName)."
    }
    public static func startOverBanner(erasesAt: Date) -> String {
        "Someone chose Start over for your Plainpost Sync. It will be erased on \(date(erasesAt))."
    }
    public static let keepMyData = "Keep My Data"
    public static let startOverCancelled = "Start over was cancelled. Your data stays in Plainpost Sync."
    public static let keepFailed = "Couldn’t keep your data. Try again."

    /// `erasesAt.formatted(date: .long, time: .omitted)` in the device's locale and time zone.
    static func date(_ value: Date) -> String { value.formatted(date: .long, time: .omitted) }

    // Sending limit (Node reason `sending_limit_reached`)
    public enum SendingLimitContext: Equatable, Sendable { case scheduling, sending }
    public static let sendingLimitReason = SendingLimitRefusal.reason
    public static let schedulingLimitReached = SendingLimitRefusal.schedulingMessage
    public static let sendingLimitReached = SendingLimitRefusal.sendingMessage
    /// The words for a Node refusal reason, or nil for any other reason. Send Later's schedule
    /// (`ScheduledSendService`) and the send snackbar (`UndoSendCoordinator`) show them.
    public static func sendingLimitMessage(reason: String, context: SendingLimitContext) -> String? {
        guard reason == sendingLimitReason else { return nil }
        return context == .scheduling ? schedulingLimitReached : sendingLimitReached
    }

    // Mailbox cap (Node reason `mailbox_limit_reached`): adding a mail account past it.
    public static func mailboxLimitReached(limit: Int?) -> String {
        MailboxLimitRefusal.message(name: "Plainpost Sync", limit: limit)
    }

    // A hosted Node's words where your own server's say "Sync Node" or speak of Tailscale or the
    // server (NodeWording). Sentences that only swap the name use NodeWording's phrases instead.
    public static let calendarNeedsSync = "Turn on Plainpost Sync to set up Google Calendar or CalDAV."
    /// Plainpost Sync offers Calendar: a Node that answers it's off or unsupported is a passing state.
    public static let calendarNotNow = "Calendar isn’t available right now. Try again later."
    public static let googleCalendarNotNow = "Google Calendar can’t be connected right now. You can use CalDAV instead."
    public static let invitationsNotNow = "Responding to invitations isn’t available right now. Try again later."
    public static let snoozeNoExtraFolders = "Couldn't set a reminder: Plainpost Sync doesn't sync extra folders for this account."
    /// The mailbox status line where your own server would say "Update your Sync Node" (users
    /// never manage Plainpost Sync).
    public static let notAvailableNow = "Plainpost Sync isn’t available right now"
    public static let notOnTitle = "Plainpost Sync is off"
    public static func erasedDetail(device: String) -> String {
        "Its mail accounts were removed from this \(device). Turn on Plainpost Sync again, or join with a code."
    }
    public static let checkConnection = "Check your internet connection and try again."
    public static let cantReach = "Can’t reach Plainpost Sync. Check your internet connection and try again."
    /// The Node's device history couldn't be matched to this device's (a fork, or a Node further behind than this
    /// device keeps): the copy says it couldn't be matched, never that it forked.
    public static let devicesDontMatchTitle = "Device history doesn’t match"
    public static func devicesDontMatch(device: String) -> String {
        "Plainpost Sync’s device history couldn’t be matched to this \(device)’s. It may be behind, or have a different history. This \(device) kept its own list. Try again later. If this keeps happening, remove this device and join again with a code."
    }
    public static func serverDevicesDontMatch(device: String) -> String {
        "Your server’s device history couldn’t be matched to this \(device)’s. It may be behind, for example restored from an old backup, or have a different history. This \(device) kept its own list. Check your server before you add or remove devices."
    }
    public static func alreadyConnectedElsewhere(device: String) -> String {
        "This \(device) is already connected to another account."
    }
    public static let devicesFooter = "Devices that use Plainpost Sync. Add a Device shows a code your other device scans or opens."
    public static let removeDeviceFooter = "Remove stops this device getting your mail from Plainpost Sync. To use it again, it joins with a code from one of your devices."
    public static let addDeviceInstructions = "On your other device, open Plainpost, choose Turn on Plainpost Sync, then Join with a Code. Scan this code, or send the link with Share."
    /// Where Turn on isn't offered: Join with a Code alone.
    public static let addDeviceJoinInstructions = "On your other device, open Plainpost and choose Join with a Code. Scan this code, or send the link with Share."
    public static let joinPromptNewDevice = "Approve only if you’re adding this device yourself. It will get your mail from Plainpost Sync."
    public static let notificationsFooter = "Notifications come through Plainpost’s push service. Turning them on asks you to sign in with Apple once. Your mail stays in Plainpost Sync."
    /// Own-server push, whichever way it's held. iPhone only ever says this: no price and no
    /// way to buy, in any storefront (§8.3).
    public static func ownServerNotifications(on: Bool) -> String {
        "Notifications for your own server are \(on ? "on" : "off")"
    }
    /// A Mac showing off may offer Turn on, once the add-on is on offer (P3-6). iPhone never.
    public static func ownServerOffersTurnOn(platform: Platform, offered: Bool) -> Bool {
        platform == .mac && offered
    }
    // Buying (P3-6)
    public static let subscribeTitle = "Keep your mail moving when your devices are off"
    public static func planName(_ product: String) -> String {
        switch product {
        case "hosted_monthly": "Monthly"
        case "hosted_yearly": "Yearly"
        case "push_monthly": "Notifications for your own server, monthly"
        case "push_yearly": "Notifications for your own server, yearly"
        default: "Plainpost Sync"
        }
    }
    /// StoreKit's own words for price and period, never typed by hand.
    public static func offerLine(_ offer: HostedOffer) -> String {
        guard let days = offer.freeTrialDays else { return "\(offer.displayPrice)/\(offer.period). Cancel anytime in Settings." }
        return "Free for \(days) days, then \(offer.displayPrice)/\(offer.period). Cancel anytime in Settings."
    }
    public static let autoRenewStatement = "Your subscription renews automatically until you cancel it, at least a day before the period ends."
    /// Each merchant's rule: the App Store's day ahead, the web's any time before (apps review M8).
    public static func autoRenewStatement(platform: AccountPlatform) -> String {
        platform == .macos ? "Your subscription renews automatically until you cancel it, any time before it renews." : autoRenewStatement
    }
    /// The Mac's trial words, only when Central says its checkout gives one (apps review I1).
    public static func webTrialLine(_ billing: HostedBilling?) -> String? {
        guard let days = billing?.trialDays else { return nil }
        return "Free for \(days) days. You see the price before you pay."
    }
    /// Paying twice with one of them on the web, on iPhone: where, with no link (§8.3, apps review I3).
    public static let payingTwiceOnIPhone = "Manage the other one on your Mac. Its receipt email says how too."
    public static let pricesUnavailable = "Prices aren’t available right now. Try again later."
    /// Paid at the App Store and not yet taken: it is kept, and posted again at the next launch.
    public static let paymentNotRecorded = "Your payment went through. Plainpost Sync finishes setting it up by itself the next time you open Plainpost, so don’t buy it again."
    public static let termsLabel = "Terms"
    public static let privacyLabel = "Privacy"
    public static let termsURL = URL(string: "https://plainpost.dev/terms")!
    /// A web-paying person's iPhone. No button, no link (§8.3, index C9).
    public static func webRenewalOnIPhone(until date: Date?) -> String {
        guard let date else { return "We couldn’t renew Plainpost Sync." }
        return "We couldn’t renew Plainpost Sync. It keeps working until \(PlainpostSyncCopy.date(date))."
    }
    public static let appleRenewalOnMac = "Manage it in the App Store on your iPhone."
    public static let manage = "Manage"
    public static let choosePlan = "Choose a plan"
    /// P3-5's ruling: no price, no link.
    public static func betaEnding(_ date: Date) -> String {
        "Your free Plainpost Sync beta ends on \(PlainpostSyncCopy.date(date)). Choose a plan to keep using it. Your mail stays in your email account."
    }
    public static let payingTwice = "You’re paying twice"
    public static func planRow(_ source: HostedBilling.Source) -> String {
        let name = planName(source.product)
        switch (source.state, source.renewsAt) {
        case (.trial, let date?): return "\(name). Free until \(PlainpostSyncCopy.date(date))"
        case (.active, let date?): return "\(name). Renews on \(PlainpostSyncCopy.date(date))"
        default: return name
        }
    }
    /// Settings' plan rows: each live plan, then "paying twice" when Central says so. Empty with
    /// billing off or nothing live.
    public static func planLines(_ billing: HostedBilling?) -> [String] {
        guard let billing else { return [] }
        let lines = billing.sources.filter(\.isLive).map(planRow)
        return billing.payingTwice && !lines.isEmpty ? lines + [payingTwice] : lines
    }
    // What erase and move do to a subscription.
    public static func eraseConfirmation(billing: HostedBilling?) -> String {
        guard let line = eraseSubscriptionLine(billing) else { return eraseMessage }
        return eraseMessage + " " + line
    }
    public static let eraseAppleSubscription = "Erasing doesn’t cancel your subscription. Manage it in the App Store."
    public static let eraseWebSubscription = "Your subscription stops at the end of this period."
    public static func eraseSubscriptionLine(_ billing: HostedBilling?) -> String? {
        let live = billing?.sources.filter { $0.isHosted && $0.isLive } ?? []
        if live.contains(where: { $0.kind == .apple }) { return eraseAppleSubscription }
        return live.isEmpty ? nil : eraseWebSubscription
    }
    public static func eraseOffersManage(_ billing: HostedBilling?) -> Bool {
        billing?.sources.contains { $0.isHosted && $0.isLive && $0.kind == .apple } ?? false
    }
    public static let moveOutSubscription = "Your Plainpost Sync subscription keeps running until you cancel it."
    public static func moveOutSubscriptionLine(_ billing: HostedBilling?) -> String? {
        billing?.sources.contains { $0.isHosted && $0.isLive } == true ? moveOutSubscription : nil
    }
    public static let recoveredAfterEraseText = "Your subscription renewed, but your Plainpost Sync data was erased after the pause. Turn on Plainpost Sync to start again."
    /// A subscription that recovers after the erase: Apple retries for up to 60 days, the erase comes at about 46 (index C12).
    /// Only a lapse's erase: after the person's own, or a start over, nothing renewed or paused (apps review I4).
    public static func recoveredAfterErase(_ status: HostedStatus) -> String? {
        guard status.tenant?.state == .erased, let billing = status.billing, billing.lapseErased, billing.sources.contains(where: { $0.isHosted && $0.isLive }) else { return nil }
        return recoveredAfterEraseText
    }
    public static let purchaseElsewhere = "This purchase belongs to another Plainpost Sync account."
    public static let purchaseWaiting = "Waiting for approval"
    public static let purchaseFailed = "That didn’t go through. Try again."
    public static let restorePurchases = "Restore Purchases"
    public static let nothingToRestore = "There’s nothing to restore on this Apple ID."
    public static let notificationsUnavailable = "Plainpost Sync can’t send notifications yet. Try again later."
    public static func moveExplanation(includesGmail: Bool) -> String {
        "Plainpost Sync gets each account’s saved password and syncs its mail from now on." + (includesGmail ? " Gmail accounts use an app password." : "")
    }
    public static let featureNotAvailable = "Not available yet"
    public static let notConnected = "Plainpost Sync isn’t connected on this device."

    // Links
    public static let appPasswordsURL = URL(string: "https://myaccount.google.com/apppasswords")!
    public static let twoStepVerificationURL = URL(string: "https://myaccount.google.com/signinoptions/twosv")!
    public static let privacyURL = URL(string: "https://plainpost.dev/privacy")!
}
