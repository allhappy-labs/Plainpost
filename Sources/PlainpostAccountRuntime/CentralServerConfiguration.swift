import Foundation
import PlainpostAccountProtocol
import PlainpostAccounts

public struct CentralServerConfiguration: Sendable, Equatable {
    public enum ValidationError: Error, Sendable, Equatable {
        case malformedConfiguration
        case httpsRequired
        case hostRequired
        case rootOriginRequired
        case forbiddenURLComponents
    }

    public let origin: URL

    public init(originText: String) throws {
        guard !originText.isEmpty,
              originText.unicodeScalars.allSatisfy({
                  !CharacterSet.whitespacesAndNewlines.contains($0)
                      && !CharacterSet.controlCharacters.contains($0)
              })
        else { throw ValidationError.malformedConfiguration }
        guard var components = URLComponents(string: originText), components.scheme != nil else {
            throw ValidationError.malformedConfiguration
        }
        guard components.scheme?.lowercased() == "https" else { throw ValidationError.httpsRequired }
        guard let host = components.host, !host.isEmpty else { throw ValidationError.hostRequired }
        guard components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil
        else { throw ValidationError.forbiddenURLComponents }
        guard components.path.isEmpty || components.path == "/" else { throw ValidationError.rootOriginRequired }
        if let port = components.port, !(1 ... 65_535).contains(port) {
            throw ValidationError.forbiddenURLComponents
        }
        components.scheme = "https"
        components.host = host.lowercased()
        components.path = ""
        if components.port == 443 { components.port = nil }
        guard let url = components.url else { throw ValidationError.malformedConfiguration }
        origin = url
    }

    /// The Info.plist key that carries the app's Central origin, set from the
    /// `PLAINPOST_CENTRAL_ORIGIN` build setting.
    public static let originInfoKey = "PlainpostCentralOrigin"

    /// The origin text the app was built with, read from the main bundle's Info.plist or, in the Mac's
    /// `PlainpostService.app` helper, from the containing Plainpost.app's (`PackagedAppInfo`).
    /// `nil` when the key is absent; a non-string value reads as empty, so it resolves as
    /// invalid rather than as no server.
    public static var bundledOriginText: String? { originText(in: PackagedAppInfo.dictionaries(for: .main)) }

    static func originText(in dictionaries: [[String: Any]]) -> String? {
        guard let value = dictionaries.lazy.compactMap({ $0[originInfoKey] }).first else { return nil }
        return value as? String ?? ""
    }

    /// The Info.plist key that carries the passkey relying party the app signs in to, set from the
    /// `PLAINPOST_PASSKEY_RP_ID` build setting: `plainpost.dev` for release builds, `staging.plainpost.dev` for
    /// builds against staging (email-passkey sign-in design §3). It is the domain of the app's
    /// `webcredentials` associated domain, and Central's `PLAINPOST_PASSKEY_RP_ID` must name the same.
    public static let passkeyRelyingPartyInfoKey = "PlainpostPasskeyRelyingPartyID"

    /// The bundled relying party ID, nil when absent or not a lower-case DNS name (a build without passkeys,
    /// such as a SwiftPM test run).
    public static var bundledPasskeyRelyingPartyID: String? {
        validRelyingPartyID(Bundle.main.object(forInfoDictionaryKey: passkeyRelyingPartyInfoKey) as? String)
    }

    /// A lower-case DNS name of two labels or more, as Central's `validRPID` (and WebAuthn) wants.
    public static func validRelyingPartyID(_ text: String?) -> String? {
        guard let text, !text.isEmpty, text.utf8.count <= 253, text.contains(".") else { return nil }
        for label in text.utf8.split(separator: UInt8(ascii: "."), omittingEmptySubsequences: false) {
            guard !label.isEmpty, label.count <= 63, label.first != UInt8(ascii: "-"), label.last != UInt8(ascii: "-"),
                  label.allSatisfy({ ($0 >= 0x61 && $0 <= 0x7a) || ($0 >= 0x30 && $0 <= 0x39) || $0 == 0x2d })
            else { return nil }
        }
        return text
    }
}

public enum CentralServerResolution: Sendable, Equatable {
    public enum Problem: Sendable, Equatable {
        case invalidBundledConfiguration
    }

    case configured(CentralServerConfiguration)
    /// The app bundles no server.
    case setupRequired
    case unavailable(Problem)
}

/// The Plainpost server this device uses: always the one the app is built with (its
/// `PlainpostCentralOrigin` Info.plist key). Only Turn On and the hosted client read it.
public enum CentralServerConfigurationResolver {
    /// The origin must already be canonical (lowercase host, no trailing slash, no :443), the
    /// same form the Node reports in its link challenge.
    public static func resolve(bundledOrigin: String? = CentralServerConfiguration.bundledOriginText) -> CentralServerResolution {
        guard let bundledOrigin else { return .setupRequired }
        guard let configuration = try? CentralServerConfiguration(originText: bundledOrigin),
              configuration.origin.absoluteString == bundledOrigin
        else { return .unavailable(.invalidBundledConfiguration) }
        return .configured(configuration)
    }

    /// The origin the core is opened with (`PlainpostCore.Configuration.centralOrigin`, #87), so a writer keeps the
    /// account bootstrap manifest current from this Central: the canonical form `resolve` accepts, or nil when the
    /// build has no server or an invalid one (the core then holds its bundled manifest; it never fails to open).
    public static func coreOrigin(bundledOrigin: String? = CentralServerConfiguration.bundledOriginText) -> String? {
        guard case .configured(let configuration) = resolve(bundledOrigin: bundledOrigin) else { return nil }
        return configuration.origin.absoluteString
    }

    /// Deletes the server selection older builds kept in the Keychain: only ever a copy of their
    /// bundle's origin, unused now. Called at launch; a no-op once it is gone.
    public static func removeStoredSelection(secretStore: any AccountSecretStoring = KeychainAccountSecretStore(), accessGroup: String? = nil) {
        try? secretStore.delete(AccountSecretKey(service: "com.marynavdovenko.Plainpost.Account", account: "central.server.selection.v1", accessGroup: accessGroup))
    }
}
