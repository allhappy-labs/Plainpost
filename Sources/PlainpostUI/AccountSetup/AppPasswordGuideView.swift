import PlainpostAccounts
import SwiftUI

/// "<Provider> needs an app password": numbered steps, a link to the
/// provider's page, and the password field with the provider's format.
/// Setup's app-password route and an account page's "Use an App Password"
/// show the same guide.
struct AppPasswordGuideView: View {
    let guide: AppPasswordGuide
    @Binding var password: String
    /// The iCloud address a custom domain signs in with (`guide.asksForICloudAddress`).
    @Binding var signInAddress: String
    let isBusy: Bool
    /// The "<Provider> needs an app password" heading; a sheet titled for it already leaves it out.
    var showsTitle = true
    var identifier = "setup.appPassword"
    /// Return in the password field.
    var onSubmit: (() -> Void)? = nil
    @FocusState private var passwordFocused: Bool
    /// The step numbers' column, grown with the text so "1." never wraps at large sizes.
    @ScaledMetric(relativeTo: .subheadline) private var numberWidth: CGFloat = 18
    @Environment(\.openURL) private var openURL

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            if showsTitle {
                Text(EmailFirstSetupCopy.appPasswordTitle(guide.providerName))
                    .font(PlainpostTokens.Typography.sheetTitle)
            }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                ForEach(Array(guide.steps.enumerated()), id: \.offset) { index, step in
                    HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                        Text("\(index + 1).")
                            .monospacedDigit()
                            .foregroundStyle(.secondary)
                            // The step numbers' column, so the steps share one edge.
                            .lineLimit(1)
                            .frame(width: numberWidth, alignment: .trailing)
                        Text(step)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
            }
            .font(PlainpostTokens.Typography.callout)
            // Always live, even while Connect checks the password: it only opens the page.
            Button {
                openURL(guide.helpURL)
            } label: {
                // The arrow is part of the text, held to the last word by a no-break space, so it
                // ends the label's last line wherever the label wraps.
                Text("\(EmailFirstSetupCopy.openLink(guide))\u{00A0}\(Image(systemName: "arrow.up.right"))")
                    .multilineTextAlignment(.leading)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityLabel(EmailFirstSetupCopy.openLink(guide))
            }
            .buttonStyle(.plainpost(.link, size: .inline))
            .font(PlainpostTokens.Typography.callout.weight(.medium))
            .accessibilityAddTraits(.isLink)
            .accessibilityIdentifier("\(identifier).open")

            if guide.asksForICloudAddress {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                    PlainpostTextField(
                        EmailFirstSetupCopy.iCloudAddressLabel, text: $signInAddress, kind: .email,
                        identifier: "\(identifier).address")
                        .disabled(isBusy)
                    Text(EmailFirstSetupCopy.iCloudAddressDetail)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(.secondary)
                }
            }
            PlainpostTextField(
                EmailFirstSetupCopy.appPasswordLabel, text: $password, prompt: guide.formatHint, kind: .password,
                size: .large, showsTitle: true, focus: $passwordFocused, identifier: identifier, onSubmit: { onSubmit?() })
                // Held, not disabled, while it is checked: a disabled secure field on the iPhone
                // shows blank, as if the password were lost.
                .allowsHitTesting(!isBusy)
        }
        .onAppear { if !guide.asksForICloudAddress { passwordFocused = true } }
        // Typing stops while the password is checked.
        .onChange(of: isBusy) { _, busy in if busy { passwordFocused = false } }
    }
}

/// The same guide as kit form sections, for a sheet's form ("Use an App Password" on an account
/// page or for a Sync Node account): the numbered steps with the link to the provider's page,
/// then the password field (and the iCloud address where the guide asks for one).
struct AppPasswordGuideFormSections: View {
    let guide: AppPasswordGuide
    @Binding var password: String
    @Binding var signInAddress: String
    let isBusy: Bool
    var identifier = "setup.appPassword"
    var onSubmit: () -> Void = {}
    @FocusState private var passwordFocused: Bool
    @ScaledMetric(relativeTo: .body) private var numberWidth: CGFloat = 20

    var body: some View {
        FormSection(EmailFirstSetupCopy.appPasswordTitle(guide.providerName)) {
            ForEach(Array(guide.steps.enumerated()), id: \.offset) { index, step in
                HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                    Text("\(index + 1).")
                        .monospacedDigit()
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(1)
                        .frame(width: numberWidth, alignment: .trailing)
                    Text(step)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .fixedSize(horizontal: false, vertical: true)
                    Spacer(minLength: 0)
                }
                .accessibilityElement(children: .combine)
            }
            // Always live, even while the password is checked: it only opens the page.
            FormLink(EmailFirstSetupCopy.openLink(guide), url: guide.helpURL)
                .accessibilityIdentifier("\(identifier).open")
        }
        FormSection(footer: guide.asksForICloudAddress ? EmailFirstSetupCopy.iCloudAddressDetail : nil) {
            if guide.asksForICloudAddress {
                FormTextField(EmailFirstSetupCopy.iCloudAddressLabel, text: $signInAddress, kind: .email,
                              identifier: "\(identifier).address")
                    .disabled(isBusy)
            }
            FormTextField(
                EmailFirstSetupCopy.appPasswordLabel, text: $password, prompt: guide.formatHint, kind: .password,
                focus: $passwordFocused, identifier: identifier, onSubmit: onSubmit)
                // Held, not disabled, while it is checked: a disabled secure field on the iPhone
                // shows blank, as if the password were lost.
                .allowsHitTesting(!isBusy)
        }
        .onAppear { if !guide.asksForICloudAddress { passwordFocused = true } }
        .onChange(of: isBusy) { _, busy in if busy { passwordFocused = false } }
    }
}
