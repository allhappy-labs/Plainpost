import Foundation
import os
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes

/// Provider detection through the Go core (`DetectProvider`, `core/provider/autoconfig`): the
/// process's `ProviderDetecting`, installed by `PlainpostCoreRuntime.start` for both roles (the
/// Mac app's reader core and the iPhone's writer may both submit it). A core that fails, times
/// out or was closed answers the Server settings guess, as "not found" does: setup goes on by hand.
public struct CoreProviderDetector: ProviderDetecting {
    let detect: @Sendable (String) async throws -> CoreAPIV1.DetectProviderResult

    public init(core: PlainpostCore) {
        detect = { email in try await core.detectProvider(email: email) }
    }

    init(detect: @escaping @Sendable (String) async throws -> CoreAPIV1.DetectProviderResult) {
        self.detect = detect
    }

    public func route(for email: EmailAddress) async -> MailSetupRoute {
        do {
            return Self.route(try await detect(email.rawValue), email: email)
        } catch {
            if !(error is CancellationError) {
                CoreDiagnostics.logger.error("provider detection fell back to Server settings: \(String(describing: error), privacy: .public)")
            }
            return .guess(for: email)
        }
    }

    /// The core's answer as the email-first setup's route. A profile this build can't read (a
    /// security, username template or route it doesn't know) is the guess for `email`.
    public static func route(_ result: CoreAPIV1.DetectProviderResult, email: EmailAddress) -> MailSetupRoute {
        let profile = result.profile
        guard let settings = settings(profile.settings) else { return .guess(for: email) }
        switch profile.route {
        case .google:
            return .google(workspace: profile.workspace ?? false)
        case .microsoft:
            return .microsoft(business: profile.business ?? false)
        case .appPassword:
            if let kind = profile.provider.flatMap(kind),
               let guide = MailProviderCatalog.appPasswordGuide(
                for: kind,
                profile: MailProviderProfile(
                    kind: kind,
                    imapHost: settings.imap.host, imapPort: UInt16(clamping: settings.imap.port),
                    smtpHost: settings.smtp.host, smtpPort: settings.smtp.port,
                    sentMailbox: profile.sentMailbox ?? "Sent"
                ),
                asksForICloudAddress: profile.asksForICloudAddress ?? false
               ) {
                return .appPassword(guide)
            }
            return .password(settings, providerName: profile.providerName)
        case .password:
            return .password(settings, providerName: profile.providerName)
        case .serverSettings:
            return .serverSettings(prefill: settings, note: profile.provider == .proton ? MailProviderCatalog.protonBridgeNote : nil)
        case .unknown:
            return .serverSettings(prefill: settings, note: nil)
        }
    }

    static func settings(_ settings: CoreAPIV1.ProviderSettings) -> MailServerSettings? {
        guard let imap = endpoint(settings.imap), let smtp = endpoint(settings.smtp) else { return nil }
        let username: MailUsernameTemplate
        switch settings.username {
        case .emailAddress: username = .emailAddress
        case .localPart: username = .localPart
        case .unknown: return nil
        }
        return MailServerSettings(imap: imap, smtp: smtp, username: username)
    }

    static func endpoint(_ endpoint: CoreAPIV1.ProviderEndpoint) -> MailServerEndpoint? {
        let security: MailSocketSecurity
        switch endpoint.security {
        case .ssl: security = .ssl
        case .startTLS: security = .startTLS
        case .onThisMac: security = .onThisMac
        case .unknown: return nil
        }
        return MailServerEndpoint(host: endpoint.host, port: endpoint.port, security: security)
    }

    static func kind(_ provider: CoreAPIV1.CatalogProvider) -> MailProviderKind? {
        switch provider {
        case .gmail: .gmail
        case .microsoft: .microsoft
        case .icloud: .icloud
        case .yahoo: .yahoo
        case .aol: .aol
        case .fastmail: .fastmail
        case .proton, .purelymail, .unknown: nil
        }
    }
}

#if DEBUG
extension PlainpostCore {
    /// `DetectProvider` against a Protocol/autoconfig-v1 detection.json case's scripted DNS and
    /// HTTP world (`DebugDetectProviderScripted`; the core needs `debugHooks`). Nothing reaches the
    /// network. The Swift reader of that family runs its cases through the ABI with it.
    public func debugDetectProviderScripted(caseJSON: String) async throws -> CoreAPIV1.DebugDetectProviderScriptedResult {
        let result = try await submitProvider(.debugDetectProviderScripted(.init(caseJSON: caseJSON)), coreTimeoutSeconds: 30, lateFailure: .timeout)
        guard case .debugDetectProviderScriptedResult(let detected) = result else { throw Self.unexpected(result) }
        return detected
    }
}
#endif
