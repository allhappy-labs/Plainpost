import PlainpostCore
import SwiftUI

extension ComposerScheduleMenuState {
    /// One row of the Send ▾ sheet.
    enum SendOption: Equatable {
        case sendLaterPreset(TimePreset, enabled: Bool)
        /// Pick date… for Send Later; disabled with the reason while the Node is unreachable.
        case pickSendLaterDate(enabled: Bool, footnote: String?)
        /// "If nobody replies within 3 days": a reminder three days after it goes.
        case remindIfNoReply(date: Date, enabled: Bool, footnote: String?)
        case pickReminderDate(title: String, enabled: Bool, footnote: String?)
        case removeReminder
    }

    /// How long Remind Me's preset waits for a reply.
    static let noReplyInterval: TimeInterval = 3 * 86_400

    /// The sheet's rows, from the same availability as the menu, so Send Later and reminders
    /// stay hidden for a Direct account (and a Node without them) and show disabled with the
    /// reason while the Node is unreachable. `presets` are Send Later's time presets for now.
    /// The sheet's footer under Send Later and under Remind Me: where this device runs them (a Direct account on the
    /// Mac), nil otherwise. A reason the Node can't be reached sits on the rows instead.
    var sendOptionFooters: (sendLater: String?, reminder: String?) {
        (sendLater == .availableOnDevice ? sendLaterFootnote : nil, followUp == .availableOnDevice ? followUpFootnote : nil)
    }

    func sendOptions(canSendLater: Bool, canRemind: Bool, presets: [TimePreset], now: Date) -> [SendOption] {
        var rows: [SendOption] = []
        switch sendLater {
        case .hidden: break
        case let .unavailable(reason):
            rows.append(.pickSendLaterDate(enabled: false, footnote: reason))
        case .available, .availableOnDevice:
            rows += presets.map { .sendLaterPreset($0, enabled: canSendLater) }
            rows.append(.pickSendLaterDate(enabled: canSendLater, footnote: nil))
        }
        let title = hasReminder ? "Reminder: \(reminderText ?? "")" : "Pick date…"
        switch followUp {
        case .hidden: break
        case let .unavailable(reason):
            rows.append(.remindIfNoReply(date: now.addingTimeInterval(Self.noReplyInterval), enabled: false, footnote: reason))
            rows.append(.pickReminderDate(title: title, enabled: false, footnote: reason))
        case .available, .availableOnDevice:
            rows.append(.remindIfNoReply(date: now.addingTimeInterval(Self.noReplyInterval), enabled: canRemind, footnote: nil))
            rows.append(.pickReminderDate(title: title, enabled: canRemind, footnote: nil))
            if hasReminder { rows.append(.removeReminder) }
        }
        return rows
    }
}

/// The send options, after Superhuman's Remind Me sheet: a centred title with a round ✕, then
/// grouped cards of lowercase choices with their times on the right. For a Sync Node account,
/// Send Later's presets and "pick a date and time", and Remind Me's "in 3 days" and "pick a
/// date and time", with a card saying when the reminder comes back (if no reply) and whether
/// it alerts. Send itself stays the send button. The iPhone sheet is as tall as its rows
/// (scrolling only past the screen); the Mac shows the same in a popover. The pickers open
/// from compose once this has closed (`pick`).
struct ComposeSendOptionsSheet: View {
    /// A Direct account: Send Later and reminders come with Plainpost Sync or your own server.
    static func needsSyncNote(_ wording: NodeWording = .current, turnOnOffered: Bool = PlainpostSyncAvailability.isTurnOnOffered()) -> String {
        "Send Later and Remind Me need an account on \(RemindMeFeature.directAccountNeeds(wording, turnOnOffered: turnOnOffered))."
    }

    enum Picker { case sendLater, reminder }

    let composer: ComposerViewModel
    /// Sends at a preset's time; the host closes compose once it's scheduled.
    let sendLater: (Date) -> Void
    /// Opens a time picker after this sheet closes.
    let pick: (Picker) -> Void
    /// Send Separately, where the host offers it here.
    var sendSeparately: (() -> Void)? = nil
    /// Just Send Later's or Remind Me's choices: the + menu's item of that name.
    var only: Picker? = nil
    @Environment(\.dismiss) private var dismiss
    @State private var now = Date()
    @State private var contentHeight: CGFloat = 320

    private var rows: [ComposerScheduleMenuState.SendOption] {
        ComposerScheduleMenuState(composer: composer).sendOptions(
            canSendLater: composer.canSendLater, canRemind: composer.canRemindMe,
            presets: TimePresetResolver.presets(now: now, calendar: .autoupdatingCurrent, locale: .autoupdatingCurrent, purpose: .sendLater),
            now: now
        )
    }

    var body: some View {
        let rows = rows
        let footers = ComposerScheduleMenuState(composer: composer).sendOptionFooters
        ScrollView {
            VStack(alignment: .leading, spacing: 20) {
                header
                if only != nil {
                    EmptyView()
                } else if composer.sendsAsSeparateMessages {
                    separateSection
                } else if let sendSeparately, composer.canSendSeparately {
                    card {
                        action("send separately", trailingSymbol: "person.2", enabled: true,
                               identifier: "compose.sendSeparately") {
                            dismiss()
                            sendSeparately()
                        }
                    }
                }
                let later = rows.filter(\.isSendLater)
                if !later.isEmpty, only != .reminder {
                    section(only == nil ? "send later" : nil, rows: later, footer: footers.sendLater)
                }
                let remind = rows.filter(\.isReminder)
                if !remind.isEmpty, only != .sendLater {
                    section(only == nil ? "remind me" : nil, rows: remind, footer: nil)
                    reminderModeCard(enabled: remind.contains { $0.isEnabled })
                    if let footer = footers.reminder {
                        Text(footer)
                            .font(.footnote)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .padding(.horizontal, 16)
                            .accessibilityIdentifier("compose.sendOptions.reminderFooter")
                    }
                }
                if rows.isEmpty, sendSeparately == nil || !composer.canSendSeparately {
                    Text(Self.needsSyncNote())
                        .font(.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .frame(maxWidth: .infinity, alignment: .center)
                        .multilineTextAlignment(.center)
                        .padding(.horizontal, 12)
                        .accessibilityIdentifier("compose.sendOptions.unavailable")
                }
            }
            .padding(.horizontal, PlainpostTokens.Metrics.pageMargin)
            .padding(.top, 14)
            .padding(.bottom, 24)
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { contentHeight = $0 }
        }
        .scrollBounceBehavior(.basedOnSize)
        .background(PlainpostTokens.Palette.groupedBackground)
        #if os(iOS)
        .presentationDetents([.height(contentHeight)])
        .presentationDragIndicator(.hidden)
        .presentationCornerRadius(28)
        .presentationBackground(PlainpostTokens.Palette.groupedBackground)
        #else
        .frame(width: 340, height: min(contentHeight, 560))
        #endif
        .onAppear { now = Date() }
        .accessibilityIdentifier("compose.sendOptions")
    }

    /// A restored Send Separately sends one message per recipient again; this undoes that.
    private var separateSection: some View {
        VStack(alignment: .leading, spacing: 8) {
            card {
                action("send as one message", trailingSymbol: "person.2", enabled: true,
                       identifier: "compose.sendAsOneMessage") {
                    composer.sendAsOneMessage()
                    dismiss()
                }
            }
            Text("Send Separately gives each recipient a message of their own.")
                .font(.footnote)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .padding(.horizontal, 16)
        }
    }

    private var header: some View {
        ZStack {
            Text(title)
                .font(PlainpostTokens.Typography.headline)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
            HStack {
                Button { dismiss() } label: {
                    Image(systemName: "xmark")
                }
                .buttonStyle(.plainpostIcon(.glass, diameter: Self.closeSize))
                .accessibilityLabel("Close")
                .accessibilityIdentifier("compose.sendOptions.close")
                Spacer()
            }
        }
        .frame(minHeight: Self.closeSize)
    }

    private var title: String {
        switch only {
        case .sendLater: "Send Later"
        case .reminder: "Remind Me"
        case nil: "Send Options"
        }
    }

    private static var closeSize: CGFloat {
        #if os(macOS)
        28
        #else
        40
        #endif
    }

    private func card<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        VStack(spacing: 0) { content() }
            .background(PlainpostTokens.Palette.groupedCardFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.sheet, style: .continuous))
    }

    private func section(_ title: String?, rows: [ComposerScheduleMenuState.SendOption], footer: String?) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            if let title {
                Text(title)
                    .font(PlainpostTokens.Typography.caption.weight(.medium))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.horizontal, 16)
            }
            card {
                ForEach(Array(rows.enumerated()), id: \.offset) { index, row in
                    rowView(row)
                    if index < rows.count - 1 { separator }
                }
            }
            if let footer {
                Text(footer)
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.horizontal, 16)
            }
        }
    }

    private var separator: some View {
        Rectangle()
            .fill(PlainpostTokens.Palette.hairline)
            .frame(height: 0.5)
            .padding(.horizontal, 16)
    }

    /// When the reminder comes back: only if nobody has replied (the one way Plainpost's
    /// reminders work), and whether it alerts.
    private func reminderModeCard(enabled: Bool) -> some View {
        card {
            HStack {
                Text("if no reply")
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                Spacer(minLength: 8)
                Image(systemName: "checkmark")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold))
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
            }
            .font(Self.rowFont)
            .padding(.horizontal, 16)
            .frame(minHeight: Self.rowHeight)
            .accessibilityElement(children: .combine)
            .accessibilityLabel("Only if nobody replies")
            .accessibilityIdentifier("compose.remindMe.ifNoReply")
            separator
            Button { composer.followUpAlerts.toggle() } label: {
                HStack {
                    Text("alert me")
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    Spacer(minLength: 8)
                    if composer.followUpAlerts {
                        Image(systemName: "checkmark")
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold))
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    }
                }
                .font(Self.rowFont)
                .padding(.horizontal, 16)
                .frame(minHeight: Self.rowHeight)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(!enabled)
            .opacity(enabled ? 1 : 0.45)
            .accessibilityAddTraits(composer.followUpAlerts ? .isSelected : [])
            .accessibilityIdentifier("compose.remindMe.alertMe")
        }
    }

    @ViewBuilder
    private func rowView(_ row: ComposerScheduleMenuState.SendOption) -> some View {
        switch row {
        case let .sendLaterPreset(preset, enabled):
            action(preset.title.lowercased(), trailing: preset.trailingText, enabled: enabled,
                   identifier: "compose.sendLater.\(preset.id.rawValue)") {
                dismiss()
                sendLater(preset.date)
            }
        case let .pickSendLaterDate(enabled, footnote):
            action("pick a date and time", footnote: footnote, chevron: true, enabled: enabled, identifier: "compose.sendLater") {
                dismiss()
                pick(.sendLater)
            }
        case let .remindIfNoReply(date, enabled, footnote):
            let chosen = composer.followUpAt.map { abs($0.timeIntervalSince(date)) < 120 } ?? false
            action("in 3 days",
                   trailing: TimePresetResolver.trailingText(for: date, now: now, calendar: .autoupdatingCurrent,
                                                             locale: .autoupdatingCurrent),
                   footnote: footnote, enabled: enabled, isChosen: chosen,
                   identifier: "compose.remindMe.noReply") {
                composer.setFollowUp(date)
                dismiss()
            }
        case let .pickReminderDate(title, enabled, footnote):
            let hasReminder = composer.followUpAt != nil
            action(hasReminder ? "reminder" : "pick a date and time",
                   trailing: hasReminder ? composer.followUpSummary : nil,
                   footnote: footnote, chevron: true, enabled: enabled, identifier: "compose.remindMe") {
                dismiss()
                pick(.reminder)
            }
            .accessibilityLabel(title)
        case .removeReminder:
            action("remove reminder", enabled: true, isDestructive: true,
                   identifier: "compose.removeReminder") { composer.setFollowUp(nil) }
        }
    }

    private static var rowFont: Font {
        #if os(macOS)
        PlainpostTokens.Typography.body
        #else
        PlainpostTokens.Typography.body
        #endif
    }

    private static var rowHeight: CGFloat {
        #if os(macOS)
        34
        #else
        52
        #endif
    }

    private func action(
        _ title: String, trailing: String? = nil, trailingSymbol: String? = nil, footnote: String? = nil,
        chevron: Bool = false, enabled: Bool, isChosen: Bool = false, isDestructive: Bool = false,
        identifier: String, perform: @escaping () -> Void
    ) -> some View {
        Button(action: perform) {
            HStack(spacing: 10) {
                let titleText = Text(title)
                    .foregroundStyle(isDestructive ? PlainpostTokens.Palette.statusError : PlainpostTokens.Palette.primaryText)
                if let trailing {
                    // The title and its time on one line where both fit whole; else the time
                    // under the title (large text), never cut.
                    VStack(alignment: .leading, spacing: 2) {
                        ValueActionRow(spacing: 8, stackedSpacing: 2) {
                            titleText
                        } action: {
                            Text(trailing).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        }
                        if let footnote {
                            Text(footnote).font(.footnote).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                } else {
                    VStack(alignment: .leading, spacing: 2) {
                        titleText
                        if let footnote {
                            Text(footnote).font(.footnote).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        }
                    }
                    Spacer(minLength: 8)
                }
                if let trailingSymbol {
                    Image(systemName: trailingSymbol).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
                if isChosen {
                    Image(systemName: "checkmark")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                }
                if chevron {
                    Image(systemName: "chevron.right")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                }
            }
            .font(Self.rowFont)
            .padding(.horizontal, 16)
            .frame(maxWidth: .infinity, minHeight: Self.rowHeight, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(!enabled)
        .opacity(enabled ? 1 : 0.45)
        .accessibilityIdentifier(identifier)
    }
}

private extension ComposerScheduleMenuState.SendOption {
    var isEnabled: Bool {
        switch self {
        case let .sendLaterPreset(_, enabled), let .pickSendLaterDate(enabled, _),
             let .remindIfNoReply(_, enabled, _), let .pickReminderDate(_, enabled, _): enabled
        case .removeReminder: true
        }
    }

    var isSendLater: Bool {
        switch self {
        case .sendLaterPreset, .pickSendLaterDate: true
        default: false
        }
    }

    var isReminder: Bool {
        switch self {
        case .remindIfNoReply, .pickReminderDate, .removeReminder: true
        default: false
        }
    }
}
