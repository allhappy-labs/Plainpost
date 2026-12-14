import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostServiceIPC
#if canImport(UIKit)
import UIKit
#endif

/// The Node-account page's words, on both platforms: short, plain sentences with no
/// internal terms (no "genesis", "offer", "chain" or "epoch").
enum NodeAccountCopy {
    /// What this device is called in a sentence: "Mac", "iPhone" or "iPad".
    @MainActor
    static var thisDevice: String {
        #if os(macOS)
        "Mac"
        #else
        UIDevice.current.userInterfaceIdiom == .pad ? "iPad" : "iPhone"
        #endif
    }

    static let eraseConfirmation = "ERASE SYNC NODE"
    static let eraseTitle = "Erase Your Server?"
    static let eraseMessage = "Your server deletes its copy of your mail, its sign-ins and its devices, and every device stops using it. Mail at your provider isn’t touched. This can’t be undone.\n\nType \(eraseConfirmation) to confirm."

    // MARK: Stop Using

    static let stopUsingTitle = "Stop Using This Server?"
    static let stopUsingButton = "Stop Using This Server…"
    /// The leave-or-erase card's rows: a title and its explanation, then the button (the Mac's
    /// short beside the title; the iPhone's a row of its own, so it names what it does).
    static let stopUsingRowTitle = "Stop using this server"
    static var stopUsingRowButton: String { FormPlatform.current == .mac ? "Stop Using…" : stopUsingButton }
    static let eraseRowTitle = "Erase your server"
    static let removeDeviceRowTitle = "Remove this device"
    static var removeDeviceRowButton: String { FormPlatform.current == .mac ? "Remove…" : "Remove Device…" }
    static var eraseRowButton: String { FormPlatform.current == .mac ? "Erase…" : "Erase Your Server…" }
    static let eraseExplanation = "Deletes your mail, sign-ins and devices from it. Mail at your provider stays."
    static let stopUsingConfirm = "Stop Using"
    @MainActor
    static var stopUsingMessage: String { stopUsingMessage(device: thisDevice) }
    static func stopUsingMessage(device: String) -> String {
        "Your server and its data stay as they are, and this \(device) can join again later."
    }
    @MainActor
    static var stopUsingFooter: String { stopUsingFooter(device: thisDevice) }
    static func stopUsingFooter(device: String) -> String {
        "This \(device) goes back to syncing mail directly. Your server isn’t changed."
    }
    /// Node-backed accounts kept without a membership (`PlainpostNodeAccountState.membershipMissing`).
    /// Neutral on purpose: an older build's Stop Using that left accounts unreleased looks the same here as a
    /// membership that was lost (both cleared the Keychain alike, with no record of the choice).
    static func membershipMissingTitle(device: String, wording: NodeWording) -> String {
        "This \(device) has no \(wording.productName) details"
    }
    static func membershipMissingDetail(device: String, wording: NodeWording) -> String {
        "Its mail accounts from \(wording.yourName) were kept as they are, and they don’t sync until you choose. Reconnect this \(device) to pick up where it left off. If you stopped using it on this \(device), choose Stop Using to finish, and they sync directly."
    }

    // MARK: When the Node last heard from a device (issue 4)

    // MARK: Memberships

    static let membershipsTitle = "Memberships"
    static let membershipsFooter = "The rest of this page is about the membership marked On This Page: its devices, notifications and actions. Choose another to show it here. Each one has its own devices and mail."
    static let membershipShowHint = "Shows this membership on this page."
    static let membershipUnknownServer = "Server not connected here"
    static let membershipShown = "On This Page"
    static let membershipEnded = "Ended"

    /// A live membership's Node's client status in the Memberships list (#76: each membership syncs on its own); nil
    /// for none to show.
    static func membershipStatus(_ status: String?) -> String? {
        switch status {
        case "connected": "Connected"
        case "connectedDirectly": "Connected directly"
        case "reconnectRequired": "Needs reconnecting"
        case "updateRequired": "Server needs an update"
        case "appUpdateRequired": "Update Plainpost"
        case "clockWrong": "Check the date and time"
        case "unknown": "Not checked yet"
        default: nil
        }
    }
    static let membershipPersonal = "Personal"
    static let membershipTeam = "Team"
    static let membershipAdmin = "Admin"
    static let membershipMember = "Member"

    /// One mail address under two memberships: no server can see it across them, so the device says so.
    static func sharedAddressWarning(_ addresses: [String]) -> String {
        let list = ListFormatter.localizedString(byJoining: addresses)
        let verb = addresses.count == 1 ? "is" : "are"
        return "\(list) \(verb) in more than one membership. Each server syncs it on its own, so its mail can show twice and rules can run twice. Remove it from all but one."
    }

    static let deviceActive = "Active"
    static func deviceLastSeen(days: Int) -> String {
        switch days {
        case 0: "Last seen today"
        case 1: "Last seen yesterday"
        default: "Last seen \(days) days ago"
        }
    }
    static func deviceNotSeen(days: Int) -> String { "Not seen for \(days) days" }
    static let deviceNotSeenHint = "Removing it stops notifications to it."

    // MARK: Reconnect

    static let reconnectWorking = "Reconnecting…"
    static let reconnectAddressTitle = "Server Address"
    static let reconnectAddressPlaceholder = "https://"
    static let reconnectContinue = "Reconnect"
    static func reconnectAddressMessage(device: String) -> String {
        "Enter your server’s address. Plainpost checks it against what this \(device) already trusts."
    }
    static func reconnectNoChain(device: String, wording: NodeWording) -> String {
        "This \(device) has nothing saved to reconnect with. If \(wording.yourName) still lists it, remove this \(device) on another device and join again with a code, or use a code from your server’s setup tool. Or stop using \(wording.yourName) here."
    }
    /// Under Reconnect on the setup page (no membership here, but a saved chain that lists this device).
    static func reconnectFromSetUpFooter(device: String, wording: NodeWording) -> String {
        "This \(device) still has \(wording.theName)’s details. Reconnect it to pick up where it left off, with no code."
    }
    static let reconnectChooseTitle = "Choose the server to reconnect to."
    static func reconnectChoice(_ choice: PlainpostNodeReconnectChoice) -> String {
        choice.host ?? "Server \(choice.nodeID.prefix(8))"
    }
    static func reconnectInsteadOfRecovery(device: String, wording: NodeWording) -> String {
        "\(wording.yourNameCapitalized) still has this \(device), so it doesn’t need the recovery key. Reconnect it instead."
    }
    static func notKnownTitle(device: String) -> String { "Your server was reset or no longer knows this \(device)" }
    static func notKnownDetail(device: String) -> String {
        "Set it up again with a new Server Setup file, or stop using it on this \(device)."
    }
    static var explanation: String { SyncNodeOverview.explanation }
    static let importFailed = "The Server Setup file couldn’t be read. Check the file and try again."
    /// Your own server only: a hosted Node isn't on a tailnet.
    static let tailscaleHint = "Is Tailscale on? Your server is on your tailnet, so this device needs Tailscale turned on to reach it."
    // The entry's three ways in: a title, and the line under it on the iPhone's cards.
    static let entrySetUpTitle = "Set Up Your Own Server"
    static let entrySetUpDetail = "From your server’s setup file."
    static let entryJoinDetail = "From your other device."
    static let entryRecoveryKeyDetail = "With the 24 words you saved."
    static let entryFooter = "Set up your own server with the Server Setup file from its setup tool, or join one you already use with a code from another device."

    // MARK: Notifications (Batch 7)

    static let notificationsTitle = "Notifications"
    static func notificationsFooter(_ wording: NodeWording = .current) -> String {
        wording.isHosted
            ? PlainpostSyncCopy.notificationsFooter
            : "Notifications come through Plainpost’s push service. Turning them on asks you to sign in with Apple once. Your mail stays on your server."
    }
    static let notificationsNeedServer = "Notifications need Plainpost’s push service. Everything else works without it."
    static let notificationsServerTooOld = "Plainpost’s push service doesn’t support this yet."
    static func notificationsNodeTooOld(_ wording: NodeWording = .current) -> String {
        wording.isHosted ? PlainpostSyncCopy.notificationsUnavailable : "Your server can’t send notifications yet. Update it, then try again."
    }
    static let notificationsStopped = "Notifications stopped. Turn them on again."
    /// The row's status once the Node's link stopped working.
    static let notificationsStoppedStatus = "Stopped"
    static let notificationsOn = "On"
    static let notificationsOff = "Off"
    static let notificationsChecking = "Checking…"
    /// The row's value. On your own server a link whose signed list has no push reads off.
    /// Plainpost Sync's own devices keep theirs: push there follows the tenant, through a pause.
    static func notificationsValue(features: [String], wording: NodeWording = .current) -> String {
        wording.isHosted || features.contains(CentralLinkCapability.push) ? notificationsOn : notificationsOff
    }
    /// Off on your own server still has a way forward: linking again takes what's held now.
    static func notificationsOffersTurnOn(features: [String], wording: NodeWording = .current) -> Bool {
        !wording.isHosted && !features.contains(CentralLinkCapability.push)
    }
    /// The plain line under it, on your own server only.
    static func notificationsOwnServerLine(features: [String], wording: NodeWording = .current) -> String? {
        wording.isHosted ? nil : PlainpostSyncCopy.ownServerNotifications(on: features.contains(CentralLinkCapability.push))
    }
    static let notificationsTurningOff = "Turning off…"
    static let notificationsTurningOn = "Turning on…"
    static let notificationsTurnOn = "Turn On…"
    static let notificationsTurnOff = "Turn Off"
    static let notificationsCheckFailed = "Plainpost couldn’t verify the push service’s answer, so notifications weren’t turned on."
    static func notificationsServerMismatch(_ wording: NodeWording = .current) -> String {
        "\(wording.yourNameCapitalized) uses a different Plainpost server than this device, so notifications can’t be turned on here."
    }

    /// What Plainpost's push service includes, one line (display only).
    static func included(_ features: [String]) -> String? {
        let names = features.map { feature in feature == CentralLinkCapability.push ? "push notifications" : feature }
        guard !names.isEmpty else { return nil }
        return "Included: " + names.joined(separator: ", ")
    }

    /// A failed Turn On at Plainpost's server.
    @MainActor
    static func notificationsMessage(for error: Error, wording: NodeWording = .current) -> String {
        switch error {
        case CentralLinkFailure.notConfigured: notificationsNeedServer
        case CentralLinkFailure.unsupported: notificationsServerTooOld
        case CentralLinkFailure.centralMismatch: notificationsServerMismatch(wording)
        case CentralLinkFailure.untrusted: notificationsCheckFailed
        case CentralLinkFailure.unreachable: "Can’t reach Plainpost’s push service. Check your internet connection and try again."
        case CentralLinkFailure.refused: "Plainpost’s push service didn’t accept the sign-in. Try again."
        default: "Notifications couldn’t be turned on. Nothing was changed. Try again."
        }
    }

    /// The question before a link's join is sent.
    @MainActor
    static func joinConfirmation(host: String?, replacesEnded: Bool) -> [String] {
        var lines = [host.map { "Join your server at \($0)?" } ?? "Join your server from this link?"]
        lines.append("This \(thisDevice) will ask your other device to approve it.")
        if replacesEnded { lines.append("This \(thisDevice) stops using the server it was removed from.") }
        return lines
    }

    /// The approver's prompt: "Olha's MacBook Pro (Mac) wants to join your Sync Node".
    static func joinPrompt(label: String, platform: String, wording: NodeWording = .current) -> String {
        "\(label) (\(platformName(platform)))\(joinPromptTail(wording))"
    }

    /// The prompt after the device's name and platform.
    static func joinPromptTail(_ wording: NodeWording = .current) -> String { " wants to join \(wording.yourName)" }

    static let serverAdditionsTitle = "Can your server change your devices by itself?"
    static let serverAdditionsMessage = "Your server’s setup tool can add or remove a device without any of yours approving it, which helps if you lose them all. Whoever runs the server could use it too. You can’t change this later."
    static let serverAdditionsNo = "No, only my devices"
    static let serverAdditionsYes = "Yes, let the setup tool"

    static func joinPromptDetail(existingMember: Bool, wording: NodeWording = .current) -> String {
        existingMember
            ? "It’s already one of your devices. Approve to connect it again."
            : wording.isHosted ? PlainpostSyncCopy.joinPromptNewDevice : "Approve only if you’re adding this device yourself. It will get your server’s mail."
    }

    static func platformName(_ platform: String) -> String {
        switch platform {
        case AccountPlatform.macos.rawValue: "Mac"
        case AccountPlatform.ios.rawValue: "iPhone or iPad"
        // A platform this build doesn't name (Android, Windows, …): trust v2 lets any device join.
        default: "device"
        }
    }

    /// A role as the page says it.
    static func roleName(_ role: String?) -> String {
        switch role {
        case "admin": "Admin"
        case "member": "Member"
        default: "Unknown role"
        }
    }

    /// What a role means, under Make Admin / Make Member.
    static let roleFooter = "Admins add and remove anyone’s devices, change roles, download the account’s data, back it up and erase it. Members manage their own devices. The change applies to every device of this person."

    static func roleChangeReason(name: String) -> String { "Change the role of \(name)" }

    /// Why a member's page has no Erase: only an admin may erase the account.
    static let eraseAdminOnly = "Only an admin can erase this account. Ask an admin to do it."
    /// Why a member can't download the account's data (owner decision 2026-11-20: export is admin only).
    static let downloadAdminOnly = "Only an admin can download this account’s data. Ask an admin to do it."
    /// Why a member can't back up the server on demand (owner decision 2026-11-20: backup is admin only).
    static let backupAdminOnly = "Only an admin can back up this account. Ask an admin to do it."

    static func deviceName(_ device: PlainpostNodeAccountState.Device) -> String {
        if let label = device.label, !label.isEmpty { return label }
        switch device.platform {
        case AccountPlatform.macos.rawValue: return "Mac"
        case AccountPlatform.ios.rawValue: return "iPhone or iPad"
        default: return "Other device"
        }
    }

    static func approveReason(label: String, wording: NodeWording = .current) -> String { "Add \(label) to \(wording.yourName)" }
    static func removeReason(name: String, wording: NodeWording = .current) -> String { "Remove \(name) from \(wording.yourName)" }
    static var eraseReason: String { "Erase \(NodeWording.current.yourName)" }

    static func expiresIn(_ remaining: TimeInterval) -> String {
        let seconds = max(0, Int(remaining.rounded(.up)))
        return String(format: "Expires in %d:%02d", seconds / 60, seconds % 60)
    }

    static func notice(_ notice: PlainpostNodeAccountState.Notice) -> String {
        let name = notice.deviceLabel ?? notice.platform.map(platformName) ?? "A device"
        switch notice.kind {
        case .addedBySetupTool: return "\(name) was added from your server’s setup tool."
        case .removedBySetupTool: return "\(name) was removed with your server’s setup tool."
        case .addedByRecoveryKey: return PlainpostSyncCopy.recoveryKeyUsedNotice(platform: notice.platform.map(platformName) ?? "device", chosenName: notice.deviceLabel, date: notice.date)
        case .recoveryKeyAdded: return PlainpostSyncCopy.recoveryKeyAddedNotice(by: notice.deviceLabel, date: notice.date)
        case .recoveryKeyRemoved: return PlainpostSyncCopy.recoveryKeyRemovedNotice(by: notice.deviceLabel, date: notice.date)
        case .addedByMember:
            let by = notice.byLabel.map { " by \($0)" } ?? ""
            return "\(name) was added\(by). If you don’t recognise it, remove it."
        case .roleChanged:
            return "\(notice.byLabel ?? "An admin") changed a person’s role to \(roleName(notice.role).lowercased())."
        }
    }

    /// A label the Node accepts: the device's name, or the platform word.
    @MainActor
    static func validLabel(_ name: String) -> String {
        var label = String(name.unicodeScalars.filter { !($0.value < 0x20 || $0.value == 0x7f || ($0.value >= 0x80 && $0.value < 0xa0)) })
        while label.utf8.count > NodeAccountLimits.maximumLabelBytes { label.removeLast() }
        return NodeAccountLimits.validLabel(label) ? label : thisDevice
    }

    /// A failed join, with the Tailscale hint when the Node couldn't be reached.
    @MainActor
    static func joinMessage(for failure: PlainpostNodeTrustFailure, wording: NodeWording = .current) -> String {
        switch failure {
        case .unreachable: wording.isHosted ? PlainpostSyncCopy.cantReach : "Can’t reach your server. \(tailscaleHint)"
        case .expired: "This code has expired. Ask for a new one on your other device."
        case .refused, .notAdmitted: "\(wording.yourNameCapitalized) didn’t accept this code. Ask for a new one on your other device."
        default: message(for: failure, wording: wording)
        }
    }

    @MainActor
    static func message(for failure: PlainpostNodeTrustFailure, wording: NodeWording = .current) -> String {
        let device = thisDevice
        let yourAtStart = wording.yourNameCapitalized
        switch failure {
        case .notAuthenticated: return "Confirm it’s you to continue."
        case .expired: return "The code expired. Make a new one."
        case .invalidCode: return "That isn’t a Plainpost join code. Copy the whole link and try again."
        case .refused: return "\(yourAtStart) didn’t accept this change. Try again."
        case .alreadyMember:
            return wording.isHosted ? PlainpostSyncCopy.alreadyConnectedElsewhere(device: device) : "This \(device) already uses another server."
        case .notAdmitted: return "\(yourAtStart) didn’t let this \(device) in."
        case .unreachable:
            return wording.isHosted ? PlainpostSyncCopy.cantReach : "Can’t reach your server. Check that it’s running and that Tailscale is on."
        case .unavailable: return "\(yourAtStart) isn’t ready. Try again in a moment."
        case .untrusted: return "Plainpost couldn’t verify \(wording.yourNamePossessive) answer."
        // The words a refused action shows for the same reason (`NodeSyncProblemReason.clientUpdateRequired`).
        case .appUpdateRequired: return "This version of Plainpost is too old for \(wording.yourName). Update Plainpost."
        case .notMember: return "This \(device) isn’t connected to \(wording.aName)."
        case .cannotRemoveThisDevice: return "This \(device) can’t remove itself. Remove it from another device."
        case .cannotRemoveNode: return "\(wording.theNameCapitalized) itself can’t be removed."
        case .notAdmin: return "Only an admin can do this. Ask an admin to do it."
        case .lastAdmin: return "Every account needs at least one admin. Make someone else an admin first."
        case .updateRequired: return "This change needs a newer version of Plainpost. Update Plainpost on this \(device) and on \(wording.yourName)."
        case .wrongServerSetup: return "This Server Setup file can’t set up \(wording.yourName). Create a new one with \(wording.yourNamePossessive) setup tool."
        case .setUpRefused: return "\(wording.theNameCapitalized) is already set up. Join it with a code from one of your devices."
        case .confirmationMismatch: return "Type \(eraseConfirmation) to confirm."
        case .eraseNeedsOperator: return "Your server is waiting for its owner to confirm no other backup copy is kept. Erase again after that."
        case .noDeviceIdentity: return "Plainpost couldn’t prepare this \(device). Try again."
        case .busy: return "Plainpost is finishing another change. Try again in a moment."
        case .invalidName: return "This \(device)’s name can’t be used as its name on \(wording.theName). Change the \(device)’s name and try again."
        case .notificationsUnavailable: return notificationsNodeTooOld(wording)
        case .linkRefused: return "\(yourAtStart) didn’t accept Plainpost’s push service. Try again."
        case .reconnectNoChain: return reconnectNoChain(device: device, wording: wording)
        case .reconnectNeedsAddress: return reconnectAddressMessage(device: device)
        case .reconnectWrongAddress: return "That isn’t a server address. Check it and try again."
        case .reconnectRemoved: return "\(yourAtStart) removed this \(device). Join again with a code, or stop using it here."
        case .reconnectNotRecognizedAtAddress: return "The server at that address didn’t recognise this \(device). Check the address and try again."
        case .reconnectNotRecognized: return "\(yourAtStart) didn’t recognise this \(device). Check it’s the same server, or join again with a code."
        case .reconnectOtherServer: return "This \(device)’s saved details are for a different server than its kept accounts. Join that server with a code, or stop using it here."
        case .reconnectChoose: return reconnectChooseTitle
        }
    }
}

extension SyncNodeOverview {
    /// What a Node-account page says first (§6.5).
    struct NodeAccountInput: Equatable {
        var state: PlainpostNodeAccountState?
        var isChecking = false
        var setUp: NodeAccountPageModel.Activity = .idle
        var join: NodeAccountPageModel.JoinFlow = .idle
        /// "Mac", "iPhone" or "iPad"; this device's word when nil.
        var device: String?
        /// `NodeWording.current` when nil.
        var wording: NodeWording?
        /// This build offers Turn on Plainpost Sync (`PlainpostSyncModel.Dependencies.turnOnOffered`).
        var turnOnOffered = false
        /// Reconnect is running.
        var reconnecting = false
    }

    @MainActor
    init(nodeAccount input: NodeAccountInput) {
        var input = input
        if input.device == nil { input.device = NodeAccountCopy.thisDevice }
        if input.wording == nil { input.wording = .current }
        self = Self.nodeAccount(input)
    }

    static func nodeAccount(_ input: NodeAccountInput) -> SyncNodeOverview {
        let device = input.device ?? "Mac"
        let wording = input.wording ?? .selfHost
        let hosted = wording.isHosted
        let your = wording.yourName, yourAtStart = wording.yourNameCapitalized
        // A hosted Node isn't set up from a Server Setup file: Turn on where it's offered, else nothing.
        let startActions: [Action] = hosted ? (input.turnOnOffered ? [.turnOnPlainpostSync] : []) : [.setUpSyncNode, .joinWithCode]
        guard let state = input.state else {
            return SyncNodeOverview(state: .loading, title: "Checking \(your)…", symbol: "server.rack", showsProgress: true)
        }
        if input.setUp == .working || (state.setUpPending && state.membership != .member) {
            return SyncNodeOverview(state: .connecting, title: "Setting up \(your)…", detail: ["Keep Plainpost open while this finishes."], symbol: "server.rack", showsProgress: true)
        }
        if !hosted, state.membership == .member, state.sync == .notKnown {
            return SyncNodeOverview(
                state: .notKnown, title: NodeAccountCopy.notKnownTitle(device: device),
                detail: [NodeAccountCopy.notKnownDetail(device: device)],
                tint: .attention, symbol: "questionmark.circle.fill", actions: [.setUpAgain, .stopUsingServer],
                showsProgress: input.isChecking
            )
        }
        switch state.membership {
        case .unreadable:
            return SyncNodeOverview(
                state: .failed, title: "\(wording.productName) unavailable",
                detail: ["Plainpost couldn’t read this \(device)’s \(wording.productName) details. Try again."],
                tint: .failure, symbol: "exclamationmark.triangle.fill", actions: [.tryAgain]
            )
        case .none:
            if state.joinPending || input.join == .waiting {
                return SyncNodeOverview(
                    state: .connecting, title: "Waiting for approval",
                    detail: ["Approve this \(device) on the device that showed the code."],
                    symbol: "server.rack", showsProgress: true
                )
            }
            if state.membershipMissing {
                return SyncNodeOverview(
                    state: .membershipMissing, title: NodeAccountCopy.membershipMissingTitle(device: device, wording: wording),
                    detail: [NodeAccountCopy.membershipMissingDetail(device: device, wording: wording)],
                    tint: .failure, symbol: "exclamationmark.triangle.fill", actions: [.reconnectThisDevice, .joinWithCode, .stopUsingServer],
                    showsProgress: input.reconnecting, actionsDisabled: input.reconnecting
                )
            }
            return SyncNodeOverview(state: .notSetUp, title: hosted ? PlainpostSyncCopy.notOnTitle : "Not Set Up", detail: [explanation(for: wording)], symbol: "server.rack", actions: startActions)
        case .erased:
            return SyncNodeOverview(
                state: .notSetUp, title: "\(wording.productName) erased",
                detail: [hosted ? PlainpostSyncCopy.erasedDetail(device: device) : "Its mail accounts were removed from this \(device). Set up a new server, or join one with a code."],
                symbol: "server.rack", actions: startActions
            )
        case .removed:
            return SyncNodeOverview(
                state: .removed, title: "This \(device) was removed",
                detail: ["Another device removed it from \(your). To use it again, join with a code from one of your devices."],
                tint: .attention, symbol: "minus.circle.fill", actions: [.joinWithCode]
            )
        case .member:
            break
        }
        guard state.hasSession else {
            return SyncNodeOverview(
                state: .joinAvailable, title: "This \(device) isn’t connected",
                detail: ["It’s still one of your devices. Get a code from another device to connect it."],
                tint: .attention, symbol: "arrow.triangle.2.circlepath", actions: [.connectThisDevice]
            )
        }
        switch state.sync {
        case .unreachable?:
            return SyncNodeOverview(
                state: .unreachable, title: "Can’t reach \(your)",
                detail: hosted ? [PlainpostSyncCopy.checkConnection] : [unreachableDetail, "Check that Tailscale is on, on this \(device) and on your server."],
                tint: .attention, symbol: "wifi.exclamationmark", actions: [.retry],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .notReady?, .notKnown?:
            // Plainpost Sync's own page says what to do when it no longer knows this device.
            return SyncNodeOverview(
                state: .notReady, title: "Not ready yet",
                detail: ["\(yourAtStart) answered with a problem. Try again in a moment."],
                tint: .attention, symbol: "exclamationmark.circle.fill", actions: [.retry],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .failed?:
            return SyncNodeOverview(
                state: .failed, title: "Couldn’t check \(your)",
                detail: ["Its answer didn’t pass Plainpost’s checks, so this \(device) kept what it had."],
                tint: .failure, symbol: "xmark.octagon.fill", actions: [.retry],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .fork?:
            return SyncNodeOverview(
                state: .failed, title: PlainpostSyncCopy.devicesDontMatchTitle,
                detail: [hosted ? PlainpostSyncCopy.devicesDontMatch(device: device) : PlainpostSyncCopy.serverDevicesDontMatch(device: device)],
                tint: .failure, symbol: "exclamationmark.shield.fill", actions: [.retry],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .updateRequired?:
            return SyncNodeOverview(
                state: .notReady, title: "Update Plainpost",
                detail: ["Another device changed this account with a newer version of Plainpost. Update Plainpost on this \(device) to keep using \(your)."],
                tint: .attention, symbol: "arrow.down.circle.fill", actions: [.retry],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .rollback(let resent, let waiting)?:
            var detail = ["\(yourAtStart) was restored from an older backup and is missing recent device changes."]
            if resent > 0 { detail.append("This \(device) sent back the changes it made.") }
            if waiting { detail.append("Open Plainpost on your other devices so they can send theirs.") }
            return SyncNodeOverview(
                state: .rollbackDetected, title: "\(yourAtStart) was restored",
                detail: detail, tint: .attention, symbol: "clock.arrow.circlepath", actions: [.sendAgain],
                showsProgress: input.isChecking, actionsDisabled: input.isChecking
            )
        case .current?, nil:
            return SyncNodeOverview(
                state: .connected, title: "Connected", detail: state.host.map { [$0] } ?? [],
                tint: .positive, symbol: "checkmark.circle.fill", showsProgress: input.isChecking
            )
        }
    }
}
