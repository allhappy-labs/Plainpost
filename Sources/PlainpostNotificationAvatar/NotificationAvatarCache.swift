import CryptoKit
import Foundation

/// The sender photos new-mail notifications show, as small files the app writes and every
/// notification presenter reads: the iPhone's notification service extension (through the App
/// Group both share, since it may not use the network or Contacts), and the Mac's and iPhone's
/// own local alerts.
///
/// Two kinds of entry, looked up in the app's avatar order: a contact's photo for the exact
/// address, else the site icon of the address's domain. Neither found, the presenter draws the
/// monogram itself (`SenderAvatarImage.monogramPNG`), so the cache never holds one.
///
/// File names are SHA-256 digests of the lowercased address (or domain), never the address. The
/// cache is bounded by entries and bytes; the least recently used go first (a read or a write
/// counts as a use: the file's modification date).
public final class NotificationAvatarCache: @unchecked Sendable {
    /// The Info.plist key naming the App Group the iPhone app and its extension share.
    public static let appGroupInfoKey = "PLAINPOST_NOTIFICATION_APP_GROUP"

    public static let defaultMaxEntries = 400
    public static let defaultMaxBytes = 4 * 1024 * 1024

    /// A contact's photo, as the app's Contacts directory has it.
    public struct ContactPhoto: Equatable, Sendable {
        public let address: String
        public let imageData: Data

        public init(address: String, imageData: Data) {
            self.address = address
            self.imageData = imageData
        }
    }

    enum Kind: String, CaseIterable {
        case contact = "c"
        case siteIcon = "s"
    }

    public let directory: URL
    private let maxEntries: Int
    private let maxBytes: Int
    private let clock: @Sendable () -> Date
    private let lock = NSLock()
    private let fileManager = FileManager.default

    public init(
        directory: URL, maxEntries: Int = defaultMaxEntries, maxBytes: Int = defaultMaxBytes,
        clock: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.directory = directory
        self.maxEntries = max(1, maxEntries)
        self.maxBytes = max(1, maxBytes)
        self.clock = clock
    }

    /// The cache in the App Group `appGroup` names (the iPhone app's and its extension's), else
    /// nil. `appGroup` nil reads it from the running bundle's Info.plist.
    public static func shared(appGroup: String? = nil) -> NotificationAvatarCache? {
        let group = appGroup ?? (Bundle.main.object(forInfoDictionaryKey: appGroupInfoKey) as? String)
        guard let group, !group.isEmpty, !group.contains("$("),
              let container = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: group) else { return nil }
        return NotificationAvatarCache(directory: container.appendingPathComponent("Library/Caches/NotificationAvatars", isDirectory: true))
    }

    /// The app's cache: the App Group's when the app has one (the iPhone), else one in the
    /// app's own Caches folder (the Mac, which presents its alerts in-process).
    public static func app() -> NotificationAvatarCache {
        if let shared = shared() { return shared }
        let caches = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        return NotificationAvatarCache(directory: caches.appendingPathComponent("Plainpost/NotificationAvatars", isDirectory: true))
    }

    // MARK: Reading

    /// The sender's photo in the app's order: the contact's photo for this exact address, else
    /// the site icon of its domain (only when `includeSiteIcons`). Nil when neither is cached.
    /// Site icons are skipped too while the app has them turned off (`siteIconsEnabled`), so a
    /// reader that can't see the app's settings (the extension) honours Load Site Icons as well.
    public func avatar(forSender address: String, includeSiteIcons: Bool = true) -> Data? {
        if let key = Self.addressKey(address), let data = read(.contact, key) { return data }
        guard includeSiteIcons, siteIconsEnabled, let key = Self.domainKey(address) else { return nil }
        return read(.siteIcon, key)
    }

    /// Load Site Icons as the app last mirrored it here (on by default, as the setting is).
    public var siteIconsEnabled: Bool {
        !fileManager.fileExists(atPath: siteIconsOffURL.path)
    }

    // MARK: Writing (the app)

    /// Caches the site icon `data` (any image) for `address`'s domain.
    public func storeSiteIcon(_ data: Data, forSender address: String) {
        guard let normalized = Self.normalizedAddress(address), let at = normalized.lastIndex(of: "@") else { return }
        storeSiteIcon(data, forDomain: String(normalized[normalized.index(after: at)...]))
    }

    /// Caches the site icon `data` (any image) for every address at `domain`.
    public func storeSiteIcon(_ data: Data, forDomain domain: String) {
        guard siteIconsEnabled, let key = Self.domainKey(domain: domain),
              let image = SenderAvatarImage.normalized(data, opaque: false) else { return }
        lock.withLock {
            guard siteIconsEnabled else { return }
            write(image, kind: .siteIcon, key: key)
            evictLocked()
        }
    }

    /// Removes every site icon (Load Site Icons was turned off).
    public func removeSiteIcons() {
        lock.withLock { removeLocked(kind: .siteIcon) }
    }

    /// Mirrors Load Site Icons for every reader of the cache (the app calls it at launch and
    /// whenever the setting changes). Off removes the cached icons and keeps new ones out.
    public func setSiteIconsEnabled(_ enabled: Bool) {
        lock.withLock {
            if enabled {
                try? fileManager.removeItem(at: siteIconsOffURL)
            } else {
                try? fileManager.createDirectory(at: directory, withIntermediateDirectories: true)
                try? Data().write(to: siteIconsOffURL, options: .atomic)
                removeLocked(kind: .siteIcon)
            }
        }
    }

    /// Makes the cached contact photos exactly `photos`: new and changed ones are written, ones
    /// no longer in Contacts removed. An empty list (no Contacts access) removes them all. Only
    /// the first three quarters of `maxEntries` addresses are kept, in the order given, so site
    /// icons always keep some room.
    public func syncContactPhotos(_ photos: [ContactPhoto]) {
        lock.withLock {
            var desired: [String: ContactPhoto] = [:]
            var order: [String] = []
            for photo in photos {
                guard let key = Self.addressKey(photo.address), desired[key] == nil else { continue }
                desired[key] = photo
                order.append(key)
                if order.count >= contactLimit { break }
            }
            var manifest = readManifest()
            for name in entryNames(kind: .contact) {
                let key = String(name.dropFirst(2).dropLast(Self.fileExtension.count))
                if desired[key] == nil {
                    try? fileManager.removeItem(at: directory.appendingPathComponent(name))
                    manifest.removeValue(forKey: key)
                }
            }
            manifest = manifest.filter { desired[$0.key] != nil }
            for key in order {
                guard let photo = desired[key] else { continue }
                let digest = Self.digest(photo.imageData)
                let url = fileURL(.contact, key)
                if manifest[key] == digest, fileManager.fileExists(atPath: url.path) { continue }
                guard let image = SenderAvatarImage.normalized(photo.imageData, opaque: true) else {
                    try? fileManager.removeItem(at: url)
                    manifest.removeValue(forKey: key)
                    continue
                }
                write(image, kind: .contact, key: key)
                manifest[key] = digest
            }
            writeManifest(manifest)
            evictLocked()
        }
    }

    /// Removes every contact photo (Contacts access is gone).
    public func removeContactPhotos() {
        lock.withLock {
            removeLocked(kind: .contact)
            try? fileManager.removeItem(at: manifestURL)
        }
    }

    /// Removes everything (the last account was removed from this device).
    public func removeAll() {
        lock.withLock { try? fileManager.removeItem(at: directory) }
    }

    // MARK: Keys

    /// The lowercased address of `sender` (a bare address or `Name <address>`); nil without an "@".
    static func normalizedAddress(_ sender: String) -> String? {
        let address = SenderMonogram.address(from: sender).lowercased()
        guard let at = address.lastIndex(of: "@"), at != address.startIndex,
              address.index(after: at) != address.endIndex else { return nil }
        return address
    }

    static func addressKey(_ sender: String) -> String? {
        normalizedAddress(sender).map { hashedKey(kind: .contact, value: $0) }
    }

    static func domainKey(_ sender: String) -> String? {
        guard let address = normalizedAddress(sender), let at = address.lastIndex(of: "@") else { return nil }
        return domainKey(domain: String(address[address.index(after: at)...]))
    }

    static func domainKey(domain: String) -> String? {
        let domain = domain.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard domain.contains("."), !domain.contains("@") else { return nil }
        return hashedKey(kind: .siteIcon, value: domain)
    }

    private static func hashedKey(kind: Kind, value: String) -> String {
        var input = Data("plainpost.notification-avatar.v1\0".utf8)
        input.append(Data(kind.rawValue.utf8))
        input.append(0)
        input.append(Data(value.utf8))
        return SHA256.hash(data: input).map { String(format: "%02x", $0) }.joined()
    }

    private static func digest(_ data: Data) -> String {
        SHA256.hash(data: data).prefix(16).map { String(format: "%02x", $0) }.joined()
    }

    // MARK: Files

    private static let fileExtension = ".img"
    private var manifestURL: URL { directory.appendingPathComponent("contacts.json") }
    private var contactLimit: Int { max(1, maxEntries * 3 / 4) }
    private var siteIconsOffURL: URL { directory.appendingPathComponent("site-icons-off") }

    private func fileURL(_ kind: Kind, _ key: String) -> URL {
        directory.appendingPathComponent("\(kind.rawValue)-\(key)\(Self.fileExtension)")
    }

    private func read(_ kind: Kind, _ key: String) -> Data? {
        let url = fileURL(kind, key)
        guard let data = try? Data(contentsOf: url), !data.isEmpty else { return nil }
        // A read is a use: the least recently used are evicted first.
        try? fileManager.setAttributes([.modificationDate: clock()], ofItemAtPath: url.path)
        return data
    }

    private func write(_ data: Data, kind: Kind, key: String) {
        try? fileManager.createDirectory(at: directory, withIntermediateDirectories: true)
        let url = fileURL(kind, key)
#if os(iOS)
        // The extension runs while the iPhone is locked, after its first unlock.
        let options: Data.WritingOptions = [.atomic, .completeFileProtectionUntilFirstUserAuthentication]
#else
        let options: Data.WritingOptions = [.atomic]
#endif
        guard (try? data.write(to: url, options: options)) != nil else { return }
        try? fileManager.setAttributes([.modificationDate: clock()], ofItemAtPath: url.path)
    }

    private func entryNames(kind: Kind? = nil) -> [String] {
        let names = (try? fileManager.contentsOfDirectory(atPath: directory.path)) ?? []
        return names.filter { name in
            guard name.hasSuffix(Self.fileExtension) else { return false }
            if let kind { return name.hasPrefix("\(kind.rawValue)-") }
            return Kind.allCases.contains { name.hasPrefix("\($0.rawValue)-") }
        }
    }

    private func removeLocked(kind: Kind) {
        for name in entryNames(kind: kind) {
            try? fileManager.removeItem(at: directory.appendingPathComponent(name))
        }
    }

    /// Drops the least recently used entries until the cache is within both bounds.
    private func evictLocked() {
        var entries = entryNames().compactMap { name -> (url: URL, used: Date, bytes: Int)? in
            let url = directory.appendingPathComponent(name)
            guard let attributes = try? fileManager.attributesOfItem(atPath: url.path) else { return nil }
            return (url, attributes[.modificationDate] as? Date ?? .distantPast, (attributes[.size] as? NSNumber)?.intValue ?? 0)
        }
        var bytes = entries.reduce(0) { $0 + $1.bytes }
        guard entries.count > maxEntries || bytes > maxBytes else { return }
        entries.sort { $0.used != $1.used ? $0.used < $1.used : $0.url.lastPathComponent < $1.url.lastPathComponent }
        var count = entries.count
        for entry in entries where count > maxEntries || bytes > maxBytes {
            try? fileManager.removeItem(at: entry.url)
            count -= 1
            bytes -= entry.bytes
        }
    }

    private func readManifest() -> [String: String] {
        guard let data = try? Data(contentsOf: manifestURL),
              let manifest = try? JSONDecoder().decode([String: String].self, from: data) else { return [:] }
        return manifest
    }

    private func writeManifest(_ manifest: [String: String]) {
        guard !manifest.isEmpty else {
            try? fileManager.removeItem(at: manifestURL)
            return
        }
        try? fileManager.createDirectory(at: directory, withIntermediateDirectories: true)
        try? JSONEncoder().encode(manifest).write(to: manifestURL, options: .atomic)
    }
}
