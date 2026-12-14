#if os(iOS)
import PlainpostCore
import SwiftUI

/// Onboarding over the iPhone's mail: a full-screen cover on a view that doesn't change, so the mail
/// keeps its identity underneath, and a swipe can't dismiss it. Same keys and gate as the Mac.
public struct MobileOnboardingCover: ViewModifier {
    @ObservedObject var environment: MobileMailEnvironment
    @ObservedObject var model: OnboardingModel
    let nodeAccountPage: NodeAccountPageModel?
    let settingsHost: PlainpostSettingsHost

    public init(environment: MobileMailEnvironment, nodeAccountPage: NodeAccountPageModel?, settingsHost: PlainpostSettingsHost) {
        self.environment = environment
        model = environment.onboarding
        self.nodeAccountPage = nodeAccountPage
        self.settingsHost = settingsHost
    }

    public func body(content: Content) -> some View {
        content.fullScreenCover(isPresented: Binding(get: { model.presentsPages }, set: { _ in })) {
            Group {
                if let session = environment.onboardingSession {
                    MobileOnboardingFlow(session: session, model: model, nodeAccountPage: nodeAccountPage)
                        // Adding the first account replaces the runtime under the page saying it
                        // worked: that page stays, and the next one starts on the new runtime.
                        .id(staysAcrossRuntimes ? "add-email" : "\(ObjectIdentifier(session))")
                } else {
                    ProgressView()
                }
            }
            .interactiveDismissDisabled()
            .plainpostSettingsHost(settingsHost)
            .plainpostSyncTurnOn(settingsHost.plainpostSync, takesOver: true)
        }
    }

    private var staysAcrossRuntimes: Bool { model.showsAddEmailOnly || model.step == .addEmail }
}

/// The iPad keeps its own first run, in Settings.
public struct MobileOnboardingCoverIfPhone: ViewModifier {
    let usesMobileShell: Bool
    let environment: MobileMailEnvironment
    let nodeAccountPage: NodeAccountPageModel?
    let settingsHost: PlainpostSettingsHost

    public init(usesMobileShell: Bool, environment: MobileMailEnvironment, nodeAccountPage: NodeAccountPageModel?, settingsHost: PlainpostSettingsHost) {
        self.usesMobileShell = usesMobileShell
        self.environment = environment
        self.nodeAccountPage = nodeAccountPage
        self.settingsHost = settingsHost
    }

    public func body(content: Content) -> some View {
        if usesMobileShell {
            content.modifier(MobileOnboardingCover(environment: environment, nodeAccountPage: nodeAccountPage, settingsHost: settingsHost))
        } else {
            content
        }
    }
}

/// The shared pages over a session.
struct MobileOnboardingFlow: View {
    let session: MailSession
    @ObservedObject var model: OnboardingModel
    let nodeAccountPage: NodeAccountPageModel?
    @StateObject private var permission = NotificationPermissionModel()
    @Environment(\.notificationPermissionModel) private var sharedPermission

    var body: some View {
        OnboardingView(
            model: model,
            accountSetup: session.accountSetup,
            nodeAccountPage: nodeAccountPage,
            aiSettings: session.aiProviderSettings,
            aiServices: session.makeOnboardingAIServices?(),
            splits: session.splits,
            notificationPermission: sharedPermission ?? permission,
            makeGetMeToZero: { [session] in
                guard let select = session.selectInboxOlderThan else { return nil }
                return GetMeToZeroModel(select: select) { [actions = session.actions] selection, sweep in
                    GetMeToZeroModel.markDone(selection, sweep: sweep, with: actions)
                }
            },
            firstSyncFinished: { [session] in await session.firstSyncFinished?() ?? true }
        )
    }
}
#endif
