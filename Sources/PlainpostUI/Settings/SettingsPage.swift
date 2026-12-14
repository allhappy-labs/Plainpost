import SwiftUI

extension View {
    /// A page in the Mac settings detail's `NavigationStack`, its root or pushed: the stack
    /// painted the title bar's grey behind its own (centred, capped) width, a strip over the
    /// page. Hidden, the column's top stays clean, as System Settings' does.
    func settingsPageChrome() -> some View {
        #if os(macOS)
        toolbarBackgroundVisibility(.hidden, for: .windowToolbar)
        #else
        self
        #endif
    }
}

/// One settings page, a kit form (`PlainpostForm`). Mac: the page heading (the section's icon
/// tile and title) over the groups in the settings column. iPhone: the inset-grouped form whose
/// only title is the navigation title.
struct SettingsPage<Content: View>: View {
    let section: PlainpostSettingsSection
    @ViewBuilder var content: Content

    init(_ section: PlainpostSettingsSection, @ViewBuilder content: () -> Content) {
        self.section = section
        self.content = content()
    }

    var body: some View {
        PlainpostForm(layout: .page) {
            #if os(macOS)
            SettingsHeaderSection(
                title: section.title, detail: "", systemImage: section.systemImage, tint: section.settingsTint
            )
            #endif
            content
        }
    }
}

/// A page pushed from a settings page: Security Activity, a trusted device, Folders, a rule.
/// Mac: the settings detail is a `NavigationStack` beside the sidebar, not a split view, so
/// the system back button had no place of its own. It sat in a toolbar row, alone or over the
/// sidebar, and the page showed no title (2026-10-16). The page hides it and draws its own
/// heading (`SettingsSubpageHeading`) where `SettingsPage` draws its header. iPhone: the
/// navigation bar.
struct SettingsSubpage<Content: View>: View {
    let title: String
    @ViewBuilder var content: Content
    @Environment(\.dismiss) private var dismiss

    init(_ title: String, @ViewBuilder content: () -> Content) {
        self.title = title
        self.content = content()
    }

    var body: some View {
        PlainpostForm(layout: .page) {
            #if os(macOS)
            SettingsFormHeading { SettingsSubpageHeading(title: title) { dismiss() } }
            #endif
            content
        }
        .navigationTitle(title)
        #if os(macOS)
        .navigationBarBackButtonHidden(true)
        .settingsPageChrome()
        #endif
    }
}

#if os(macOS)
/// The Mac page's heading in a settings form: a row-less first group whose footer holds it, so
/// it draws no card and scrolls with the page. Primary text, announced as a heading.
struct SettingsFormHeading<Content: View>: View {
    @ViewBuilder var content: Content

    var body: some View {
        Section {
        } footer: {
            content
                .frame(maxWidth: .infinity, alignment: .leading)
                // Footers default to secondary text; the page title stays primary.
                .foregroundStyle(.primary)
                .accessibilityAddTraits(.isHeader)
        }
    }
}

/// The Mac's page header: the section's (or account's) icon tile and title. Settings pages and
/// account pages share it.
struct SettingsHeaderSection: View {
    let title: String
    let detail: String
    let systemImage: String
    let tint: Color

    var body: some View {
        SettingsFormHeading {
            SettingsPageHeader(title: title, detail: detail, systemImage: systemImage, tint: tint)
        }
    }
}

/// A pushed page's heading, laid out as a page's (`SystemSettingsHeroLayout`): the back arrow
/// where the page's icon tile sits, in a tile of the same size, then the title in the page
/// title type. ⌘[ goes back.
struct SettingsSubpageHeading: View {
    let title: String
    let back: () -> Void

    var body: some View {
        SystemSettingsHeroLayout {
            // form-kit-lint: allow (the page's back control, not a form row)
            Button(action: back) {
                PlainpostIconGlyph(systemImage: "arrow.left", size: IconTileSize.large.side)
            }
            .buttonStyle(.plainpostIcon(.tile))
            .keyboardShortcut("[", modifiers: .command)
            .help("Back")
            .accessibilityLabel("Back")
            .accessibilityIdentifier("settings-subpage.back")

            Text(title)
                .modifier(SystemSettingsHeroTitle())
                .lineLimit(1)
                .truncationMode(.middle)
                .accessibilityAddTraits(.isHeader)
        }
    }
}

#endif

/// How the Mac's grouped settings form spaces a group: its header 6 pt over its card, 24 pt
/// between one card and the next group's header. Applied as adjustments to the grouped form's
/// own header padding (10 pt over the card, 36 pt after the card before).
enum SettingsGroupSpacing {
    static let headerToCard: CGFloat = 6
    static let betweenGroups: CGFloat = 24
    static let formHeaderToCard: CGFloat = 10
    static let formBetweenGroups: CGFloat = 36
    static var headerBottomAdjustment: CGFloat { headerToCard - formHeaderToCard }
    static var headerTopAdjustment: CGFloat { betweenGroups - formBetweenGroups }
}

/// The app's switch outside a form (the contact column's; a form's is `FormToggle`): on is the
/// one filled accent (`accentFill`), as every filled control is; on the Mac the off track has a
/// hairline edge (`switchOffStroke`), where the system's sinks into the canvas.
struct PlainpostSwitchToggleStyle: ToggleStyle {
    func makeBody(configuration: Configuration) -> some View {
        // form-kit-lint: allow (the switch style itself, for switches outside forms)
        Toggle(configuration)
            .toggleStyle(.switch)
            .tint(PlainpostTokens.Palette.accentFill)
            #if os(macOS)
            .modifier(SwitchOffTrackEdge(isOn: configuration.isOn))
            #endif
    }
}

#if os(macOS)

/// The off track's edge, on the switch alone (a labelled toggle's label is left of it).
struct SwitchOffTrackEdge: ViewModifier {
    let isOn: Bool
    @Environment(\.controlSize) private var controlSize

    /// The system switch's track, by control size.
    private var trackSize: CGSize {
        switch controlSize {
        case .mini: CGSize(width: 26, height: 15)
        case .small: CGSize(width: 32, height: 18)
        default: CGSize(width: 38, height: 22)
        }
    }

    func body(content: Content) -> some View {
        content.overlay(alignment: .trailing) {
            if !isOn {
                Capsule()
                    .fill(PlainpostTokens.Palette.switchOffTrackShade)
                    .overlay { Capsule().strokeBorder(PlainpostTokens.Palette.switchOffStroke, lineWidth: 1) }
                    .frame(width: trackSize.width, height: trackSize.height)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
        }
    }
}
#endif
