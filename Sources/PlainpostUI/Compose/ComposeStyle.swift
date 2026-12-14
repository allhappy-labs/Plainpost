import SwiftUI
#if os(macOS)
import AppKit
#else
import UIKit
#endif

extension EnvironmentValues {
    /// Where compose's text starts, from its surface's leading edge, when a host lines it up with
    /// something of its own: the Mac reader's card stack puts the reply's header, fields, body and
    /// footer on its messages' text column. Nil keeps compose's own margins.
    @Entry var composeTextLeading: CGFloat? = nil
    /// A recipient field's suggestions float over the form instead of pushing it down: a compose
    /// window, whose height is fixed. The inline reply grows instead.
    @Entry var composeFloatsSuggestions = false
}
