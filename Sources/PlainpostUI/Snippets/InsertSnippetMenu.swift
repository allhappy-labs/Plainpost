import PlainpostCore
import SwiftUI

/// Insert Snippet: the library's snippets, most recently used first (spec D8). Picking one
/// applies it to the open draft. With no snippets, the menu says how to make one and what
/// variables do.
public struct InsertSnippetMenu: View {
    let composer: ComposerViewModel
    @ObservedObject var templates: SnippetsViewModel
    /// The iPhone keyboard bar shows it as Snippets.
    var title = "Insert Snippet"
    var systemImage = "doc.text"

    public init(composer: ComposerViewModel, templates: SnippetsViewModel) {
        self.composer = composer
        self.templates = templates
    }

    init(composer: ComposerViewModel, templates: SnippetsViewModel, title: String, systemImage: String) {
        self.composer = composer
        self.templates = templates
        self.title = title
        self.systemImage = systemImage
    }

    public var body: some View {
        Menu {
            let listed = templates.recentFirst
            if listed.isEmpty {
                Text(SnippetsViewModel.insertEmptyText)
            } else {
                ForEach(listed) { template in
                    Button(template.name) { composer.applyTemplate(template) }
                        .accessibilityIdentifier("compose.insert-snippet.\(template.id)")
                }
            }
        } label: {
            Label(title, systemImage: systemImage)
        }
        .accessibilityIdentifier("compose.insert-snippet")
        .disabled(composer.isWorking || composer.isSendScheduled)
    }
}
