import PlainpostCore
import PlainpostServiceIPC
import SwiftUI
#if os(iOS)
import UIKit
#endif

/// How a Node account's device is named on its Devices list, with no raw platform values.
enum TrustedDevicePresentation {
    @MainActor
    static func name(_ device: PlainpostNodeAccountState.Device) -> String {
        if let label = device.label, !label.isEmpty { return label }
        if device.platform == "macos" { return device.isThisDevice ? "This Mac" : "Mac" }
        if device.platform == "ios" { return device.isThisDevice ? thisIOSDevice : "iPhone or iPad" }
        // Trust v2 lets any device join; one this build doesn't name is another device.
        return "Other device"
    }

    /// The device's person's role, on an account with more than one person (nil otherwise).
    static func role(_ device: PlainpostNodeAccountState.Device, showsRoles: Bool) -> String? {
        guard showsRoles, let role = device.role else { return nil }
        return NodeAccountCopy.roleName(role)
    }

    /// The tag beside the current device's name ("This Mac", "This iPhone"), only when a
    /// custom name replaced that wording.
    @MainActor
    static func tag(_ device: PlainpostNodeAccountState.Device) -> String? {
        guard device.isThisDevice, let label = device.label, !label.isEmpty else { return nil }
        return device.platform == "macos" ? "This Mac" : thisIOSDevice
    }

    static func symbol(_ device: PlainpostNodeAccountState.Device) -> String {
        switch device.platform {
        case "macos": "desktopcomputer"
        case "ios": "iphone"
        default: "laptopcomputer.and.iphone"
        }
    }

    /// What a device's row and page say about when the Node last heard from it (issue 4).
    struct Activity: Equatable {
        /// "Active", "Last seen 3 days ago", "Not seen for 23 days".
        let status: String
        /// Not heard from for `staleAfterDays` or more.
        let isStale: Bool
        /// Why Remove helps, for a stale iPhone or iPad (the Node pushes only to those).
        let hint: String?
    }

    /// A device the Node hasn't heard from for this many days or more says so.
    static let staleAfterDays = 14

    /// Whole UTC days from the day the Node last heard from `device` to `now`'s UTC day (the
    /// Node gives a UTC day, never a time). Nil when unknown (an older Node, a failed read, a
    /// device it never heard from) and for this device, which is never "not seen". A day
    /// ahead of `now` (a clock behind the Node's) counts as today.
    static func daysSinceSeen(_ device: PlainpostNodeAccountState.Device, now: Date) -> Int? {
        guard !device.isThisDevice, let day = device.lastSeenDay, day.utf8.count == 10 else { return nil }
        let parts = day.split(separator: "-", omittingEmptySubsequences: false).compactMap { Int($0) }
        guard parts.count == 3 else { return nil }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        guard let seen = calendar.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2])),
              let days = calendar.dateComponents([.day], from: seen, to: calendar.startOfDay(for: now)).day
        else { return nil }
        return max(0, days)
    }

    static func activity(_ device: PlainpostNodeAccountState.Device, now: Date) -> Activity {
        guard let days = daysSinceSeen(device, now: now) else {
            return Activity(status: NodeAccountCopy.deviceActive, isStale: false, hint: nil)
        }
        guard days >= staleAfterDays else {
            return Activity(status: NodeAccountCopy.deviceLastSeen(days: days), isStale: false, hint: nil)
        }
        return Activity(status: NodeAccountCopy.deviceNotSeen(days: days), isStale: true,
                        hint: device.platform == "ios" ? NodeAccountCopy.deviceNotSeenHint : nil)
    }

    /// The current iOS device's name, without "iPhone" on an iPad.
    @MainActor
    private static var thisIOSDevice: String {
        #if os(iOS)
        UIDevice.current.userInterfaceIdiom == .pad ? "This iPad" : "This iPhone"
        #else
        "This iPhone or iPad"
        #endif
    }
}

/// A device on the Node account's Devices list: platform icon, its name with a "This Mac"
/// tag when renamed, and when the Node last heard from it ("Not seen for 23 days" and why
/// Remove helps, once it's been a while).
public struct TrustedDeviceRow: View {
    let device: PlainpostNodeAccountState.Device
    let now: Date

    public init(device: PlainpostNodeAccountState.Device, now: Date = Date()) {
        self.device = device
        self.now = now
    }

    public var body: some View {
        let activity = TrustedDevicePresentation.activity(device, now: now)
        HStack(spacing: PlainpostTokens.Spacing.m) {
            IconTile(
                symbol: TrustedDevicePresentation.symbol(device),
                tint: device.isThisDevice ? PlainpostTokens.Palette.statusSuccess : PlainpostTokens.Palette.accent,
                size: FormPlatform.current == .mac ? .small : .regular
            )
            .accessibilityHidden(true)

            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                    Text(TrustedDevicePresentation.name(device))
                    if let tag = TrustedDevicePresentation.tag(device) {
                        PlainpostChip(text: tag)
                    }
                }
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                // The row's subtitle, as a kit row's: warning-coloured once it hasn't been seen for a while.
                Text(activity.status)
                    .font(PlainpostTokens.Typography.caption)
                    .foregroundStyle(activity.isStale ? PlainpostTokens.Palette.statusWarning : PlainpostTokens.Palette.secondaryText)
                if let hint = activity.hint {
                    Text(hint)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            Spacer(minLength: 0)
        }
        .accessibilityElement(children: .combine)
    }
}

/// One device of the Node account: its name, and Remove… for another device, which
/// confirms here and then asks for local authentication (`remove`). No Remove when `remove`
/// is nil (the device list can't change now). A device the list no longer has says so.
public struct TrustedDeviceDetailPage: View {
    let device: PlainpostNodeAccountState.Device
    let isRemoved: Bool
    let isWorking: Bool
    let errorMessage: String?
    let remove: (@MainActor () -> Void)?
    /// An account with more than one person shows each device's role; an admin may change another person's.
    let showsRole: Bool
    let changeRole: (@MainActor (String) -> Void)?
    let now: Date
    @State private var confirmingRemoval = false

    public init(
        device: PlainpostNodeAccountState.Device,
        isRemoved: Bool = false,
        isWorking: Bool,
        errorMessage: String?,
        now: Date = Date(),
        showsRole: Bool = false,
        changeRole: (@MainActor (String) -> Void)? = nil,
        remove: (@MainActor () -> Void)?
    ) {
        self.showsRole = showsRole
        self.changeRole = changeRole
        self.now = now
        self.device = device
        self.isRemoved = isRemoved
        self.isWorking = isWorking
        self.errorMessage = errorMessage
        self.remove = remove
    }

    public var body: some View {
        let activity = TrustedDevicePresentation.activity(device, now: now)
        SettingsSubpage(TrustedDevicePresentation.name(device)) {
            let changesRole = !isRemoved && changeRole != nil && device.role != nil
            FormSection(footer: changesRole ? NodeAccountCopy.roleFooter : (isRemoved ? nil : activity.hint)) {
                FormValueRow("Name", value: TrustedDevicePresentation.name(device))
                    .accessibilityIdentifier("account-security.device-detail.name")
                FormValueRow("Status", value: activity.status)
                    .accessibilityIdentifier("account-security.device-detail.status")
                if let role = TrustedDevicePresentation.role(device, showsRoles: showsRole) {
                    // The role, with the change beside it where this device may make it.
                    FormActionRow {
                        HStack(spacing: FormMetrics.rowSpacing) {
                            FormRowLabel("Role")
                            Spacer(minLength: 0)
                            Text(role).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        }
                        .accessibilityElement(children: .combine)
                        .accessibilityIdentifier("account-security.device-detail.role")
                    } secondary: {
                        EmptyView()
                    } primary: {
                        if changesRole, let changeRole, let current = device.role {
                            FormButton(current == "admin" ? "Make Member" : "Make Admin",
                                       identifier: "account-security.device-detail.change-role") {
                                changeRole(current == "admin" ? "member" : "admin")
                            }
                            .disabled(isWorking)
                        }
                    }
                }
                if isRemoved {
                    FormStatus(.note, "This device was removed.")
                        .accessibilityIdentifier("account-security.device-detail.removed")
                }
            }
            if !isRemoved, !device.isThisDevice, remove != nil {
                FormSection {
                    FormActionRow(NodeAccountCopy.removeDeviceRowTitle, subtitle: NodeWording.current.isHosted
                        ? PlainpostSyncCopy.removeDeviceFooter
                        : "Stops this device getting your server’s mail. To use it again, it joins with a code from one of your devices.") {
                        FormButton(NodeAccountCopy.removeDeviceRowButton, role: .destructive, isWorking: isWorking,
                                   identifier: "account-security.device-detail.remove") { confirmingRemoval = true }
                    }
                    if isWorking {
                        FormStatus(.working, "Removing…")
                    }
                    if let errorMessage {
                        FormStatus(.error, errorMessage)
                    }
                }
            } else if let errorMessage {
                FormSection { FormStatus(.error, errorMessage) }
            }
        }
        #if os(iOS)
        .navigationBarTitleDisplayMode(.inline)
        #endif
        .confirmationDialog(
            "Remove \(TrustedDevicePresentation.name(device))?",
            isPresented: $confirmingRemoval,
            titleVisibility: .visible
        ) {
            Button("Remove", role: .destructive) { remove?() }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("You’ll confirm with Face ID, Touch ID or your passcode.")
        }
    }
}
