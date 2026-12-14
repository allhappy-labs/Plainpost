import Combine
internal import MarkdownView
import SwiftUI

public struct ParleyUserBubble: View {
    let text: String
    public init(text: String) { self.text = text }

    public var body: some View {
        HStack {
            Spacer(minLength: 56)
            Text(text)
                .textSelection(.enabled)
                .padding(.horizontal, 14)
                .padding(.vertical, 9)
                .background(ParleyStyle.slateFill, in: .rect(cornerRadius: ParleyStyle.bubbleRadius, style: .continuous))
        }
        .accessibilityElement(children: .combine)
        .accessibilityLabel(Text(text))
    }
}

/// While a turn runs and no reply text is coming in yet: a quiet, shimmering "Thinking…" where
/// the reply will be.
public struct ParleyThinkingRow: View {
    let label: String
    public init(label: String = "Thinking…") { self.label = label }

    public var body: some View {
        Text(label)
            .parleyShimmer(true)
            .foregroundStyle(ParleyStyle.quietText)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("parley.thinking")
    }
}

/// The assistant's reply: unbubbled markdown, with a caret while it streams.
///
/// A chat redraws on every chunk, so a reply has to cost nothing unless it is the one being
/// written. A finished reply is a plain value compared by its text: SwiftUI skips it while
/// the text is the same. Only the streaming reply owns a `StreamingMarkdownSource`, which
/// reparses what changed at a throttled rate instead of the whole reply on every chunk.
public struct ParleyAssistantText: View {
    let text: String
    let isStreaming: Bool

    public init(text: String, isStreaming: Bool) {
        self.text = text; self.isStreaming = isStreaming
    }

    static let caret = " ▍"
    static func streamed(_ text: String) -> String { text + caret }

    public var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if isStreaming {
                ParleyStreamingText(text: text)
            } else {
                ParleyFinishedText(text: text).equatable()
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

extension View {
    /// Markdown whose remote images are never fetched. Replies quote mail, and mail can ask
    /// for a tracking image: remote images show their alt text instead.
    fileprivate func parleyReplyStyle() -> some View {
        markdownElementRenderer(.image(ParleyBlockedImageRenderer(), urlScheme: "https"))
            .markdownElementRenderer(.image(ParleyBlockedImageRenderer(), urlScheme: "http"))
            .lineSpacing(ParleyStyle.replyLineSpacing)
    }
}

/// Links whose URL has this scheme read as citations: their text, a number, in a small grey
/// disc in the line. Tapping one opens its URL with the environment's `openURL`. Set with
/// `parleyCitationLinks(scheme:)`; nil (the default) leaves every link a plain link.
struct ParleyCitationSchemeKey: EnvironmentKey {
    static let defaultValue: String? = nil
}

extension EnvironmentValues {
    var parleyCitationScheme: String? {
        get { self[ParleyCitationSchemeKey.self] }
        set { self[ParleyCitationSchemeKey.self] = newValue }
    }
}

public extension View {
    /// Shows a reply's links with this URL scheme as numbered citation discs inside the text,
    /// e.g. `[3](source:abc)` as a grey "3". Other links stay links.
    func parleyCitationLinks(scheme: String) -> some View {
        environment(\.parleyCitationScheme, scheme)
    }
}

/// The reply's markdown, drawn by the renderer its links need. With citation links it is
/// text-based (`MarkdownText`), the one renderer that puts a view inside a line: each citation
/// sits after its sentence. Otherwise it is `MarkdownView`.
struct ParleyMarkdown: View {
    enum Content {
        case text(String)
        case parsed(MarkdownParseResult)
    }

    let content: Content
    @Environment(\.parleyCitationScheme) private var citationScheme
    @Environment(\.openURL) private var openURL

    var body: some View {
        if let citationScheme {
            Group {
                switch content {
                case let .text(text): MarkdownText(text)
                case let .parsed(result): MarkdownText(result)
                }
            }
            .markdownElementRenderer(.link(ParleyCitationRenderer(open: { openURL($0) }), urlScheme: citationScheme))
            .parleyReplyStyle()
        } else {
            Group {
                switch content {
                case let .text(text): MarkdownView(text)
                case let .parsed(result): MarkdownView(result)
                }
            }
            .textSelection(.enabled)
            .parleyReplyStyle()
        }
    }
}

/// A citation in a reply: its number in a small grey disc that opens its URL. The disc is
/// hosted apart from the chat's views, so it carries what it needs (how to open) with it.
struct ParleyCitationRenderer: MarkdownLinkRenderer {
    let open: @MainActor (URL) -> Void

    func makeBody(configuration: Configuration) -> some View {
        ParleyCitationDisc(url: configuration.url, label: configuration.label, open: open)
    }
}

struct ParleyCitationDisc: View {
    let url: URL
    let label: AnyView
    let open: @MainActor (URL) -> Void

    static let height: CGFloat = 18

    var body: some View {
        Button { open(url) } label: {
            label
                .font(.system(size: 11, weight: .medium).monospacedDigit())
                .foregroundStyle(.secondary)
                .lineLimit(1)
                .fixedSize()
                .padding(.horizontal, 5)
                .frame(minWidth: Self.height, minHeight: Self.height)
                .background(ParleyStyle.quietFill, in: Capsule())
                .padding(.leading, 3)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(Text("Source"))
        .accessibilityHint(Text("Opens the message"))
    }
}

/// A finished reply, rendered once for its text.
struct ParleyFinishedText: View, Equatable {
    let text: String

    var body: some View {
        ParleyMarkdown(content: .text(text))
    }
}

/// The reply being written. Its source is made once, when the row first shows, and lives as
/// long as the row streams.
struct ParleyStreamingText: View {
    let text: String
    @StateObject private var stream: ParleyStream

    init(text: String) {
        self.text = text
        // The wrapped value is made lazily, once per row: later inits of this view make nothing.
        _stream = StateObject(wrappedValue: ParleyStream(ParleyAssistantText.streamed(text)))
    }

    var body: some View {
        StreamingMarkdownReader(stream.source) { ParleyMarkdown(content: .parsed($0)) }
            .onChange(of: text) { _, newText in stream.source.text = ParleyAssistantText.streamed(newText) }
    }
}

/// Holds a streaming reply's source for the life of its row, and ends the stream with it:
/// when the reply finishes, or the row goes away.
@MainActor
final class ParleyStream: ObservableObject {
    let source: StreamingMarkdownSource
    init(_ text: String) { source = ParleyStreamingSources.make(text) }
    deinit { source.finishStreaming() }
}

/// Makes the streaming sources and counts them, so a test can tell that finished replies and
/// later chunks make none.
@MainActor
enum ParleyStreamingSources {
    private(set) static var made = 0

    static func make(_ text: String) -> StreamingMarkdownSource {
        made += 1
        return StreamingMarkdownSource(text)
    }
}

public struct ParleyScopeDivider: View {
    let title: String
    public init(title: String) { self.title = title }

    public var body: some View {
        HStack(spacing: 8) {
            VStack { Divider() }
            Text(title).font(.caption).foregroundStyle(ParleyStyle.quietText)
            VStack { Divider() }
        }
        .accessibilityElement(children: .combine)
    }
}


/// Stands in for a remote image in a reply: its alt text, never the image.
struct ParleyBlockedImageRenderer: MarkdownImageRenderer {
    func makeBody(configuration: Configuration) -> some View {
        ParleyBlockedImage(alternativeText: configuration.alternativeText)
    }
}

struct ParleyBlockedImage: View {
    let alternativeText: String?

    var label: String {
        guard let text = alternativeText?.trimmingCharacters(in: .whitespacesAndNewlines), !text.isEmpty else { return "Image" }
        return text
    }

    var body: some View {
        Label(label, systemImage: "photo")
            .font(.callout)
            .foregroundStyle(ParleyStyle.quietText)
            .accessibilityLabel(Text("Image not loaded: \(label)"))
    }
}
