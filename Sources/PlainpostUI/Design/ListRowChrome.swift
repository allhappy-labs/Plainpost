import SwiftUI

extension PlainpostTokens.RowSelection {
    /// The mail list's selected row (and a row in the bulk selection): neutral, white 12% dark
    /// (about #373739 on the canvas), black 6% light, under the 3 pt accent bar, so the list
    /// stays grey and the bar carries the accent. White 8% was about 1.1:1 on the dark list
    /// (r8 panel).
    public static let listSelected = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.12)
    /// The mail list's row under the pointer: the same grey, under half as strong, no bar.
    public static let listHover = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.03, darkAlpha: 0.05)
}

/// A full-width list row's fill and bar (the mail list's rows: the inbox, the special lists,
/// search results). Pure, so one test covers both apps.
public struct ListRowChromeLook: Equatable {
    public let fill: Color?
    public let showsBar: Bool

    /// Selected: the neutral selected fill and the accent bar. In the bulk selection: the
    /// fill without the bar (the bar stays on the focused row). Hovered: the quieter grey.
    public static func look(selected: Bool, inSelection: Bool = false, hovered: Bool = false) -> ListRowChromeLook {
        let fill: Color? = if selected || inSelection {
            PlainpostTokens.RowSelection.listSelected
        } else if hovered {
            PlainpostTokens.RowSelection.listHover
        } else {
            nil
        }
        return .init(fill: fill, showsBar: selected)
    }
}

/// The Mac list row's chrome: its fill (`ListRowChromeLook`) edge to edge and the 3 pt accent
/// bar at its leading edge. The pointer's hover goes to `hovered`, since the rows' own actions
/// follow it too; `hoverOverride` stands in for the pointer in previews and captures.
private struct ListRowChrome: ViewModifier {
    let selected: Bool
    let inSelection: Bool
    let hoverOverride: Bool?
    let suppressesHover: Bool
    let hovered: Binding<Bool>?
    @State private var isHovered = false

    func body(content: Content) -> some View {
        let hovering = !suppressesHover && (hoverOverride ?? isHovered)
        let look = ListRowChromeLook.look(selected: selected, inSelection: inSelection, hovered: hovering)
        content
            .background {
                if let fill = look.fill { fill }
            }
            .overlay(alignment: .leading) {
                if look.showsBar {
                    PlainpostTokens.Palette.selectionBar
                        .frame(width: PlainpostTokens.Shell.selectionBarWidth)
                }
            }
            .onHover { inside in
                isHovered = inside
                hovered?.wrappedValue = inside
            }
    }
}

extension View {
    /// A full-width list row's fill and accent bar (`ListRowChromeLook`), following the pointer.
    /// `hovered` hands the pointer's hover to the row (its actions show under it);
    /// `hoverOverride` replaces the pointer (previews); `suppressesHover` keeps it off (a palette
    /// over the list, a row without actions).
    func listRowChrome(
        selected: Bool, inSelection: Bool = false, hovered: Binding<Bool>? = nil, hoverOverride: Bool? = nil,
        suppressesHover: Bool = false
    ) -> some View {
        modifier(ListRowChrome(
            selected: selected, inSelection: inSelection, hoverOverride: hoverOverride,
            suppressesHover: suppressesHover, hovered: hovered))
    }
}
