import PlainpostCore

/// What the "What your Sync Node adds" section shows (spec §4.2). Pure value: the
/// views only render it.
struct SyncNodeFeatureList: Equatable {
    enum Mode: Equatable {
        /// No Sync Node yet: the list advertises what one adds.
        case advertise
        /// A connected Node: each row says "On" or "Needs a Sync Node update".
        case connected(nodeFeatures: Set<String>?)
    }

    struct Row: Equatable, Identifiable {
        let id: String
        let title: String
        let detail: String
        let systemImage: String
        let features: [SyncNodeFeature]
        let state: String?
    }

    static let onText = "On"

    private static func catalog(_ wording: NodeWording) -> [(id: String, title: String, detail: String, systemImage: String, features: [SyncNodeFeature])] { [
        ("send-later", "Send Later", "Write now, and \(wording.yourName) sends it at the time you pick.", "paperplane", [.scheduledSend]),
        ("follow-up", "Follow-up reminders", "Get a reminder when nobody has replied.", "bell.badge", [.followUp]),
        ("snooze", "Remind Me", "Hide a conversation until later. It comes back to your Inbox on time.", "clock", [.snooze]),
        ("synced-rules-templates", "Rules, snippets and writing style on all your devices", "Set them up once and use them on your iPhone and Mac. Your AI writing style follows you too.", "arrow.triangle.2.circlepath", [.rules, .templates]),
        ("node-rules", "Rules that run while your devices are off", "\(wording.yourNameCapitalized) sorts new mail as it arrives.", "server.rack", [.rules]),
    ] }

    /// On a hosted Node (Plainpost Sync) the section speaks of Plainpost Sync.
    let hosted: Bool
    let rows: [Row]

    /// "What your Sync Node adds" / "What Plainpost Sync adds".
    var title: String { "What \(wording.yourName) adds" }
    private var wording: NodeWording { hosted ? .hosted : .selfHost }

    /// "Needs a Sync Node update"; a hosted Node is updated for you.
    static func needsUpdateText(hosted: Bool) -> String { hosted ? PlainpostSyncCopy.featureNotAvailable : "Needs a server update" }

    init(mode: Mode, hosted: Bool = false) {
        self.hosted = hosted
        let needsUpdateText = Self.needsUpdateText(hosted: hosted)
        rows = Self.catalog(hosted ? .hosted : .selfHost).map { entry in
            let state: String?
            switch mode {
            case .advertise, .connected(nodeFeatures: nil):
                state = nil
            case let .connected(nodeFeatures?):
                state = entry.features.allSatisfy { nodeFeatures.contains($0.capability) } ? Self.onText : needsUpdateText
            }
            return Row(id: entry.id, title: entry.title, detail: entry.detail, systemImage: entry.systemImage, features: entry.features, state: state)
        }
    }
}
