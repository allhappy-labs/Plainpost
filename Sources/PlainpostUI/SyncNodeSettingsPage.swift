import SwiftUI

/// The Settings "Sync Node" page on both platforms: the Node-account page once this device
/// has one, otherwise Set Up a Sync Node and Join with a Code. The host gives the page model
/// (`PlainpostSettingsHost.nodeAccountPage`); `nodeSettings` is the Node status the runtime
/// reports, where it has one.
struct SyncNodeSettingsPage: View {
    let nodeSettings: SyncNodeSettingsViewModel?
    @Environment(\.plainpostSettingsHost) private var host

    var body: some View {
        SettingsPage(.syncNode) {
            if let model = host.nodeAccountPage {
                NodeAccountPageSwitch(model: model, nodeSettings: nodeSettings)
            } else {
                SyncNodeOverviewSection(overview: .noSyncNode)
                SyncNodeFeaturesSection(list: SyncNodeFeatureList(mode: .advertise))
            }
        }
        .nodeAccountPageFlows(host.nodeAccountPage)
    }
}

/// The Node-account page once this device has a Node account (or is setting one up or
/// joining one); otherwise the entry points.
private struct NodeAccountPageSwitch: View {
    @ObservedObject var model: NodeAccountPageModel
    let nodeSettings: SyncNodeSettingsViewModel?

    var body: some View {
        if model.ownsPage {
            NodeAccountPageContent(model: model, nodeSettings: nodeSettings)
        } else {
            NodeAccountEntrySection(model: model)
            SyncNodeFeaturesSection(list: SyncNodeFeatureList(mode: .advertise))
        }
    }
}

extension View {
    /// The Node-account sheets (Join with a Code, Add a Device) and the Set Up file picker,
    /// on the Sync Node page itself (outside its lazy form, so they present from any row).
    public func nodeAccountPageFlows(_ model: NodeAccountPageModel?) -> some View {
        modifier(NodeAccountPageFlowsModifier(model: model))
    }
}

private struct NodeAccountPageFlowsModifier: ViewModifier {
    let model: NodeAccountPageModel?

    func body(content: Content) -> some View {
        if let model {
            content
                .nodeAccountFlows(model)
                // While the page shows, a join link opened elsewhere presents here (the
                // newest presenter), so one waiting behind another sheet still shows.
                .nodeAccountJoinLinks(model)
                .task { await model.load() }
        } else {
            content
        }
    }
}

/// The page's first section: the state's icon tile, its title and detail lines (the page's one
/// connection status: the title keeps the status row's identifier), then its actions in one kit
/// action row (Mac: trailing buttons, the first the primary; iPhone: a text row each).
struct SyncNodeOverviewSection: View {
    let overview: SyncNodeOverview
    var perform: @MainActor (SyncNodeOverview.Action) -> Void = { _ in }

    var body: some View {
        FormSection {
            summary
            if let primary = overview.actions.first {
                FormActionRow {
                    ForEach(overview.actions.dropFirst(), id: \.self) { action in
                        actionButton(action, role: .secondary)
                    }
                } primary: {
                    actionButton(primary, role: .primary)
                }
                .disabled(overview.actionsDisabled)
            }
        }
    }

    private var summary: some View {
        HStack(alignment: .center, spacing: PlainpostTokens.Spacing.m) {
            IconTile(symbol: overview.symbol, tint: tint)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(overview.title)
                    .font(PlainpostTokens.Typography.body.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("sync-node.settings.status")
                ForEach(overview.detail, id: \.self) { line in
                    Text(line)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if overview.showsProgress {
                ProgressView().controlSize(.small)
            }
        }
        .padding(.vertical, PlainpostTokens.Spacing.xxs)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("sync-node.overview")
    }

    private func actionButton(_ action: SyncNodeOverview.Action, role: FormButtonRole) -> some View {
        FormButton(action.title, role: role, identifier: action.accessibilityIdentifier) { perform(action) }
    }

    private var tint: Color {
        switch overview.tint {
        case .positive: PlainpostTokens.Palette.statusSuccess
        case .attention: PlainpostTokens.Palette.statusWarning
        case .failure: PlainpostTokens.Palette.statusError
        case .neutral: PlainpostTokens.Palette.secondaryText
        }
    }
}

extension View {
    /// On the Mac page a section is a plain view in a stack; give it an accessibility
    /// container so the page's groups can be found.
    @ViewBuilder
    func syncNodeSettingsGroup(_ identifier: String) -> some View {
        #if os(macOS)
        frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier(identifier)
        #else
        self
        #endif
    }
}
