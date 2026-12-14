import Foundation

/// The version handshake between this app and a Sync Node (team-foundations design §3.2, issue #22;
/// `Protocol/node-sync-v1/errors.md`, "Version handshake").
///
/// Every request says who is asking:
///
///     Plainpost-Client: ios/1.4.0 protocol=1
///     Plainpost-Features: delta_wait.v1 mutation_recorded.v1
///
/// and every answer says what answered: `Plainpost-Node: protocol=1`. None of it is signed: it
/// chooses between answers the client is entitled to anyway. A Node refuses a client below its
/// minimum level (`NodeSyncProblemReason.clientUpdateRequired`), and a client refuses a Node two
/// levels below its own ("Update your Sync Node").
///
/// The Go twin is `Services/PlainpostGo/protocol/handshake`, which the core's own requests and the
/// Node use; `Protocol/node-session-v1/fixtures/handshake-v1.json` pins every rule for both.
public enum NodeHandshake {
    public static let clientHeader = "Plainpost-Client"
    public static let featuresHeader = "Plainpost-Features"
    public static let nodeHeader = "Plainpost-Node"
    /// The protocol level this code speaks. Level 1 is the first.
    public static let level = 1
    static let maximumLevel = 9999
    static let maximumFeatures = 64
    /// The feature a client names when it understands a mutation answered "recorded".
    public static let mutationRecorded = "mutation_recorded.v1"
    /// The feature this app names to Central (#100): it answers `recent_sign_in_required` on the warning address and
    /// the billing portal by stepping up (`HostedSignInGate`), so Central asks it for a recent strong sign-in there.
    /// Go: `hosted.StepUpFeature`.
    public static let hostedStepUp = "hosted_step_up.v1"

    /// What a request's headers say of its client.
    public struct Client: Equatable, Sendable {
        public let platform: String
        /// The client's own release, for a person reading the Node's log.
        public let version: String
        public let level: Int
        /// The feature strings the client understands, ascending and distinct (`name.vN`).
        public let features: [String]

        public init(platform: String, version: String, level: Int, features: [String] = []) {
            self.platform = platform; self.version = version; self.level = level; self.features = features
        }

        public func has(_ feature: String) -> Bool { features.contains(feature) }

        /// The `Plainpost-Client` value, or nil for a client that cannot be written.
        public var clientValue: String? {
            guard validPlatform(platform), validVersion(version), (1...NodeHandshake.maximumLevel).contains(level) else { return nil }
            return "\(platform)/\(version) protocol=\(level)"
        }

        /// The `Plainpost-Features` value (empty: the header is left out), or nil for features that
        /// cannot be written.
        public var featuresValue: String? {
            validFeatures(features) ? features.joined(separator: " ") : nil
        }
    }

    /// This app: its platform, its bundle's version when that fits the header ("0" otherwise), this
    /// code's level, and the features the Swift transport reads.
    public static let current: Client = {
        #if os(iOS)
        let platform = "ios"
        #elseif os(macOS)
        let platform = "macos"
        #else
        let platform = "other"
        #endif
        return Client(platform: platform, version: appVersion, level: level, features: [mutationRecorded])
    }()

    /// This app as Central's hosted routes read it (`HostedCentralClient` sends it on every request): the same
    /// platform, version and level as `current`, naming only `hostedStepUp`.
    /// `Protocol/hosted-session-v1/fixtures/client-headers.json` pins the values.
    public static let central = centralClient(platform: current.platform, version: appVersion)

    /// The client `central` is for a platform and version.
    public static func centralClient(platform: String, version: String) -> Client {
        Client(platform: platform, version: version, level: level, features: [hostedStepUp])
    }

    /// The app's release as the handshake carries it: the bundle's short version when it fits, else "0".
    public static let appVersion: String = {
        let bundle = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? ""
        return validVersion(bundle) ? bundle : "0"
    }()

    /// How a request's handshake headers read.
    public enum Reading: Equatable, Sendable {
        case declared(Client)
        /// No `Plainpost-Client` header: below every minimum.
        case missing
        /// A header is there and cannot be read: the request is invalid.
        case malformed
    }

    /// Reads a request's headers as a Node does; `client` nil is no `Plainpost-Client` header at all.
    /// The client value is `<platform>/<version> protocol=<level>`; further `name=value` words after
    /// it are for a later level and skipped. The features value is feature strings, ascending and
    /// distinct, separated by single spaces; none is no features.
    public static func parseClient(_ client: String?, features: String?) -> Reading {
        guard let client else { return .missing }
        let words = client.split(separator: " ", omittingEmptySubsequences: false).map(String.init)
        guard words.count >= 2, let slash = words[0].firstIndex(of: "/"), words[1].hasPrefix("protocol=") else { return .malformed }
        let platform = String(words[0][..<slash]), version = String(words[0][words[0].index(after: slash)...])
        let levelText = String(words[1].dropFirst("protocol=".count))
        guard validPlatform(platform), validVersion(version), let level = parseLevel(levelText),
              words.dropFirst(2).allSatisfy({ validParameter($0) && !$0.hasPrefix("protocol=") }) else { return .malformed }
        var named: [String] = []
        if let features, !features.isEmpty {
            named = features.split(separator: " ", omittingEmptySubsequences: false).map(String.init)
            guard validFeatures(named) else { return .malformed }
        }
        return .declared(Client(platform: platform, version: version, level: level, features: named))
    }

    /// The `Plainpost-Node` value of a Node at `level`.
    public static func nodeValue(_ level: Int) -> String { "protocol=\(level)" }

    /// Reads a `Plainpost-Node` value. A Node that sends none, or one that cannot be read, predates
    /// the handshake: level 0.
    public static func parseNode(_ value: String?) -> Int {
        guard let first = value?.split(separator: " ", omittingEmptySubsequences: false).first, first.hasPrefix("protocol=") else { return 0 }
        return parseLevel(String(first.dropFirst("protocol=".count))) ?? 0
    }

    /// The lowest client level a Node at `nodeLevel` serves to a client on `platform`. A hosted Node
    /// requires its own level of our Apple apps, which ship with the managed tier, and one below of
    /// everything else; a self-hosted Node accepts one below from everyone. Level 1 is the lowest there is.
    public static func minimumClientLevel(nodeLevel: Int, hosted: Bool, platform: String) -> Int {
        if hosted, platform == "ios" || platform == "macos" { return max(nodeLevel, 1) }
        return max(nodeLevel, 2) - 1
    }

    /// A Node's answer to a request's handshake.
    public enum Admission: String, Sendable {
        case served
        case invalidRequest = "invalid_request"
        case clientUpdateRequired = "client_update_required"
    }

    /// Decides a request for a Node at `nodeLevel`: the answer, the minimum level the Node serves that
    /// client (0 with an invalid request), and the client it could read.
    public static func admit(nodeLevel: Int, hosted: Bool, client: String?, features: String?) -> (admission: Admission, minimum: Int, client: Client?) {
        switch parseClient(client, features: features) {
        case .missing:
            return (.clientUpdateRequired, minimumClientLevel(nodeLevel: nodeLevel, hosted: hosted, platform: ""), nil)
        case .malformed:
            return (.invalidRequest, 0, nil)
        case let .declared(declared):
            let minimum = minimumClientLevel(nodeLevel: nodeLevel, hosted: hosted, platform: declared.platform)
            return (declared.level < minimum ? .clientUpdateRequired : .served, minimum, declared)
        }
    }

    /// How a client stands to the level of the Node it talks to.
    public enum NodeStanding: String, Sendable {
        /// At the client's level or above; a Node above decides for itself whether it still serves this client.
        case current
        /// The client uses its path for the level before its own.
        case oneBelow = "one_below"
        /// Two levels below or more: the person has to update the Sync Node.
        case updateNode = "update_node"
    }

    public static func judgeNode(clientLevel: Int, nodeLevel: Int) -> NodeStanding {
        if nodeLevel >= clientLevel { return .current }
        return nodeLevel + 1 == clientLevel ? .oneBelow : .updateNode
    }

    /// How a client reads an answer it could not decode.
    public enum Failure: String, Sendable {
        case invalidResponse = "invalid_response"
        /// The Node is at a higher level, so the answer is one a newer client reads: update Plainpost.
        case updateClient = "update_client"
    }

    public static func judgeDecodeFailure(clientLevel: Int, nodeLevel: Int) -> Failure {
        nodeLevel > clientLevel ? .updateClient : .invalidResponse
    }

    // MARK: - Patterns

    private static let lowercase = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyz")
    private static let digits = CharacterSet(charactersIn: "0123456789")
    private static let versionCharacters = CharacterSet(charactersIn: "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ.+_-")

    private static func matches(_ text: String, _ allowed: CharacterSet, _ length: ClosedRange<Int>) -> Bool {
        length.contains(text.unicodeScalars.count) && text.unicodeScalars.allSatisfy(allowed.contains)
    }

    private static func startsWithLetter(_ text: String) -> Bool {
        text.unicodeScalars.first.map(lowercase.contains) ?? false
    }

    fileprivate static func validPlatform(_ platform: String) -> Bool {
        startsWithLetter(platform) && matches(platform, lowercase.union(digits), 1...16)
    }

    fileprivate static func validVersion(_ version: String) -> Bool { matches(version, versionCharacters, 1...32) }

    /// A level is 1 to 9999, written without a sign or leading zeros.
    private static func parseLevel(_ text: String) -> Int? {
        guard matches(text, digits, 1...4), text.first != "0" else { return nil }
        return Int(text)
    }

    /// `name.vN`: a name of up to 48 lower-case letters, digits and underscores that starts with a
    /// letter, then a version of up to four digits.
    private static func validFeature(_ feature: String) -> Bool {
        guard let dot = feature.lastIndex(of: ".") else { return false }
        let name = String(feature[..<dot]), version = String(feature[feature.index(after: dot)...])
        return startsWithLetter(name) && matches(name, lowercase.union(digits).union(CharacterSet(charactersIn: "_")), 1...48)
            && version.hasPrefix("v") && matches(String(version.dropFirst()), digits, 1...4)
    }

    fileprivate static func validFeatures(_ features: [String]) -> Bool {
        features.count <= maximumFeatures && features.allSatisfy(validFeature)
            && zip(features, features.dropFirst()).allSatisfy { Data($0.utf8).lexicographicallyPrecedes(Data($1.utf8)) }
    }

    /// `name=value`: a lower-case name (letters, digits, hyphens; up to 32) and a value of 1 to 64
    /// visible ASCII characters.
    private static func validParameter(_ word: String) -> Bool {
        guard let equals = word.firstIndex(of: "=") else { return false }
        let name = String(word[..<equals]), value = word[word.index(after: equals)...]
        return startsWithLetter(name) && matches(name, lowercase.union(digits).union(CharacterSet(charactersIn: "-")), 1...32)
            && (1...64).contains(value.unicodeScalars.count) && value.unicodeScalars.allSatisfy { (0x21...0x7E).contains($0.value) }
    }
}

private func validPlatform(_ platform: String) -> Bool { NodeHandshake.validPlatform(platform) }
private func validVersion(_ version: String) -> Bool { NodeHandshake.validVersion(version) }
private func validFeatures(_ features: [String]) -> Bool { NodeHandshake.validFeatures(features) }
