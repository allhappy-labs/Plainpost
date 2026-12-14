import SwiftUI
import PlainpostCore

/// One agent request's review on both apps, laid out like an open message: its status and who
/// asked, the subject, the envelope, the agent's note and safety checks, the body and its files.
/// Send and Decline sit in a bar at the foot while it waits for review; after, the bar says how
/// it ended. On the Mac it keeps clear of the Ask panel over its trailing side.
struct ApprovalDetailPane: View {
    let item: ApprovalQueueItemModel?
    @ObservedObject var viewModel: ApprovalQueueViewModel
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset

    var body: some View {
        Group {
            if let item {
                VStack(spacing: 0) {
                    ScrollView {
                        ApprovalReviewContent(item: item)
                            .frame(maxWidth: ApprovalDetailLayout.maximumContentWidth, alignment: .leading)
                            .padding(.horizontal, ApprovalDetailLayout.horizontalPadding)
                            .padding(.top, ApprovalDetailLayout.topPadding)
                            .padding(.bottom, 32)
                            .frame(maxWidth: .infinity)
                    }
                    // The Ask panel's margin is the pane's own padding below, not the scroll's.
                    .contentMargins(.trailing, 0, for: .scrollContent)
                    ApprovalReviewBar(
                        item: item,
                        isActing: viewModel.actingRequestID == item.id,
                        isBusy: viewModel.isWorking,
                        outcome: viewModel.outcome(for: item.id),
                        approve: {
                            Task { try? await viewModel.approveUsingConfiguredCredentials(requestID: item.id) }
                        },
                        deny: {
                            Task { try? await viewModel.deny(requestID: item.id) }
                        }
                    )
                }
                .id(item.id)
            } else {
                EmptyState(ApprovalsCopy.selectTitle, systemImage: ApprovalsCopy.systemImage,
                               message: ApprovalsCopy.selectMessage, tint: MailEmptyStateTint.done)
                    .accessibilityIdentifier("approvals.detail.empty")
            }
        }
        .padding(.trailing, overlayInset)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.canvas)
    }
}

/// The review's scrolling part.
struct ApprovalReviewContent: View {
    let item: ApprovalQueueItemModel
    var now = Date()

    private var state: ApprovalRequestState { item.state(now: now) }
    private var details: ApprovalQueueReviewDetails? { item.reviewDetails }

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            VStack(alignment: .leading, spacing: 10) {
                // The pill and "Agent · 5 min ago" on one line where both fit whole; else the
                // line goes under the pill, wrapping rather than cut.
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 8) {
                        ApprovalStatePill(state: state)
                        requestedText.lineLimit(1)
                    }
                    .fixedSize()
                    VStack(alignment: .leading, spacing: 6) {
                        ApprovalStatePill(state: state)
                        requestedText.fixedSize(horizontal: false, vertical: true)
                    }
                }
                Text(ApprovalStatusPresentation.subject(item.subject))
                    .font(PlainpostTokens.Typography.readerSubject)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
                    .accessibilityAddTraits(.isHeader)
            }

            envelope

            if let note = details?.requestReason?.nonEmptyApprovalValue {
                agentNote(note)
            }

            let checks = ApprovalCheck.checks(item.riskFlags)
            if !checks.isEmpty {
                FlowLayout(spacing: 6, lineSpacing: 6, stretchesLast: false) {
                    ForEach(checks, id: \.title) { check in
                        Label(check.title, systemImage: check.isWarning ? "exclamationmark.triangle.fill" : "sparkles")
                            .font(PlainpostTokens.Typography.tag)
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                            .labelStyle(ApprovalTagLabelStyle())
                            .padding(.horizontal, 8)
                            .frame(minHeight: 22)
                            .background(check.isWarning ? PlainpostTokens.Palette.statusWarning.opacity(0.14) : PlainpostTokens.Palette.softFill.opacity(0.6),
                                        in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag))
                    }
                }
                .accessibilityElement(children: .combine)
                .accessibilityLabel("Checks: \(checks.map(\.title).joined(separator: ", "))")
            }

            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1)

            messageBody

            attachments
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var requestedText: some View {
        Text(requestedLine)
            .font(.footnote)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
    }

    /// "Inbox Helper asked 5 min ago".
    private var requestedLine: String {
        let when = ApprovalStatusPresentation.requestedText(item.requestedAt, now: now)
        return when.isEmpty ? "From \(item.agentName)" : "\(item.agentName) · \(when)"
    }

    @ViewBuilder
    private var envelope: some View {
        Grid(alignment: .leadingFirstTextBaseline, horizontalSpacing: 12, verticalSpacing: 6) {
            if let details {
                envelopeRow("From", details.from.isEmpty ? "—" : details.from)
                envelopeRow("To", details.to.isEmpty ? "No recipients" : details.to.joined(separator: ", "))
                if !details.cc.isEmpty { envelopeRow("Cc", details.cc.joined(separator: ", ")) }
                if !details.bcc.isEmpty { envelopeRow("Bcc", details.bcc.joined(separator: ", ")) }
            } else {
                envelopeRow("To", item.recipientSummary.isEmpty ? "No recipients" : item.recipientSummary)
            }
        }
        .font(.callout)
    }

    private func envelopeRow(_ label: String, _ value: String) -> some View {
        GridRow {
            Text(label)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .gridColumnAlignment(.trailing)
            Text(value)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
        }
        .accessibilityElement(children: .combine)
    }

    private func agentNote(_ note: String) -> some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: "sparkles")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .padding(.top, 2)
            VStack(alignment: .leading, spacing: 3) {
                Text("Note from \(item.agentName)")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                Text(note)
                    .font(.callout)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
            }
            Spacer(minLength: 0)
        }
        .padding(12)
        .background(PlainpostTokens.Palette.accent.opacity(0.08), in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
        .accessibilityElement(children: .combine)
    }

    @ViewBuilder
    private var messageBody: some View {
        if let details {
            if let body = details.bodyPlain.nonEmptyApprovalValue {
                Text(body)
                    .font(PlainpostTokens.Typography.readerBody)
                    .lineSpacing(PlainpostTokens.Typography.readerBodyLineSpacing)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .textSelection(.enabled)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("approvals.review.body")
            } else {
                Text("No message body")
                    .font(.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        } else {
            Text("The message isn't available on this device.")
                .font(.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        }
    }

    @ViewBuilder
    private var attachments: some View {
        if let files = details?.attachments, !files.isEmpty {
            FlowLayout(spacing: 8, lineSpacing: 8, stretchesLast: false) {
                ForEach(files) { file in
                    HStack(spacing: 8) {
                        Image(systemName: Self.symbol(for: file))
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .medium))
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        VStack(alignment: .leading, spacing: 1) {
                            Text(file.filename)
                                .font(.callout.weight(.medium))
                                .lineLimit(1)
                                .truncationMode(.middle)
                            Text(ByteCountFormatter.string(fromByteCount: Int64(file.byteCount), countStyle: .file))
                                .font(.caption)
                                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        }
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 7)
                    .frame(maxWidth: 260, alignment: .leading)
                    .background(PlainpostTokens.Palette.softFill.opacity(0.5), in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
                    .accessibilityElement(children: .combine)
                }
            }
        } else if item.hasAttachments {
            Label("Has attachments that aren't on this device", systemImage: "paperclip")
                .font(.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        }
    }

    static func symbol(for file: ApprovalQueueAttachmentModel) -> String {
        let type = file.mimeType.lowercased()
        if type.hasPrefix("image/") { return "photo" }
        if type == "application/pdf" { return "doc.richtext" }
        if type.contains("spreadsheet") || type.contains("csv") || type.contains("excel") { return "tablecells" }
        if type.contains("zip") || type.contains("compressed") { return "doc.zipper" }
        return "doc"
    }
}

/// A status in a small tinted capsule: "Waiting for review", "Sent", "Failed".
struct ApprovalStatePill: View {
    let state: ApprovalRequestState

    var body: some View {
        PlainpostChip(text: state.title, tint: state.tint, systemImage: state.systemImage)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("approvals.review.state")
    }
}

/// A tag's icon and title, close together.
private struct ApprovalTagLabelStyle: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(spacing: 4) {
            configuration.icon.font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .bold))
            configuration.title
        }
    }
}

/// The review's foot: Decline and Send while the request waits; the outcome after.
struct ApprovalReviewBar: View {
    let item: ApprovalQueueItemModel
    /// This request is being sent or declined.
    var isActing = false
    /// Some request is: the buttons wait.
    var isBusy = false
    var outcome: ApprovalOutcome?
    var now = Date()
    var approve: () -> Void = {}
    var deny: () -> Void = {}
    @State private var confirmsDecline = false
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    private var state: ApprovalRequestState { item.state(now: now) }

    var body: some View {
        Group {
            if dynamicTypeSize.isAccessibilitySize {
                VStack(alignment: .leading, spacing: 10) {
                    summary
                    if state.awaitsReview {
                        sendButton.frame(maxWidth: .infinity)
                        declineButton.frame(maxWidth: .infinity)
                    }
                }
            } else {
                #if os(iOS)
                // A phone is too narrow for the sentence beside two buttons: it goes above them,
                // and the buttons go one under another, full width, Send first. An iPad keeps them
                // side by side where both fit whole.
                VStack(alignment: .leading, spacing: 10) {
                    summary
                    if state.awaitsReview {
                        ActionButtonRow { declineButton } primary: { sendButton }
                    }
                }
                #else
                HStack(spacing: 12) {
                    summary.frame(maxWidth: .infinity, alignment: .leading)
                    if state.awaitsReview { buttons.fixedSize() }
                }
                #endif
            }
        }
        .frame(maxWidth: ApprovalDetailLayout.maximumContentWidth)
        .padding(.horizontal, ApprovalDetailLayout.horizontalPadding)
        .padding(.vertical, 12)
        .frame(maxWidth: .infinity)
        .background(PlainpostTokens.Palette.canvas)
        .overlay(alignment: .top) {
            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1)
        }
        .confirmationDialog("Decline this request?", isPresented: $confirmsDecline, titleVisibility: .visible) {
            Button("Decline", role: .destructive) { deny() }
                .accessibilityIdentifier("approvals.decline.confirm")
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("“\(ApprovalStatusPresentation.subject(item.subject))” won't be sent. \(item.agentName) can ask again.")
        }
    }

    /// The buttons fill the bar's width on a phone and at accessibility sizes.
    static func fillsWidth(_ size: DynamicTypeSize) -> Bool {
        #if os(iOS)
        true
        #else
        size.isAccessibilitySize
        #endif
    }

    private var buttons: some View {
        HStack(spacing: 8) {
            declineButton
            sendButton
        }
    }

    /// What the bar says: progress, the last outcome, else where the request stands.
    private var summary: some View {
        HStack(spacing: 8) {
            if isActing {
                ProgressView().controlSize(.small)
                    .accessibilityLabel("Working")
            } else if let outcome, outcome.isFailure {
                Image(systemName: "exclamationmark.circle.fill").foregroundStyle(PlainpostTokens.Palette.statusError)
            } else if !state.awaitsReview {
                Image(systemName: state.systemImage).foregroundStyle(state.tint)
            } else if state == .needsAuthentication {
                Image(systemName: "lock.shield").foregroundStyle(PlainpostTokens.Palette.statusWarning)
            }
            Text(summaryText)
                .font(.callout)
                .foregroundStyle(outcome?.isFailure == true ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText)
                .lineLimit(3)
                .accessibilityIdentifier("approvals.review.summary")
        }
    }

    private var summaryText: String {
        if let outcome, isActing || outcome.isFailure || !state.awaitsReview { return outcome.message }
        if let closed = state.closedDetail { return closed }
        let expiry = ApprovalStatusPresentation.expiryText(item.expiresAt, now: now)
        let ask = state == .needsAuthentication
            ? "Sending this needs your authentication."
            : "Nothing is sent until you approve it."
        return [ask, expiry.map { $0.hasSuffix(".") ? $0 : "\($0)." }].compactMap { $0 }.joined(separator: " ")
    }

    private var declineButton: some View {
        Button {
            confirmsDecline = true
        } label: {
            Text("Decline")
                .frame(maxWidth: Self.fillsWidth(dynamicTypeSize) ? .infinity : nil)
        }
        .buttonStyle(.plainpost(.secondary, shape: .capsule))
        .disabled(isBusy)
        .accessibilityIdentifier("approvals.decline")
    }

    private var sendButton: some View {
        Button {
            approve()
        } label: {
            Label(state == .needsAuthentication ? "Authenticate & Send" : "Send",
                  systemImage: state == .needsAuthentication ? "lock.open" : "paperplane.fill")
                .frame(maxWidth: Self.fillsWidth(dynamicTypeSize) ? .infinity : nil)
        }
        // Always the accent, as compose's Send is, in a window that isn't key too.
        .buttonStyle(.plainpost(.primary, shape: .capsule))
        .disabled(isBusy)
        #if os(macOS)
        .keyboardShortcut(.return, modifiers: .command)
        .help("Send (⌘↩)")
        #endif
        .accessibilityIdentifier("approvals.send")
    }
}

enum ApprovalDetailLayout {
    /// The reader's measure, so a request reads like a message.
    static let maximumContentWidth: CGFloat = PlainpostTokens.Shell.readerTextWidth
    #if os(iOS)
    static let horizontalPadding: CGFloat = 16
    static let topPadding: CGFloat = 16
    #else
    static let horizontalPadding: CGFloat = 28
    static let topPadding: CGFloat = 24
    #endif
}

extension String {
    var nonEmptyApprovalValue: String? {
        let value = trimmingCharacters(in: .whitespacesAndNewlines)
        return value.isEmpty ? nil : value
    }
}
