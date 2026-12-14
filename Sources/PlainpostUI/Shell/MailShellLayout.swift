import CoreGraphics
import SwiftUI

/// How the Mac window's sidebar column is laid out: the rail alone, or the rail with the
/// folder drawer pinned beside it.
struct MailShellLayout: Equatable {
    /// The drawer shows inside the sidebar column.
    var showsPinnedDrawer: Bool
    /// The sidebar column's fixed width: the rail's, or the rail's and the drawer's.
    var sidebarWidth: CGFloat

    /// Where the drawer's pin is kept: pinned puts it in the sidebar column. Unpinned is the
    /// default: like Superhuman, the list starts beside the rail and ☰ opens the folders. The
    /// key is new because the old one defaulted to pinned, and that value stuck.
    static let drawerPinnedKey = "Plainpost.drawer.pinned.v2"

    /// The pinned drawer shows only when the mail list keeps `minimumListWidth` beside it and
    /// any right panel; otherwise it floats for this layout, and the pin setting stays as it is.
    static func resolve(windowWidth: CGFloat, drawerPinned: Bool, rightPanelWidth: CGFloat?) -> MailShellLayout {
        let shell = PlainpostTokens.Shell.self
        let pinned = drawerPinned && pinnedDrawerFits(windowWidth: windowWidth, rightPanelWidth: rightPanelWidth)
        return MailShellLayout(
            showsPinnedDrawer: pinned,
            sidebarWidth: shell.railWidth + (pinned ? shell.drawerWidth : 0)
        )
    }

    /// Whether a pinned drawer leaves the list `minimumListWidth` beside it and any right panel.
    static func pinnedDrawerFits(windowWidth: CGFloat, rightPanelWidth: CGFloat?) -> Bool {
        let shell = PlainpostTokens.Shell.self
        let listWidth = windowWidth - shell.railWidth - shell.drawerWidth - (rightPanelWidth ?? 0)
        return listWidth >= shell.minimumListWidth
    }

    /// What ⌘⌥S does.
    enum DrawerToggleAction: Equatable {
        /// Pin or unpin the drawer, so pressing it twice comes back to the start.
        case togglePin
        /// Show or hide the floating drawer, when the window is too narrow for a pinned one.
        case toggleOverlay
    }

    /// ⌘⌥S pins or unpins the drawer wherever a pinned drawer fits; in a window too narrow for
    /// one it shows or hides the floating drawer instead.
    static func drawerToggleAction(windowWidth: CGFloat, drawerPinned: Bool, rightPanelWidth: CGFloat?) -> DrawerToggleAction {
        pinnedDrawerFits(windowWidth: windowWidth, rightPanelWidth: rightPanelWidth) ? .togglePin : .toggleOverlay
    }
}

/// What the key mailbox window shows, for the View and Navigate menus' Show/Hide titles.
public struct MailShellMenuState: Equatable, Sendable {
    /// The folder drawer shows, pinned or floating.
    public var foldersShown: Bool
    public var rightPanelOpen: Bool

    public init(foldersShown: Bool, rightPanelOpen: Bool) {
        self.foldersShown = foldersShown
        self.rightPanelOpen = rightPanelOpen
    }

    /// "Hide Folders" while the key window shows them; "Show Folders" otherwise, and when no
    /// mailbox window is key.
    public static func foldersTitle(_ state: Self?) -> String {
        state?.foldersShown == true ? "Hide Folders" : "Show Folders"
    }

    public static func rightPanelTitle(_ state: Self?) -> String {
        state?.rightPanelOpen == true ? "Hide Right Panel" : "Show Right Panel"
    }
}

public extension FocusedValues {
    /// Published by the key mailbox window.
    @Entry var mailShellMenuState: MailShellMenuState?
}
