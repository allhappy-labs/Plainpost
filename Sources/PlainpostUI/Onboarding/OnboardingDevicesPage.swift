#if os(macOS)
import AppKit
#endif
import PlainpostCore
import PlainpostServiceIPC
import SwiftUI

/// Your iPhone and this Mac (on an iPhone, Notifications): Notify me about and Turn On
/// Notifications, then the privacy promise. The Mac's page also has the iPhone code (with
/// Plainpost Sync) and the default mail app; the iPhone has no code to scan (it is the phone),
/// and its default mail app is a page of its own.
struct OnboardingDevicesPage: View {
    @StateObject private var model: OnboardingDevicesModel
    @ObservedObject private var permission: NotificationPermissionModel
    /// The Sync page model whose add-a-device code shows here; nil without one (always on an iPhone).
    private let nodeAccountPage: NodeAccountPageModel?
    private let advance: @MainActor () -> Void

    init(
        splits: InboxSplitsModel,
        permission: NotificationPermissionModel,
        nodeAccountPage: NodeAccountPageModel?,
        defaultMailApp: any DefaultMailAppSetting,
        advance: @escaping @MainActor () -> Void
    ) {
        #if os(macOS)
        let code: OnboardingDevicesModel.JoinCodeHooks = nodeAccountPage.map { page in
            // The start's task, so leaving the page before it runs makes no code.
            let starting = StartingTask()
            return OnboardingDevicesModel.JoinCodeHooks(
                hasMembership: { page.isNodeAccount },
                start: {
                    page.showsAddDeviceCodeInline = true
                    starting.task = Task { await page.startAddDevice() }
                },
                stop: {
                    starting.task?.cancel()
                    starting.task = nil
                    if page.addDevice == .idle || page.addDevice.isCodeStage { page.cancelAddDevice() }
                    page.showsAddDeviceCodeInline = false
                }
            )
        } ?? .none
        self.nodeAccountPage = nodeAccountPage
        #else
        let code = OnboardingDevicesModel.JoinCodeHooks.none
        self.nodeAccountPage = nil
        #endif
        _model = StateObject(wrappedValue: OnboardingDevicesModel(
            splits: splits, permission: permission, defaultMailApp: defaultMailApp, code: code
        ))
        self.permission = permission
        self.advance = advance
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                OnboardingPageHeader(title: OnboardingCopy.title(.devices), lead: OnboardingCopy.Devices.pageLead())
                #if os(macOS)
                codeBlock
                #endif
                OnboardingNotificationsSection(model: model)
                #if os(macOS)
                defaultMail
                #endif
                OnboardingPrivacyPromise()
                OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.devices.continue", action: advance)
            }
            .frame(maxWidth: OnboardingLayout.contentWidth, alignment: .leading)
            .onboardingColumnPadding()
            .padding(.vertical, PlainpostTokens.Spacing.xxl)
            .frame(maxWidth: .infinity)
        }
        .scrollBounceBehavior(.basedOnSize)
        .reportsOnboardingScroll()
        .task { await model.appear() }
        .onDisappear(perform: model.disappear)
        #if os(macOS)
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            Task { await model.refresh() }
        }
        #endif
    }
}

#if os(macOS)
extension OnboardingDevicesPage {
    // MARK: The iPhone code

    @ViewBuilder
    private var codeBlock: some View {
        switch model.qrCode {
        case .hidden:
            EmptyView()
        case .join:
            if let nodeAccountPage {
                OnboardingJoinCode(page: nodeAccountPage)
            }
        case .download(let url):
            HStack(alignment: .center, spacing: PlainpostTokens.Spacing.l + PlainpostTokens.Spacing.xxs) {
                NodeJoinQRCodeView(text: url.absoluteString)
                    .frame(width: OnboardingJoinCode.codeSide, height: OnboardingJoinCode.codeSide)
                    .accessibilityLabel(OnboardingCopy.Devices.getForIPhone)
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                    Text(OnboardingCopy.Devices.getForIPhone).font(PlainpostTokens.Typography.headline)
                    Text(OnboardingCopy.Devices.getForIPhoneLead).foregroundStyle(.secondary)
                }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("onboarding.devices.qr")
        }
    }

    // MARK: Default mail app

    private var defaultMail: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Text(OnboardingCopy.Devices.defaultMailTitle).font(PlainpostTokens.Typography.headline)
            Text(OnboardingCopy.Devices.defaultMailLead)
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            if model.isDefaultMailApp {
                StatusMessage(.success, OnboardingCopy.Devices.isDefaultMailApp)
                    .accessibilityIdentifier("onboarding.devices.defaultMail.on")
            } else {
                Button(OnboardingCopy.Devices.makeDefault) {
                    Task { await model.makeDefault() }
                }
                .buttonStyle(.plainpost(.secondary, size: .large))
                .disabled(model.isMakingDefault)
                .accessibilityIdentifier("onboarding.devices.defaultMail")
            }
            if let error = model.defaultMailError {
                StatusMessage(.error, error).accessibilityIdentifier("onboarding.devices.defaultMail.error")
            }
        }
    }
}

@MainActor
private final class StartingTask {
    var task: Task<Void, Never>?
}

/// The add-a-device code on the page: the existing join QR, made when the page shows. A
/// request to join opens the existing approval sheet.
private struct OnboardingJoinCode: View {
    @ObservedObject var page: NodeAccountPageModel
    // geometry: the QR code's side, large enough to scan from a phone
    static let codeSide: CGFloat = 132

    var body: some View {
        HStack(alignment: .center, spacing: PlainpostTokens.Spacing.l + PlainpostTokens.Spacing.xxs) {
            Group {
                switch page.addDevice {
                case .showing(let code):
                    NodeJoinQRCodeView(text: code.url)
                        .accessibilityLabel(OnboardingCopy.Devices.scanWithIPhone)
                default:
                    Color.clear
                        .plainpostSurface(.inset, radius: PlainpostTokens.Radius.card)
                        .overlay {
                            if page.addDevice == .creating { ProgressView().controlSize(.small) }
                            else { Image(systemName: "qrcode").font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.display)).foregroundStyle(.tertiary) }
                        }
                }
            }
            .frame(width: Self.codeSide, height: Self.codeSide)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                Text(OnboardingCopy.Devices.scanWithIPhone).font(PlainpostTokens.Typography.headline)
                switch page.addDevice {
                case .creating:
                    Text(OnboardingCopy.Devices.makingCode).foregroundStyle(.secondary)
                case .showing(let code):
                    Text(OnboardingCopy.Devices.scanLead)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                    NodeAccountCountdown(expiresAt: code.expiresAt)
                case .expired:
                    Text(OnboardingCopy.Devices.codeExpired).foregroundStyle(.secondary)
                    newCodeButton(OnboardingCopy.Devices.newCode)
                case .failed(let message):
                    Text(message).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    newCodeButton(OnboardingCopy.Devices.newCode)
                case .idle, .requested, .approving, .approved:
                    newCodeButton(OnboardingCopy.Devices.showCode)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("onboarding.devices.qr")
    }

    private func newCodeButton(_ title: String) -> some View {
        Button(title) { Task { await page.startAddDevice() } }
            .buttonStyle(.plainpost(.secondary))
            .accessibilityIdentifier("onboarding.devices.qr.new")
    }
}
#endif
