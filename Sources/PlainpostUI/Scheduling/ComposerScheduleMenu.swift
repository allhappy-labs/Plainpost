import PlainpostCore
import SwiftUI

/// What compose's schedule menu shows, from the From account's availability.
struct ComposerScheduleMenuState: Equatable {
    enum Item: Equatable {
        case sendLater(enabled: Bool, footnote: String?)
        case remindMe(title: String, enabled: Bool, footnote: String?)
        case removeReminder
    }

    let sendLater: SyncNodeFeatureAvailability
    let followUp: SyncNodeFeatureAvailability
    let hasReminder: Bool
    let reminderText: String?

    init(sendLater: SyncNodeFeatureAvailability, followUp: SyncNodeFeatureAvailability, hasReminder: Bool, reminderText: String?) {
        self.sendLater = sendLater
        self.followUp = followUp
        self.hasReminder = hasReminder
        self.reminderText = reminderText
    }

    @MainActor
    init(composer: ComposerViewModel) {
        self.init(
            sendLater: composer.sendLaterAvailability, followUp: composer.followUpAvailability,
            hasReminder: composer.followUpAt != nil, reminderText: composer.followUpSummary
        )
    }

    /// Where the device runs them (`ScheduleAvailabilityCopy`'s device lines): the platform's row.
    var platform: PlainpostDevicePlatform = .current

    /// Send Later's footnote: the device line on a Direct account this device sends for (the Mac), the reason while
    /// the Node can't be reached, else none (`ScheduleAvailabilityCopy.footnote`).
    var sendLaterFootnote: String? { ScheduleAvailabilityCopy.footnote(.sendLater, availability: sendLater, platform: platform) }
    var followUpFootnote: String? { ScheduleAvailabilityCopy.footnote(.followUps, availability: followUp, platform: platform) }

    var items: [Item] {
        var items: [Item] = []
        switch sendLater {
        case .hidden: break
        case .unavailable: items.append(.sendLater(enabled: false, footnote: sendLaterFootnote))
        // On the device (a Direct account on the Mac, CR-12) it says it sends from this Mac.
        case .available, .availableOnDevice: items.append(.sendLater(enabled: true, footnote: sendLaterFootnote))
        }
        let title = hasReminder ? "Reminder: \(reminderText ?? "")" : "Remind Me…"
        switch followUp {
        case .hidden: break
        case .unavailable: items.append(.remindMe(title: title, enabled: false, footnote: followUpFootnote))
        case .available, .availableOnDevice:
            items.append(.remindMe(title: title, enabled: true, footnote: followUpFootnote))
            if hasReminder { items.append(.removeReminder) }
        }
        return items
    }
}

/// Send Later… and Remind Me…, for the iPhone header menu, the long-press on Send, and the
/// Mac Send button's menu.
public struct ComposerScheduleMenuItems: View {
    let composer: ComposerViewModel
    @Binding var showsSendLater: Bool
    @Binding var showsRemindMe: Bool

    public init(composer: ComposerViewModel, showsSendLater: Binding<Bool>, showsRemindMe: Binding<Bool>) {
        self.composer = composer
        _showsSendLater = showsSendLater
        _showsRemindMe = showsRemindMe
    }

    public var body: some View {
        let state = ComposerScheduleMenuState(composer: composer)
        ForEach(Array(state.items.enumerated()), id: \.offset) { _, item in
            switch item {
            case let .sendLater(enabled, footnote):
                Button { showsSendLater = true } label: {
                    Label("Send Later…", systemImage: "clock.arrow.circlepath")
                    if let footnote { Text(footnote) }
                }
                .disabled(!enabled || !composer.canSendLater)
                .accessibilityIdentifier("compose.sendLater")
            case let .remindMe(title, enabled, footnote):
                Button { showsRemindMe = true } label: {
                    Label(title, systemImage: "bell")
                    if let footnote { Text(footnote) }
                }
                .disabled(!enabled || !composer.canRemindMe)
                .accessibilityIdentifier("compose.remindMe")
            case .removeReminder:
                Button("Remove Reminder", role: .destructive) { composer.setFollowUp(nil) }
                    .accessibilityIdentifier("compose.removeReminder")
            }
        }
    }
}

extension View {
    /// The two time pickers behind compose's schedule menu. `onScheduled` closes compose.
    public func composerSchedulePickers(
        composer: ComposerViewModel,
        showsSendLater: Binding<Bool>,
        showsRemindMe: Binding<Bool>,
        onScheduled: @escaping () -> Void
    ) -> some View {
        self
            .timePresetPicker(isPresented: showsSendLater, title: "Send Later", purpose: .sendLater) { date in
                Task { @MainActor in
                    if await composer.sendLater(at: date) { onScheduled() }
                }
            }
            .modifier(ComposeRemindMePicker(composer: composer, isPresented: showsRemindMe))
    }
}

/// The Mac Send control: a Send button (Save, while a scheduled message is edited in place)
/// with a separate disclosure menu beside it holding Send Later and Remind Me, when the From
/// account offers either. The shortcut sits on the button alone, so it always sends. Callers
/// style it; `onDone` closes compose once the message is sent, scheduled or saved.
public struct ComposerSendControl: View {
    let composer: ComposerViewModel
    let usesSendShortcut: Bool
    let onDone: () -> Void
    @Environment(\.scenePhase) private var scenePhase
    @State private var showsSendLater = false
    @State private var showsRemindMe = false

    public init(composer: ComposerViewModel, usesSendShortcut: Bool = false, onDone: @escaping () -> Void) {
        self.composer = composer
        self.usesSendShortcut = usesSendShortcut
        self.onDone = onDone
    }

    public var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs) {
            sendButton
            if composer.offersScheduleMenu {
                Menu {
                    ComposerScheduleMenuItems(composer: composer, showsSendLater: $showsSendLater, showsRemindMe: $showsRemindMe)
                } label: {
                    Image(systemName: "chevron.down")
                }
                .menuIndicator(.hidden)
                .accessibilityLabel("Schedule")
                .accessibilityIdentifier("compose.scheduleMenu")
            }
        }
        .composerSchedulePickers(composer: composer, showsSendLater: $showsSendLater, showsRemindMe: $showsRemindMe, onScheduled: onDone)
        // The Node may go to fallback, or come back, while compose is open: the gate's own
        // changes refresh the composer, and so do opening compose and coming back to the app.
        .onAppear { composer.refreshSchedulingAvailability() }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active { composer.refreshSchedulingAvailability() }
        }
    }

    @ViewBuilder
    private var sendButton: some View {
        let button = Button {
            Task { @MainActor in
                if await composer.performSendAction() { onDone() }
            }
        } label: {
            Label(composer.sendActionTitle, systemImage: composer.sendActionSymbol(sending: "paperplane.fill"))
        }
        .disabled(!composer.canPerformSendAction)
        .accessibilityIdentifier("compose.send")
        if usesSendShortcut {
            button
                .keyboardShortcut("d", modifiers: [.command, .shift])
                .help("Send (\u{21E7}\u{2318}D)")
        } else {
            button
        }
    }
}

/// Compose's Remind Me: the same picker as a conversation's (the Mac's popover, the iPhone's sheet), typed time
/// included, with the follow-up's own Alert me and Remove Reminder under its rows.
private struct ComposeRemindMePicker: ViewModifier {
    let composer: ComposerViewModel
    @Binding var isPresented: Bool

    func body(content: Content) -> some View {
        #if os(macOS)
        content.popover(isPresented: $isPresented, attachmentAnchor: .point(UnitPoint(x: 0.2, y: 0.97)), arrowEdge: .top) {
            ComposeRemindMePopover(composer: composer, close: { isPresented = false })
        }
        #else
        content.sheet(isPresented: $isPresented) {
            ComposeRemindMeSheet(composer: composer, close: { isPresented = false })
        }
        #endif
    }
}

#if os(iOS)
private struct ComposeRemindMeSheet: View {
    let composer: ComposerViewModel
    let close: () -> Void

    var body: some View {
        RemindMeSheet(
            picker: RemindMePickerModel.forCompose(setFollowUp: { composer.setFollowUp($0) }, parser: composer.reminderDateParser),
            close: close,
            footer: AnyView(footer)
        )
    }

    private var footer: some View {
        Section {
            Toggle(isOn: Binding(get: { composer.followUpAlerts }, set: { composer.followUpAlerts = $0 })) {
                Label("Alert Me", systemImage: "bell")
            }
            .accessibilityIdentifier("remind.compose.alertMe")
            if composer.followUpAt != nil {
                Button("Remove Reminder", role: .destructive) {
                    composer.setFollowUp(nil)
                    close()
                }
                .accessibilityIdentifier("remind.compose.remove")
            }
        }
    }
}
#endif

#if os(macOS)
private struct ComposeRemindMePopover: View {
    let composer: ComposerViewModel
    let close: () -> Void
    @StateObject private var picker: RemindMePickerModel

    init(composer: ComposerViewModel, close: @escaping () -> Void) {
        self.composer = composer
        self.close = close
        _picker = StateObject(wrappedValue: RemindMePickerModel.forCompose(
            setFollowUp: { composer.setFollowUp($0) }, parser: composer.reminderDateParser
        ))
    }

    var body: some View {
        RemindMePopover(model: picker, close: close, footer: AnyView(footer))
    }

    private var footer: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Toggle("Alert me", isOn: Binding(get: { composer.followUpAlerts }, set: { composer.followUpAlerts = $0 }))
                .toggleStyle(.switch)
                .controlSize(.small)
                .accessibilityIdentifier("remindMe.alertMe")
            if composer.followUpAt != nil {
                Button("Remove Reminder") {
                    composer.setFollowUp(nil)
                    close()
                }
                .buttonStyle(.plain)
                .foregroundStyle(PlainpostTokens.CommandPopover.destructiveText)
                .accessibilityIdentifier("remindMe.compose.remove")
            }
        }
        .font(PlainpostTokens.Typography.body)
        .foregroundStyle(PlainpostTokens.CommandPopover.primaryText)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .padding(.vertical, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
    }
}
#endif
