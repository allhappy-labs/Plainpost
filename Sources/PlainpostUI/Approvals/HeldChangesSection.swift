import SwiftUI

/// The changes an agent asked for that wait for the person (agent-actions #71), above the send requests in Agent
/// Approvals on both apps: one card each, with who asked, what it does, why it waits, and Approve and Decline. The
/// iPhone shows it at the top of the list; the Mac above the requests and their review. Hidden with nothing held.
struct HeldChangesSection: View {
    @ObservedObject var model: HeldChangesModel

    var body: some View {
        if model.isShown {
            VStack(alignment: .leading, spacing: 10) {
                Text(HeldChangesCopy.title)
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("approvals.heldChanges.title")
                if let failure = model.refreshFailure {
                    Label(failure, systemImage: ApprovalsCopy.refreshFailureImage)
                        .font(.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .accessibilityIdentifier("approvals.heldChanges.refresh-failure")
                }
                ForEach(model.rows) { row in
                    HeldChangeCard(
                        row: row,
                        outcome: model.outcome(for: row.id),
                        isActing: model.actingID == row.id,
                        isBusy: model.isWorking,
                        canUndo: model.canUndo(row.id),
                        approve: { Task { await model.approve(row.id) } },
                        deny: { Task { await model.deny(row.id) } },
                        undo: { Task { await model.undo(row.id) } }
                    )
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("approvals.heldChanges")
        }
    }
}

enum HeldChangesCopy {
    static let title = "Changes waiting for you"
    static let explanation = "Nothing changes until you approve it."
}

/// One held change: who asked and when, what it does and to which messages, why it waits, then Decline and Approve
/// while it waits, or how it ended (Approve again for an approved change that didn't finish, Undo for one that ran).
/// The requester, the label and folder names and the messages' subjects and senders are third-party text: shown
/// verbatim, never as markdown or links.
struct HeldChangeCard: View {
    let row: HeldChangeRow
    var outcome: ApprovalOutcome?
    var isActing = false
    var isBusy = false
    var canUndo = false
    var now = Date()
    var approve: () -> Void = {}
    var deny: () -> Void = {}
    var undo: () -> Void = {}
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @State private var showsAllTargets = false

    private var waits: Bool { row.awaitsAnswer(now: now) }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            // Who asked and where it stands on one line where both fit whole; else the status
            // goes under who asked.
            ValueActionRow(alignment: .firstTextBaseline, spacing: 8, stackedSpacing: 2) {
                Text(verbatim: row.requestedLine(now: now))
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            } action: {
                Text(row.statusText(now: now))
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityIdentifier("\(identifier).status")
            }
            Label {
                Text(verbatim: row.headline)
                    .font(.body.weight(.medium))
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
            } icon: {
                Image(systemName: row.movesToTrash ? "trash" : "tray.full")
                    .foregroundStyle(row.movesToTrash ? PlainpostTokens.Palette.statusWarning : PlainpostTokens.Palette.accent)
            }
            .accessibilityIdentifier("\(identifier).headline")
            if !row.targets.isEmpty {
                targetList
            }
            if let reason = row.reason {
                Text(reason)
                    .font(.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
            }
            footer
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(PlainpostTokens.Palette.softFill.opacity(0.5), in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }

    private var identifier: String { "approvals.heldChange.\(row.id)" }

    /// The messages it changes: the first few, then "Show all N" for the rest.
    private var targetList: some View {
        VStack(alignment: .leading, spacing: 6) {
            ForEach(row.shownTargets(all: showsAllTargets)) { target in
                VStack(alignment: .leading, spacing: 1) {
                    Text(verbatim: target.subject)
                        .font(.callout)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .lineLimit(1)
                    Text(verbatim: target.sender)
                        .font(.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(1)
                }
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier("\(identifier).target.\(target.id)")
            }
            if let showAll = row.showAllTitle {
                Button {
                    showsAllTargets.toggle()
                } label: {
                    Text(verbatim: showsAllTargets ? "Show fewer" : showAll)
                        .font(.footnote.weight(.medium))
                }
                .buttonStyle(.plain)
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .accessibilityIdentifier("\(identifier).show-all")
            }
        }
        .padding(.leading, 4)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("\(identifier).targets")
    }

    @ViewBuilder
    private var footer: some View {
        if isActing || outcome != nil || !waits {
            summary
        }
        if !waits, row.isUnfinished {
            HStack(spacing: 8) {
                Spacer(minLength: 0)
                approveAgainButton
            }
        } else if !waits, canUndo {
            HStack(spacing: 8) {
                Spacer(minLength: 0)
                undoButton
            }
        }
        if waits {
            if Self.stacksButtons(dynamicTypeSize) {
                // On an iPhone Approve over Decline, each on the full width; side by side where
                // both fit whole on a wider card.
                ActionButtonRow { declineButton } primary: { approveButton }
            } else {
                HStack(spacing: 8) {
                    Text(HeldChangesCopy.explanation)
                        .font(.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    Spacer(minLength: 8)
                    declineButton
                    approveButton
                }
            }
        }
    }

    /// A phone, and any accessibility size, gives the two buttons the card's width (side by side,
    /// or stacked where they don't fit).
    static func stacksButtons(_ size: DynamicTypeSize) -> Bool {
        #if os(iOS)
        true
        #else
        size.isAccessibilitySize
        #endif
    }

    private var summary: some View {
        HStack(spacing: 6) {
            if isActing {
                ProgressView().controlSize(.small).accessibilityLabel("Working")
            } else if outcome?.isFailure == true {
                Image(systemName: "exclamationmark.circle.fill").foregroundStyle(PlainpostTokens.Palette.statusError)
            }
            Text(verbatim: outcome?.message ?? row.closedText)
                .font(.callout)
                .foregroundStyle(outcome?.isFailure == true ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText)
                .fixedSize(horizontal: false, vertical: true)
                .accessibilityIdentifier("\(identifier).outcome")
        }
    }

    private var declineButton: some View {
        Button(action: deny) {
            Text("Decline").frame(maxWidth: Self.stacksButtons(dynamicTypeSize) ? .infinity : nil)
        }
        .buttonStyle(.plainpost(.secondary, shape: .capsule))
        .disabled(isBusy)
        .accessibilityIdentifier("\(identifier).deny")
    }

    private var approveAgainButton: some View {
        Button(action: approve) {
            Label("Approve again", systemImage: "arrow.clockwise")
        }
        .buttonStyle(.plainpost(.primary, shape: .capsule))
        .disabled(isBusy)
        .accessibilityIdentifier("\(identifier).approve-again")
    }

    private var undoButton: some View {
        Button(action: undo) {
            Label("Undo", systemImage: "arrow.uturn.backward")
        }
        .buttonStyle(.plainpost(.secondary, shape: .capsule))
        .disabled(isBusy)
        .accessibilityIdentifier("\(identifier).undo")
    }

    private var approveButton: some View {
        Button(action: approve) {
            Label("Approve", systemImage: "checkmark")
                .frame(maxWidth: Self.stacksButtons(dynamicTypeSize) ? .infinity : nil)
        }
        .buttonStyle(.plainpost(.primary, shape: .capsule))
        .disabled(isBusy)
        .accessibilityIdentifier("\(identifier).approve")
    }
}
