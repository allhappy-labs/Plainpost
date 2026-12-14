import PlainpostCore
import SwiftUI

/// What every onboarding page shares on both apps: its layout constants, the title and lead,
/// the primary and secondary buttons, the step dots, the privacy promise and the notifications
/// block. Pages compose these; only the shell (the Mac window vs the iPhone's cover) differs.
enum OnboardingLayout {
    /// The page column on the Mac: every page and Add your email share it.
    static let contentWidth: CGFloat = 480

    /// The iPhone's page buttons span the column; the Mac's take their label's width.
    static let buttonsFillWidth: Bool = {
        #if os(iOS)
        true
        #else
        false
        #endif
    }()
}

/// A page's title (the page-title role, a header for VoiceOver), its lead line, and an optional
/// mark above them (a provider's tile). Every onboarding and setup page opens with it, so the
/// steps share one type scale and one rhythm.
struct OnboardingPageHeader: View {
    let title: String
    var lead: String?
    var mark: AnyView?
    @Environment(\.dynamicTypeSize) private var typeSize

    init(title: String, lead: String? = nil, mark: AnyView? = nil) {
        self.title = title
        self.lead = lead
        self.mark = mark
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            // At accessibility sizes the words need the room more than the tile does.
            if let mark, !typeSize.isAccessibilitySize { mark }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                Text(title)
                    .font(Self.titleFont)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityAddTraits(.isHeader)
                if let lead {
                    Text(lead)
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// The iPhone's large title; on the Mac the display size, so a page's heading stands over
    /// its 13 pt body as the phone's does.
    private static var titleFont: Font {
        #if os(macOS)
        PlainpostTokens.Typography.readerSubject
        #else
        PlainpostTokens.Typography.pageTitle
        #endif
    }
}

/// A page's two actions. The iPhone stacks them full width, the primary first, so neither
/// label is squeezed; the Mac sets them on one line at the trailing edge, the primary last.
struct OnboardingActionStack<Primary: View, Secondary: View>: View {
    @ViewBuilder let primary: Primary
    @ViewBuilder let secondary: Secondary

    var body: some View {
        #if os(iOS)
        VStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            primary
            secondary
        }
        #else
        HStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Spacer(minLength: 0)
            secondary
            primary
        }
        #endif
    }
}

/// Whether the open page's content has scrolled under the onboarding header, which then draws
/// its hairline so the content is seen to go under it rather than being cut off.
private struct OnboardingScrolledKey: EnvironmentKey {
    static let defaultValue: Binding<Bool>? = nil
}

extension EnvironmentValues {
    var onboardingScrolled: Binding<Bool>? {
        get { self[OnboardingScrolledKey.self] }
        set { self[OnboardingScrolledKey.self] = newValue }
    }
}

extension View {
    /// On a page's scroll view: tells the onboarding header when the content is under it.
    func reportsOnboardingScroll() -> some View { modifier(ReportsOnboardingScroll()) }
}

private struct ReportsOnboardingScroll: ViewModifier {
    @Environment(\.onboardingScrolled) private var scrolled

    func body(content: Content) -> some View {
        content.onScrollGeometryChange(for: Bool.self) { geometry in
            geometry.contentOffset.y + geometry.contentInsets.top > 1
        } action: { _, isScrolled in
            if scrolled?.wrappedValue != isScrolled { scrolled?.wrappedValue = isScrolled }
        }
    }
}

/// A page's primary button: the full accent, large, Return on the Mac.
struct OnboardingPrimaryButton: View {
    let title: String
    let identifier: String
    var takesReturn = true
    let action: () -> Void

    init(_ title: String, identifier: String, takesReturn: Bool = true, action: @escaping () -> Void) {
        self.title = title
        self.identifier = identifier
        self.takesReturn = takesReturn
        self.action = action
    }

    var body: some View {
        Button(action: action) {
            OnboardingButtonLabel(title)
        }
        .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
        .keyboardShortcut(takesReturn ? .defaultAction : nil)
        .accessibilityIdentifier(identifier)
        // The Mac's page actions sit at the trailing edge, at their label's width.
        .frame(maxWidth: .infinity, alignment: .trailing)
    }
}

/// An onboarding button's label: centred when it wraps at large text, with room above and below.
struct OnboardingButtonLabel: View {
    let title: String
    init(_ title: String) { self.title = title }

    var body: some View {
        Text(title)
            .multilineTextAlignment(.center)
            .fixedSize(horizontal: false, vertical: true)
            .padding(.vertical, PlainpostTokens.Spacing.xs)
    }
}

extension View {
    /// A page's secondary button face: large, neutral, the column's width on the iPhone.
    func onboardingSecondaryButtonStyle() -> some View {
        buttonStyle(.plainpost(.secondary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
    }

    /// A reply the demo or the tutorial drafted: the draft well's tint, so it reads as unsent text.
    func onboardingDraftWell() -> some View {
        background(PlainpostTokens.Palette.draftWell, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
    }
}

/// The dots under Add your email…Your iPhone and this Mac: the current step a wide accent capsule.
struct OnboardingStepDots: View {
    let current: OnboardingStep
    let steps: [OnboardingStep]

    // geometry: the dot and the current step's capsule
    private static let dot: CGFloat = 7
    private static let currentWidth: CGFloat = 18

    var body: some View {
        let index = steps.firstIndex(of: current) ?? 0
        HStack(spacing: PlainpostTokens.Spacing.s) {
            ForEach(steps, id: \.self) { step in
                Capsule()
                    .fill(step == current ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.strongHairline)
                    .frame(width: step == current ? Self.currentWidth : Self.dot, height: Self.dot)
            }
        }
        .animation(.snappy(duration: 0.2), value: current)
        .accessibilityElement()
        .accessibilityLabel(OnboardingCopy.stepOf(index + 1, steps.count))
        .accessibilityIdentifier("onboarding.dots")
    }
}

/// "Plainpost never tells senders…", on a quiet inset with the raised hand.
struct OnboardingPrivacyPromise: View {
    var body: some View {
        Label {
            Text(OnboardingCopy.Devices.privacyPromise)
                .fixedSize(horizontal: false, vertical: true)
        } icon: {
            Image(systemName: "hand.raised.fill").foregroundStyle(PlainpostTokens.Palette.accent)
        }
        .font(PlainpostTokens.Typography.body.weight(.medium))
        .padding(PlainpostTokens.Spacing.m)
        .frame(maxWidth: .infinity, alignment: .leading)
        .plainpostSurface(.inset, radius: PlainpostTokens.Radius.card)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("onboarding.devices.privacy")
    }
}

/// Notify me about (one choice for every account), its footer, and the system permission: Turn
/// On Notifications, "Notifications are on", or the way to the system's settings once refused.
/// The Mac picks with a radio row under a Notifications heading; the iPhone, whose page is
/// titled Notifications, with a segmented control.
struct OnboardingNotificationsSection: View {
    @ObservedObject var model: OnboardingDevicesModel
    @Environment(\.openURL) private var openURL

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            if let heading = OnboardingCopy.Devices.notificationsHeading() {
                Text(heading).font(PlainpostTokens.Typography.headline)
            }
            picker
            Text(OnboardingCopy.Devices.policyFooter)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            if let error = model.policyError {
                StatusMessage(.error, error).accessibilityIdentifier("onboarding.devices.notify.error")
            }
            permission
                .padding(.top, PlainpostTokens.Spacing.xs)
        }
    }

    private var selection: Binding<InboxNotificationPolicy> {
        Binding(get: { model.policy }, set: model.choose)
    }

    @ViewBuilder
    private var picker: some View {
        #if os(macOS)
        HStack(spacing: PlainpostTokens.Spacing.m) {
            Text(OnboardingCopy.Devices.notifyMeAbout)
            Picker(OnboardingCopy.Devices.notifyMeAbout, selection: selection) {
                ForEach(OnboardingCopy.Devices.policyChoices, id: \.policy) { Text($0.title).tag($0.policy) }
            }
            .pickerStyle(.radioGroup)
            .horizontalRadioGroupLayout()
            .labelsHidden()
            .fixedSize()
            .accessibilityIdentifier("onboarding.devices.notify")
        }
        #else
        Text(OnboardingCopy.Devices.notifyMeAbout).font(PlainpostTokens.Typography.headline)
        Picker(OnboardingCopy.Devices.notifyMeAbout, selection: selection) {
            ForEach(OnboardingCopy.Devices.policyChoices, id: \.policy) { Text($0.title).tag($0.policy) }
        }
        .pickerStyle(.segmented)
        .accessibilityIdentifier("onboarding.devices.notify")
        #endif
    }

    @ViewBuilder
    private var permission: some View {
        if model.notificationsOn {
            StatusMessage(.success, OnboardingCopy.Devices.notificationsOn)
                .accessibilityIdentifier("onboarding.devices.notifications.on")
        } else if model.notificationsDenied {
            // Side by side while both fit; stacked on a narrow screen or at large text.
            ViewThatFits(in: .horizontal) {
                HStack(spacing: PlainpostTokens.Spacing.s) { denied }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) { denied }
            }
        } else {
            Button(OnboardingCopy.Devices.turnOnNotifications) {
                Task { await model.turnOnNotifications() }
            }
            .buttonStyle(.plainpost(.secondary, size: .large))
            .accessibilityIdentifier("onboarding.devices.notifications")
        }
    }

    @ViewBuilder
    private var denied: some View {
        Text(OnboardingCopy.Devices.notificationsDenied)
            .foregroundStyle(.secondary)
            .fixedSize(horizontal: false, vertical: true)
        Button(OnboardingCopy.Devices.openSystemSettings) {
            if let url = OnboardingDevicesModel.notificationSettingsURL { openURL(url) }
        }
        .buttonStyle(.plainpost(.secondary))
        .accessibilityIdentifier("onboarding.devices.notifications.settings")
    }
}
