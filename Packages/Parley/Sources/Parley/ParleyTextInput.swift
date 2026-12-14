import SwiftUI

#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

/// The platform text view behind the focused field, for the two things SwiftUI's `TextField`
/// has no API for: committing text the keyboard is still composing, and emptying a text view
/// that kept its text after its binding was emptied.
@MainActor
enum ParleyTextInput {
    /// Commits marked text (an input method's unfinished composition) in the focused field.
    static func commitMarkedText() {
        #if canImport(UIKit)
        guard let input = UIResponder.parleyFirstResponder as? any UITextInput, input.markedTextRange != nil else { return }
        input.unmarkText()
        #elseif canImport(AppKit)
        guard let view = NSApp?.keyWindow?.firstResponder as? NSTextView, view.hasMarkedText() else { return }
        view.unmarkText()
        #endif
    }

    /// Empties the focused text view if it still shows exactly the text that was just sent.
    /// The binding is already empty by now; this covers a text view that didn't follow it.
    static func clearFocusedField(showing sent: String) {
        #if canImport(UIKit)
        guard !sent.isEmpty, let view = UIResponder.parleyFirstResponder as? UITextView,
              view.text.trimmingCharacters(in: .whitespacesAndNewlines) == sent else { return }
        view.text = ""
        view.delegate?.textViewDidChange?(view)
        #endif
    }
}

#if canImport(UIKit)
extension UIResponder {
    private static weak var parleyFound: UIResponder?

    /// The first responder: an action sent to nil goes to it.
    static var parleyFirstResponder: UIResponder? {
        parleyFound = nil
        UIApplication.shared.sendAction(#selector(parleyReportFirstResponder(_:)), to: nil, from: nil, for: nil)
        return parleyFound
    }

    @objc private func parleyReportFirstResponder(_ sender: Any?) { UIResponder.parleyFound = self }
}
#endif
