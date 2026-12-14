import SwiftUI
#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

/// The system clipboard, where Copy puts a reply's text.
@MainActor
public enum ParleyPasteboard {
    public static func copy(_ text: String) {
        #if canImport(UIKit)
        UIPasteboard.general.string = text
        #elseif canImport(AppKit)
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
        #endif
    }
}

/// Copy, under the last reply: copies the reply's text and says Copied for two seconds,
/// to VoiceOver too.
public struct ParleyCopyButton: View {
    let text: String
    let copy: @MainActor (String) -> Void
    @State private var copied = false

    public init(text: String, copy: @escaping @MainActor (String) -> Void) {
        self.text = text; self.copy = copy
    }

    func performCopy() { copy(text) }

    public var body: some View {
        Button {
            performCopy()
            copied = true
            AccessibilityNotification.Announcement("Copied").post()
            Task { @MainActor in
                try? await Task.sleep(for: .seconds(2))
                copied = false
            }
        } label: {
            Label(copied ? "Copied" : "Copy", systemImage: copied ? "checkmark" : "doc.on.doc")
                .font(.caption)
                .foregroundStyle(ParleyStyle.quietText)
                .frame(minHeight: ParleyChipStyle.height)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("parley.copy")
    }
}
