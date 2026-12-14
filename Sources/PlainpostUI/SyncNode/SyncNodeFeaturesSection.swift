import SwiftUI

/// "What your Sync Node adds": the only place a Direct-only user learns these exist. Each feature
/// is a kit row: its icon tile, the title over what it does, and its state ("On", "Needs a server
/// update") trailing where the Node said.
struct SyncNodeFeaturesSection: View {
    let list: SyncNodeFeatureList

    var body: some View {
        FormSection(list.title) {
            ForEach(list.rows) { row in
                FormRow(row.title, subtitle: row.detail, icon: row.systemImage) {
                    if let state = row.state {
                        Text(state).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                }
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier("sync-node.features.\(row.id)")
            }
        }
        .syncNodeSettingsGroup("settings.sync-node.features")
    }
}
