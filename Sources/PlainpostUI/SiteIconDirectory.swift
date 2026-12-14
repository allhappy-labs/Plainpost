import Combine
import Foundation
import PlainpostNotificationAvatar
import SwiftUI

@MainActor
public final class SiteIconDirectoryModel: ObservableObject {
    @Published private var iconData: [String: Data] = [:]

    private let cache: SiteIconCache
    private let fetcher: SiteIconFetcher
    private let fetchEnabled: () -> Bool
    private var inFlight: [String: Task<Void, Never>] = [:]
    /// Where new-mail notifications find site icons (`NotificationAvatarCache`): each icon
    /// this directory resolves while Load Site Icons is on. Nil outside the apps.
    private let avatarCache: NotificationAvatarCache?
    private var avatarWrites: Task<Void, Never>?

    init(
        cache: SiteIconCache, fetcher: SiteIconFetcher, defaults: UserDefaults = .standard,
        avatarCache: NotificationAvatarCache? = nil
    ) {
        self.cache = cache
        self.fetcher = fetcher
        self.fetchEnabled = { SiteIconPreference.fetchEnabled(defaults: defaults) }
        self.avatarCache = avatarCache
        // At launch: the extension can't read this app's settings, so the cache carries it.
        avatarCache?.setSiteIconsEnabled(SiteIconPreference.fetchEnabled(defaults: defaults))
    }

    private init(
        cache: SiteIconCache,
        fetcher: SiteIconFetcher,
        fetchEnabled: @escaping () -> Bool
    ) {
        self.cache = cache
        self.fetcher = fetcher
        self.fetchEnabled = fetchEnabled
        self.avatarCache = nil
    }

    public static func system() -> SiteIconDirectoryModel {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        let root = base.appendingPathComponent("Plainpost/SiteIcons", isDirectory: true)
        return try! SiteIconDirectoryModel(cache: SiteIconCache(rootURL: root), fetcher: SiteIconFetcher(), avatarCache: .app())
    }

#if DEBUG
    public static func debugAcceptance(rootURL: URL) throws -> SiteIconDirectoryModel {
        try SiteIconDirectoryModel(
            cache: SiteIconCache(rootURL: rootURL.appendingPathComponent("SiteIcons", isDirectory: true)),
            fetcher: SiteIconFetcher(),
            fetchEnabled: { false }
        )
    }

    static func debugAcceptance(
        rootURL: URL,
        client: any SiteIconHTTPClient
    ) throws -> SiteIconDirectoryModel {
        try SiteIconDirectoryModel(
            cache: SiteIconCache(rootURL: rootURL),
            fetcher: SiteIconFetcher(client: client),
            fetchEnabled: { false }
        )
    }
#endif

    func data(for sender: String) -> Data? {
        guard let domain = SiteIconDomain(sender: sender) else { return nil }
        return iconData[domain.host]
    }

    func resolveIfNeeded(sender: String) {
        guard let domain = SiteIconDomain(sender: sender), iconData[domain.host] == nil, inFlight[domain.host] == nil else { return }
        inFlight[domain.host] = Task { [weak self] in
            await self?.resolve(domain)
        }
    }

    func clear() async {
        try? await cache.clear()
        iconData = [:]
        // Cleared: notifications drop them too, after any write still under way.
        await avatarWrites?.value
        avatarCache?.removeSiteIcons()
    }

    /// Load Site Icons changed (the Privacy page): mirrored into the notification avatar cache
    /// before this returns, so the extension stops showing site icons at once when it's off.
    func siteIconPreferenceChanged(enabled: Bool) {
        avatarCache?.setSiteIconsEnabled(enabled)
    }

    func waitForAvatarWritesForTesting() async {
        await avatarWrites?.value
    }

    func waitForIdleForTesting() async {
        while !inFlight.isEmpty { await Task.yield() }
    }

    private func resolve(_ domain: SiteIconDomain) async {
        defer { inFlight[domain.host] = nil }
        if let cached = try? await cache.cachedIcon(for: domain) {
            if let data = cached.pngData { iconData[domain.host] = data; publishToNotifications(data, for: domain); return }
            if cached.isNegativeCached { return }
        }
        guard fetchEnabled() else { return }
        do {
            let data = try await fetcher.fetchPNG(for: domain)
            try await cache.storeSuccess(domain, pngData: data)
            iconData[domain.host] = data
            publishToNotifications(data, for: domain)
        } catch {
            try? await cache.storeFailure(domain)
        }
    }
}

extension SiteIconDirectoryModel {
    /// Gives the notification avatar cache a resolved icon, off the main actor, one after another.
    fileprivate func publishToNotifications(_ data: Data, for domain: SiteIconDomain) {
        guard let avatarCache, fetchEnabled() else { return }
        let host = domain.host
        let previous = avatarWrites
        avatarWrites = Task.detached(priority: .utility) {
            await previous?.value
            avatarCache.storeSiteIcon(data, forDomain: host)
        }
    }
}

private struct MailSiteIconDirectoryKey: EnvironmentKey {
    static let defaultValue: SiteIconDirectoryModel? = nil
}

extension EnvironmentValues {
    var mailSiteIconDirectory: SiteIconDirectoryModel? {
        get { self[MailSiteIconDirectoryKey.self] }
        set { self[MailSiteIconDirectoryKey.self] = newValue }
    }
}

public extension View {
    func mailSiteIconDirectory(_ model: SiteIconDirectoryModel) -> some View {
        environment(\.mailSiteIconDirectory, model)
    }
}
