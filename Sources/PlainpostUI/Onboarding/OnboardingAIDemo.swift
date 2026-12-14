import PlainpostAI
import PlainpostCore
import SwiftUI

/// The AI step's "Write with AI" panel, on both apps: a short sample thread addressed to the
/// profile, the tone chips and Draft a reply, and the reply with the parts that came from the
/// profile tinted. The Mac pins it beside the step; the iPhone shows it below.
struct OnboardingAIDemo: View {
    @ObservedObject var model: OnboardingAIModel
    @ObservedObject var demo: WriteWithAIDemoModel

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(OnboardingCopy.AI.demoTitle)
                    .font(PlainpostTokens.Typography.sheetTitle)
                    .accessibilityAddTraits(.isHeader)
                Text(OnboardingCopy.AI.demoHint)
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            OnboardingAIDemoThread(thread: model.demoThread, now: model.demoNow)
            controls
            reply
            if let error = demo.error {
                Text(error)
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("onboarding.ai.demo.error")
            } else if let reply = demo.reply {
                if reply.showsProfile {
                    OnboardingAIDemoProfileKey()
                } else {
                    Text(OnboardingCopy.AI.demoAddProfile)
                        .font(PlainpostTokens.Typography.footnote)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityIdentifier("onboarding.ai.demo.addProfile")
                }
            }
        }
        .padding(Self.panelPadding)
        .plainpostSurface(.inset, radius: PlainpostTokens.Radius.panel)
    }

    /// The tone chips and Draft a reply on one line while they fit; stacked otherwise.
    private var controls: some View {
        ViewThatFits(in: .horizontal) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                tones
                Spacer(minLength: PlainpostTokens.Spacing.s)
                draftButton
            }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                tones
                draftButton
            }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) { toneChips }
                    .toneGroup()
                draftButton
            }
        }
    }

    private var tones: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) { toneChips }
            .toneGroup()
    }

    private var toneChips: some View {
        ForEach(WriteWithAIDemo.tones, id: \.self) { tone in
            OnboardingAIToneChip(
                title: OnboardingCopy.AI.demoToneTitle(tone), isSelected: demo.tone == tone
            ) {
                Task { await model.selectDemoTone(tone) }
            }
            .accessibilityIdentifier("onboarding.ai.demo.tone.\(tone.rawValue)")
        }
    }

    private var draftButton: some View {
        Button {
            Task { await model.runDemo() }
        } label: {
            Label(
                demo.isRunning ? OnboardingCopy.AI.demoRunning
                    : demo.reply == nil ? OnboardingCopy.AI.demoRun : OnboardingCopy.AI.demoAgain,
                systemImage: "sparkles"
            )
            .lineLimit(1)
        }
        .buttonStyle(.plainpost(.secondary, size: .regular))
        .fixedSize()
        .disabled(demo.isRunning)
        .accessibilityIdentifier("onboarding.ai.demo.run")
    }

    /// The reply's well, there before the first draft so the panel shows where it lands: the
    /// placeholder, the spinner while it is written (over the last reply, dimmed, when there is
    /// one), then the reply.
    private var reply: some View {
        Group {
            if let reply = demo.reply {
                Text(Self.attributed(reply))
                    .font(PlainpostTokens.Typography.body)
                    .lineSpacing(PlainpostTokens.Spacing.xxs)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
                    .opacity(demo.isRunning ? 0.4 : 1)
                    .overlay(alignment: .topTrailing) {
                        if demo.isRunning { ProgressView().controlSize(.small) }
                    }
                    .accessibilityLabel(reply.text)
                    .accessibilityIdentifier("onboarding.ai.demo.output")
            } else if demo.isRunning {
                ProgressView().controlSize(.small)
                    .accessibilityLabel(OnboardingCopy.AI.demoRunning)
            } else {
                Text(OnboardingCopy.AI.demoPlaceholder)
                    .font(PlainpostTokens.Typography.body)
                    .foregroundStyle(.secondary)
                    .accessibilityIdentifier("onboarding.ai.demo.placeholder")
            }
        }
        .frame(maxWidth: .infinity, minHeight: Self.replyMinHeight, alignment: .topLeading)
        .padding(PlainpostTokens.Spacing.m)
        .onboardingDraftWell()
        .animation(.snappy(duration: 0.2), value: demo.isRunning)
    }

    /// The Mac's 400 pt column has room for 20 pt; the iPhone's column gives the thread more width.
    #if os(macOS)
    private static let panelPadding = PlainpostTokens.Spacing.xl
    #else
    private static let panelPadding = PlainpostTokens.Spacing.l
    #endif

    // geometry: about the height of a short reply (three or four lines), so the first draft
    // fills the well instead of growing the panel
    private static let replyMinHeight: CGFloat = 96

    /// The reply with each part that came from the profile tinted and underlined in the accent.
    static func attributed(_ reply: WriteWithAIDemo.Reply) -> AttributedString {
        var result = AttributedString()
        for span in reply.spans {
            var run = AttributedString(span.text)
            if span.field != nil {
                run.backgroundColor = OnboardingAIDemoProfileKey.tint
                run.underlineStyle = Text.LineStyle(pattern: .solid, color: PlainpostTokens.Palette.accent.opacity(0.7))
            }
            result.append(run)
        }
        return result
    }
}

private extension View {
    /// The tone chips read as one group named Tone.
    func toneGroup() -> some View {
        accessibilityElement(children: .contain).accessibilityLabel(OnboardingCopy.AI.demoTone)
    }
}

/// One tone chip: the kit chip's colours (the accent tint when chosen, the quiet grey when
/// not) at a tappable size, the chosen one also outlined and semibold so it doesn't rest on
/// colour alone.
private struct OnboardingAIToneChip: View {
    let title: String
    let isSelected: Bool
    let action: () -> Void
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        let look = PlainpostChipLook.look(
            style: .tag, tint: isSelected ? PlainpostTokens.Palette.accent : nil, increasedContrast: contrast == .increased
        )
        let shape = RoundedRectangle(cornerRadius: PlainpostButtonMetrics.radius(.small), style: .continuous)
        Button(action: action) {
            Text(title)
                .font(PlainpostTokens.Typography.callout.weight(isSelected ? .semibold : .regular))
                .foregroundStyle(isSelected ? look.label : PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
                .padding(.horizontal, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
                .frame(minHeight: PlainpostButtonMetrics.height(.small))
                .background(look.fill, in: shape)
                .overlay(shape.strokeBorder(isSelected ? PlainpostTokens.Palette.accent.opacity(0.55) : .clear, lineWidth: 1))
                .contentShape(shape)
                .fixedSize()
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
    }
}

/// "Highlighted: from your profile", led by a swatch of the reply's tint.
private struct OnboardingAIDemoProfileKey: View {
    /// The accent's hover tint: light enough to read through in light, still there in dark.
    static let tint = PlainpostTokens.Palette.accentHoverFill

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            RoundedRectangle(cornerRadius: 2, style: .continuous)
                .fill(Self.tint)
                .overlay(alignment: .bottom) {
                    Rectangle().fill(PlainpostTokens.Palette.accent.opacity(0.7)).frame(height: 1)
                }
                // geometry: a word's worth of tint, the caption's height
                .frame(width: 16, height: 10)
                .accessibilityHidden(true)
            Text(OnboardingCopy.AI.demoFromProfile)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(.secondary)
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("onboarding.ai.demo.fromProfile")
    }
}

/// The sample thread, compact: the subject, each earlier message on one line, the latest in full.
private struct OnboardingAIDemoThread: View {
    let thread: WriteWithAIDemo.Thread
    let now: Date
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Text(thread.subject)
                .font(PlainpostTokens.Typography.headline)
                .fixedSize(horizontal: false, vertical: true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                ForEach(thread.earlier) { earlier($0) }
            }
            Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1)
                .accessibilityHidden(true)
            latest(thread.latest)
        }
        .padding(PlainpostTokens.Spacing.m)
        .frame(maxWidth: .infinity, alignment: .leading)
        .plainpostSurface(.card)
        .accessibilityElement(children: .contain)
        .accessibilityLabel(OnboardingCopy.AI.demoSample)
        .accessibilityIdentifier("onboarding.ai.demo.sample")
    }

    private func name(_ message: WriteWithAIDemo.Message) -> String {
        message.isFromUser ? OnboardingCopy.AI.demoYou : message.senderName
    }

    private func avatar(_ message: WriteWithAIDemo.Message, size: CGFloat) -> some View {
        MailSenderAvatar(sender: message.senderAddress, displayName: message.senderName, size: size, style: .muted)
            .accessibilityHidden(true)
    }

    /// One line: avatar, sender, the start of what they wrote, when.
    @ViewBuilder
    private func earlier(_ message: WriteWithAIDemo.Message) -> some View {
        let time = WriteWithAIDemo.timeLabel(message.sentAt, now: now)
        Group {
            if typeSize.isAccessibilitySize {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        Text(name(message)).font(PlainpostTokens.Typography.footnote.weight(.semibold))
                        Spacer(minLength: 0)
                        Text(time).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
                    }
                    Text(message.preview).font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary).lineLimit(2)
                }
            } else {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    avatar(message, size: Self.earlierAvatar)
                    Text(name(message))
                        .font(PlainpostTokens.Typography.footnote.weight(.semibold))
                        .lineLimit(1)
                        .fixedSize()
                    Text(message.preview)
                        .font(PlainpostTokens.Typography.footnote)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                    Spacer(minLength: PlainpostTokens.Spacing.xs)
                    Text(time)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize()
                }
            }
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(name(message)), \(time): \(message.preview)")
    }

    private func latest(_ message: WriteWithAIDemo.Message) -> some View {
        let time = WriteWithAIDemo.timeLabel(message.sentAt, now: now)
        return HStack(alignment: .top, spacing: PlainpostTokens.Spacing.s) {
            if !typeSize.isAccessibilitySize { avatar(message, size: Self.latestAvatar) }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                    Text(name(message)).font(PlainpostTokens.Typography.footnote.weight(.semibold))
                    Spacer(minLength: 0)
                    Text(time).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
                }
                Text(message.body)
                    .font(PlainpostTokens.Typography.callout)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(name(message)), \(time): \(message.body)")
    }

    // geometry: the earlier rows' avatar sits in a footnote line; the latest's beside its name
    private static let earlierAvatar: CGFloat = 18
    private static let latestAvatar: CGFloat = 24
}
