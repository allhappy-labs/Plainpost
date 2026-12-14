import PlainpostCore
import SwiftUI

/// "Connecting your accounts" (spec §6.1 step 9): every account still on this device with a
/// checkbox, the Gmail app-password step inline under a Gmail row, and the Google Calendar row
/// (both apps). Continue moves the ticked accounts; once every ticked row is done it calls
/// `onContinue` (the flow's `finishAccounts()`), and the flow moves on to Ready.
struct PlainpostSyncChecklistView: View {
    @ObservedObject var checklist: PlainpostSyncChecklistModel
    let platform: PlainpostSyncCopy.Platform
    let onContinue: @MainActor () -> Void
    @State private var continuing = false

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
            ForEach(checklist.rows) { row in
                PlainpostSyncAccountRow(checklist: checklist, row: row, platform: platform)
            }
            if let calendar = checklist.calendar {
                calendarRow(calendar)
            }
            HStack {
                Spacer()
                Button(PlainpostSyncCopy.continueButton) {
                    continuing = true
                    Task {
                        await checklist.connectSelected()
                        continuing = false
                        onContinue()
                    }
                }
                .buttonStyle(.plainpost(.primary))
                .disabled(continuing || isBusy)
                .accessibilityIdentifier("plainpost-sync.accounts.continue")
            }
        }
    }

    private var isBusy: Bool {
        checklist.rows.contains { $0.state == .connecting } || checklist.calendar?.state == .connecting
    }

    @ViewBuilder
    private func calendarRow(_ calendar: PlainpostSyncChecklistModel.CalendarRow) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            ValueActionRow {
                Text(PlainpostSyncCopy.googleCalendar).fontWeight(.medium)
            } action: {
                switch calendar.state {
                case .connecting:
                    ProgressView().controlSize(.small)
                case .connected:
                    Image(systemName: "checkmark.circle.fill").foregroundStyle(PlainpostTokens.Palette.accent)
                case .idle, .failed:
                    Button(PlainpostSyncCopy.connectShort) { Task { await checklist.connectCalendar() } }
                        .accessibilityLabel(PlainpostSyncCopy.connectGoogleCalendar)
                        .accessibilityIdentifier("plainpost-sync.calendar.connect")
                }
            }
            Text(PlainpostSyncChecklistModel.CalendarRow.note).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
            if case .failed(let message) = calendar.state {
                StatusMessage(.error, message)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("plainpost-sync.calendar")
    }
}

/// One account: its checkbox, its address, what happened to it, and the Gmail step.
private struct PlainpostSyncAccountRow: View {
    @ObservedObject var checklist: PlainpostSyncChecklistModel
    let row: PlainpostSyncChecklistModel.Row
    let platform: PlainpostSyncCopy.Platform

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                Button {
                    checklist.toggle(row.id)
                } label: {
                    Image(systemName: row.isSelected ? "checkmark.square.fill" : "square")
                        .foregroundStyle(row.isEnabled ? AnyShapeStyle(PlainpostTokens.Palette.accent) : AnyShapeStyle(.tertiary))
                }
                .buttonStyle(.plain)
                .disabled(!row.isEnabled || !canToggle)
                .accessibilityLabel(row.email)
                .accessibilityAddTraits(row.isSelected ? .isSelected : [])
                .accessibilityIdentifier("plainpost-sync.account.\(row.email).checkbox")
                // A worded status trails the address where both fit whole, else goes under it; an icon
                // (the spinner, the tick) stays trailing.
                ValueActionRow(alignment: .firstTextBaseline) {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                        Text(row.email)
                        if let note = row.note {
                            Text(note).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
                        }
                    }
                } action: {
                    wordedStatus
                }
                iconStatus
            }
            if case .needsAppPassword(let message) = row.state {
                PlainpostSyncGmailStep(checklist: checklist, accountID: row.id, message: message)
                    .padding(.leading, PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.xs)
            }
            if let notKept = row.notKeptHere {
                StatusMessage(.warning, notKept, size: .compact)
                    .padding(.leading, PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.xs)
                    .accessibilityIdentifier("plainpost-sync.account.\(row.email).not-kept")
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("plainpost-sync.account.\(row.email)")
    }

    private var canToggle: Bool {
        switch row.state {
        case .connecting, .connected, .switchPending: false
        default: true
        }
    }

    @ViewBuilder
    private var iconStatus: some View {
        switch row.state {
        case .connecting:
            ProgressView().controlSize(.small)
        case .connected, .switchPending:
            Image(systemName: "checkmark.circle.fill").foregroundStyle(PlainpostTokens.Palette.accent)
        default:
            EmptyView()
        }
    }

    @ViewBuilder
    private var wordedStatus: some View {
        switch row.state {
        case .leftOnDevice where row.note == nil:
            // A row with a note already says it stays.
            Text(PlainpostSyncCopy.staysOnDevice(email: row.email, platform: platform))
                .font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
        case .failed(let message):
            StatusMessage(.error, message, size: .compact)
        case .needsAdminConsent(let link):
            PlainpostSyncAskAdminButton(link: link)
        default:
            EmptyView()
        }
    }
}

/// "Ask your IT admin": what the organization has to do, and the link to send.
struct PlainpostSyncAskAdminButton: View {
    let link: URL
    @State private var presented = false

    var body: some View {
        Button(PlainpostSyncCopy.askAdminTitle) { presented = true }
            .font(PlainpostTokens.Typography.caption)
            .accessibilityIdentifier("plainpost-sync.ask-admin")
            .sheet(isPresented: $presented) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
                    Text(PlainpostSyncCopy.askAdminTitle).font(PlainpostTokens.Typography.headline)
                    Text(PlainpostSyncCopy.askAdminMessage).font(PlainpostTokens.Typography.callout)
                    ShareLink(PlainpostSyncCopy.shareAdminLink, item: link)
                        .accessibilityIdentifier("plainpost-sync.ask-admin.share")
                    Button(PlainpostSyncCopy.done) { presented = false }
                        .accessibilityIdentifier("plainpost-sync.ask-admin.done")
                }
                .padding(PlainpostTokens.Spacing.xl)
                .presentationDetents([.medium, .large])
            }
    }
}

/// The Gmail step (spec §8.1): why an app password is needed, the two Google pages, the field,
/// the sign-in alert note, and the ways to leave the account on this device. The pasted password
/// lives only in this step's field and is cleared the moment it is submitted.
private struct PlainpostSyncGmailStep: View {
    @ObservedObject var checklist: PlainpostSyncChecklistModel
    let accountID: AccountID
    let message: String?
    @State private var password = ""

    private let step = PlainpostSyncChecklistModel.gmailStep

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Text(step.message).font(PlainpostTokens.Typography.callout)
            // Both links in one slot, so they keep their order stacked.
            ActionButtonRow(spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs, spreads: false) {
                EmptyView()
            } primary: {
                Link(step.openAppPasswords, destination: step.appPasswords)
                    .accessibilityIdentifier("plainpost-sync.gmail.app-passwords")
                Link(step.turnItOnFirst, destination: step.twoStepVerification)
                    .accessibilityIdentifier("plainpost-sync.gmail.two-step")
            }
            .font(PlainpostTokens.Typography.callout)
            // The field and Continue on one line while the field keeps a usable width, else Continue under it.
            ViewThatFits(in: .horizontal) {
                HStack {
                    passwordField.frame(minWidth: 180)
                    continueButton.fixedSize()
                }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    passwordField
                    continueButton
                }
            }
            if let message {
                StatusMessage(.error, message)
                    .accessibilityIdentifier("plainpost-sync.gmail.message")
            }
            Text(step.signInAlertNote).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
            ActionButtonRow(spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs, spreads: false) {
                EmptyView()
            } primary: {
                Button(step.notNow) { checklist.leaveOnDevice(accountID) }
                    .accessibilityIdentifier("plainpost-sync.gmail.not-now")
                Button(step.organizationBlocks) { checklist.leaveOnDevice(accountID) }
                    .accessibilityIdentifier("plainpost-sync.gmail.organization-blocks")
            }
            .buttonStyle(.plainpost(.link, size: .inline))
            .font(PlainpostTokens.Typography.callout)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("plainpost-sync.gmail")
    }

    private var passwordField: some View {
        PlainpostTextField(
            step.prompt, text: $password, kind: .password, identifier: "plainpost-sync.gmail.password",
            onSubmit: submit)
    }

    private var continueButton: some View {
        Button(PlainpostSyncCopy.continueButton, action: submit)
            .buttonStyle(.plainpost(.secondary))
            .disabled(password.isEmpty)
            .accessibilityIdentifier("plainpost-sync.gmail.continue")
    }

    private func submit() {
        let pasted = password
        password = ""
        guard !pasted.isEmpty else { return }
        Task { await checklist.submitAppPassword(pasted, for: accountID) }
    }
}
