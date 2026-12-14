import os
import SwiftUI
import WebKit

#if os(macOS)
import AppKit

final class ReaderHTMLWebView: WKWebView {
    override func scrollWheel(with event: NSEvent) {
        guard let readerScrollView = Self.readerScrollView(containing: self) else {
            super.scrollWheel(with: event)
            return
        }
        readerScrollView.scrollWheel(with: event)
    }

    static func readerScrollView(containing view: NSView) -> NSScrollView? {
        var ancestor = view.superview
        while let current = ancestor {
            if let scrollView = current as? NSScrollView {
                return scrollView
            }
            ancestor = current.superview
        }
        return nil
    }
}

struct HTMLMessageView: NSViewRepresentable {
    let html: String
    let allowsRemoteContent: Bool
    /// Folds the quoted history under a reply behind a "Show quoted text" button. Read once, when the view is made.
    let foldsQuotedHistory: Bool
    let onExternalURL: (@MainActor (URL) -> Void)?
    @Binding var contentHeight: CGFloat
    @Environment(\.colorScheme) private var colorScheme

    init(
        html: String,
        allowsRemoteContent: Bool,
        foldsQuotedHistory: Bool = false,
        onExternalURL: (@MainActor (URL) -> Void)? = nil,
        contentHeight: Binding<CGFloat>
    ) {
        self.html = html
        self.allowsRemoteContent = allowsRemoteContent
        self.foldsQuotedHistory = foldsQuotedHistory
        self.onExternalURL = onExternalURL
        _contentHeight = contentHeight
    }

    func makeCoordinator() -> Coordinator {
        Coordinator(contentHeight: $contentHeight, onExternalURL: onExternalURL)
    }

    func makeNSView(context: Context) -> WKWebView {
        let webView = Self.makeWebView(coordinator: context.coordinator, foldsQuotedHistory: foldsQuotedHistory)
        webView.underPageBackgroundColor = HTMLMessageDocument.underPageBackgroundColor(for: colorScheme)
        return webView
    }

    static func dismantleNSView(_ webView: WKWebView, coordinator: Coordinator) {
        coordinator.dismantle(webView)
    }

    func updateNSView(_ webView: WKWebView, context: Context) {
        webView.underPageBackgroundColor = HTMLMessageDocument.underPageBackgroundColor(for: colorScheme)
        context.coordinator.load(
            html: html,
            allowsRemoteContent: allowsRemoteContent,
            colorScheme: colorScheme,
            in: webView
        )
    }
}
#elseif os(iOS)
import UIKit

struct HTMLMessageView: UIViewRepresentable {
    let html: String
    let allowsRemoteContent: Bool
    /// Folds the quoted history under a reply behind a "Show quoted text" button. Read once, when the view is made.
    let foldsQuotedHistory: Bool
    let onExternalURL: (@MainActor (URL) -> Void)?
    @Binding var contentHeight: CGFloat
    @Environment(\.colorScheme) private var colorScheme

    init(
        html: String,
        allowsRemoteContent: Bool,
        foldsQuotedHistory: Bool = false,
        onExternalURL: (@MainActor (URL) -> Void)? = nil,
        contentHeight: Binding<CGFloat>
    ) {
        self.html = html
        self.allowsRemoteContent = allowsRemoteContent
        self.foldsQuotedHistory = foldsQuotedHistory
        self.onExternalURL = onExternalURL
        _contentHeight = contentHeight
    }

    func makeCoordinator() -> Coordinator {
        Coordinator(contentHeight: $contentHeight, onExternalURL: onExternalURL)
    }

    func makeUIView(context: Context) -> WKWebView {
        Self.makeWebView(coordinator: context.coordinator, foldsQuotedHistory: foldsQuotedHistory)
    }

    static func dismantleUIView(_ webView: WKWebView, coordinator: Coordinator) {
        coordinator.dismantle(webView)
    }

    func updateUIView(_ webView: WKWebView, context: Context) {
        context.coordinator.load(
            html: html,
            allowsRemoteContent: allowsRemoteContent,
            colorScheme: colorScheme,
            in: webView
        )
    }
}
#endif

extension HTMLMessageView {
    // Keep every reader in one ephemeral WebKit session. The store remains
    // private, while avoiding a separate networking session for every message.
    static let sharedWebsiteDataStore = WKWebsiteDataStore.nonPersistent()

    final class Coordinator: NSObject, WKNavigationDelegate, WKScriptMessageHandler {
        private var contentHeight: Binding<CGFloat>
        private var hasMeasured = false
        private let onExternalURL: (@MainActor (URL) -> Void)?
        private var loadedHTML: String?
        private var loadedRemoteContentPolicy: Bool?
        private var loadedColorScheme: ColorScheme?
        private var documentGeneration = 0
        private let prepareDocument: @MainActor (String, Bool, ColorScheme) -> Task<String, Never>
        private(set) var preparationTask: Task<Void, Never>?
        private var pendingRequest: PreparationRequest?
        private var isDismantled = false

        private struct PreparationRequest {
            let html: String
            let allowsRemoteContent: Bool
            let colorScheme: ColorScheme
            let generation: Int
            weak var webView: WKWebView?
        }

        init(
            contentHeight: Binding<CGFloat>,
            onExternalURL: (@MainActor (URL) -> Void)? = nil,
            prepareDocument: @escaping @MainActor (String, Bool, ColorScheme) -> Task<String, Never> = Coordinator.prepare
        ) {
            self.contentHeight = contentHeight
            self.onExternalURL = onExternalURL
            self.prepareDocument = prepareDocument
        }

        func load(
            html: String,
            allowsRemoteContent: Bool,
            colorScheme: ColorScheme = .light,
            in webView: WKWebView
        ) {
            guard !isDismantled else { return }
            guard loadedHTML != html || loadedRemoteContentPolicy != allowsRemoteContent || loadedColorScheme != colorScheme else {
                return
            }
            loadedHTML = html
            loadedRemoteContentPolicy = allowsRemoteContent
            loadedColorScheme = colorScheme
            documentGeneration &+= 1
            webView.stopLoading()
            let request = PreparationRequest(
                html: html, allowsRemoteContent: allowsRemoteContent,
                colorScheme: colorScheme, generation: documentGeneration, webView: webView
            )
            if preparationTask != nil {
                // Replacing this single slot immediately releases superseded input.
                pendingRequest = request
            } else {
                start(request)
            }
        }

        private func start(_ request: PreparationRequest) {
            notificationOpenLogger.notice("reader_body_preparing")
            let generation = request.generation
            let webView = request.webView
            let documentTask = prepareDocument(request.html, request.allowsRemoteContent, request.colorScheme)
            preparationTask = Task { @MainActor [weak self, weak webView] in
                let document = await documentTask.value
                // Do not retain the coordinator or WebKit view across preparation.
                guard let self else { return }
                self.preparationTask = nil
                guard !self.isDismantled else { return }
                if let pending = self.pendingRequest {
                    self.pendingRequest = nil
                    self.start(pending)
                    return
                }
                guard self.documentGeneration == generation, let webView else { return }
                let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "reader")
                signposter.emitEvent("HTMLDocumentSubmitted")
                notificationOpenLogger.notice("reader_body_submitted bytes=\(document.utf8.count, privacy: .public)")
                webView.loadHTMLString(document, baseURL: nil)
            }
        }

        func dismantle(_ webView: WKWebView) {
            isDismantled = true
            documentGeneration &+= 1
            pendingRequest = nil
            loadedHTML = nil
            loadedRemoteContentPolicy = nil
            loadedColorScheme = nil
            // Synchronous regex already admitted off-thread may finish. Its weak
            // completion cannot publish or start pending work after dismantle.
            preparationTask = nil
            webView.stopLoading()
            webView.navigationDelegate = nil
            webView.configuration.userContentController.removeScriptMessageHandler(forName: "mailHeight")
        }

        /// iOS ends the web content process of a suspended app, which leaves the reader empty
        /// at its old height: load the message again.
        func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
            guard !isDismantled, let html = loadedHTML, let allowsRemoteContent = loadedRemoteContentPolicy else {
                return
            }
            notificationOpenLogger.notice("reader_process_ended_reloading")
            let colorScheme = loadedColorScheme ?? .light
            loadedHTML = nil
            load(html: html, allowsRemoteContent: allowsRemoteContent, colorScheme: colorScheme, in: webView)
        }

        private static func prepare(
            html: String, allowsRemoteContent: Bool, colorScheme: ColorScheme
        ) -> Task<String, Never> {
            Task.detached(priority: .userInitiated) {
                let signposter = OSSignposter(subsystem: "com.plainpost.performance", category: "reader")
                let interval = signposter.beginInterval("HTMLPreparation", id: signposter.makeSignpostID())
                defer { signposter.endInterval("HTMLPreparation", interval) }
                return HTMLMessageDocument.document(
                    html: html,
                    allowsRemoteContent: allowsRemoteContent,
                    colorScheme: colorScheme
                )
            }
        }

        func userContentController(
            _ userContentController: WKUserContentController,
            didReceive message: WKScriptMessage
        ) {
            guard !isDismantled, message.name == "mailHeight", let number = message.body as? NSNumber else {
                return
            }
            // 0: the page shows nothing (heightObserverScript), and the reader says so instead.
            let reported = CGFloat(truncating: number)
            let height = reported <= 0 ? 0 : min(max(reported, 44), 100_000)
            if !hasMeasured {
                hasMeasured = true
                notificationOpenLogger.error("reader_body_measured height=\(Int(height), privacy: .public)")
            }
            if abs(contentHeight.wrappedValue - height) > 1 {
                contentHeight.wrappedValue = height
            }
        }

        func webView(
            _ webView: WKWebView,
            decidePolicyFor navigationAction: WKNavigationAction,
            decisionHandler: @escaping @MainActor @Sendable (WKNavigationActionPolicy) -> Void
        ) {
            guard navigationAction.navigationType == .linkActivated,
                  let url = navigationAction.request.url else {
                decisionHandler(.allow)
                return
            }
            if onExternalURL != nil {
                decisionHandler(.cancel)
                Task { @MainActor [weak self] in
                    self?.onExternalURL?(url)
                }
                return
            }
#if os(macOS)
            NSWorkspace.shared.open(url)
#elseif os(iOS)
            UIApplication.shared.open(url)
#endif
            decisionHandler(.cancel)
        }

        @MainActor
        func externalLinkPolicy(for url: URL) -> WKNavigationActionPolicy {
            onExternalURL?(url)
            return .cancel
        }
    }

    static func makeWebView(coordinator: Coordinator, foldsQuotedHistory: Bool = false) -> WKWebView {
        let webView = HTMLMessageWebViewPool.take()
        if foldsQuotedHistory {
            // After the appearance script, so the fold hides an email already recoloured and
            // fitted; the height observer picks the shorter page up on its own.
            webView.configuration.userContentController.addUserScript(
                WKUserScript(
                    source: HTMLMessageDocument.quotedHistoryScript,
                    injectionTime: .atDocumentEnd,
                    forMainFrameOnly: true
                )
            )
        }
        webView.configuration.userContentController.add(coordinator, name: "mailHeight")
        webView.navigationDelegate = coordinator
        return webView
    }

    /// A reader web view with its scripts, not yet attached to a message.
    static func makeBareWebView() -> WKWebView {
        let contentController = WKUserContentController()
        // First, so the recolouring, the fit and the height all see the email without its
        // blank edges.
        contentController.addUserScript(
            WKUserScript(source: HTMLMessageDocument.blankEdgesScript, injectionTime: .atDocumentEnd, forMainFrameOnly: true)
        )
        // Ahead of the height observer, so it measures the recoloured, fitted email. User
        // scripts run whatever the message's Content-Security-Policy says; the message's
        // own scripts never do.
        contentController.addUserScript(
            WKUserScript(source: MPDarkmodeScript.source, injectionTime: .atDocumentEnd, forMainFrameOnly: true)
        )
        contentController.addUserScript(
            WKUserScript(source: HTMLMessageDocument.appearanceScript, injectionTime: .atDocumentEnd, forMainFrameOnly: true)
        )
        contentController.addUserScript(
            WKUserScript(source: HTMLMessageDocument.brokenImageScript, injectionTime: .atDocumentEnd, forMainFrameOnly: true)
        )
        contentController.addUserScript(
            WKUserScript(
                source: HTMLMessageDocument.heightObserverScript,
                injectionTime: .atDocumentEnd,
                forMainFrameOnly: true
            )
        )
        let configuration = WKWebViewConfiguration()
        configuration.websiteDataStore = sharedWebsiteDataStore
        configuration.userContentController = contentController
        configuration.setURLSchemeHandler(RemoteImageSchemeHandler.shared, forURLScheme: RemoteImageSchemeHandler.scheme)

        let webView: WKWebView
#if os(macOS)
        webView = ReaderHTMLWebView(frame: .zero, configuration: configuration)
#else
        webView = WKWebView(frame: .zero, configuration: configuration)
#endif

#if os(macOS)
        if let scrollView = webView.subviews.compactMap({ $0 as? NSScrollView }).first {
            scrollView.hasHorizontalScroller = false
            scrollView.hasVerticalScroller = false
            scrollView.horizontalScrollElasticity = .none
            scrollView.verticalScrollElasticity = .none
        }
#else
        webView.scrollView.isScrollEnabled = false
        webView.scrollView.bounces = false
        // No white flash before a dark-mode message is recoloured.
        webView.isOpaque = false
        webView.backgroundColor = .clear
        webView.scrollView.backgroundColor = .clear
#endif
        return webView
    }

}

/// Keeps one reader web view built ahead of the next message, once the app asks for it, so
/// opening a message doesn't wait for WebKit to build a view, inject the reader scripts or
/// start its web content process.
@MainActor
public enum HTMLMessageWebViewPool {
    private static var isEnabled = false
    private static var spare: WKWebView?
    private static var isReplenishing = false

    /// Builds the spare and starts WebKit's web content process. Until an app calls this,
    /// every reader builds its own web view.
    public static func prewarm() {
        isEnabled = true
        guard spare == nil else { return }
        let webView = HTMLMessageView.makeBareWebView()
        // iOS can end an idle web content process while the app is suspended: a new spare
        // replaces one whose process ended, and a spare that survived stays warm.
        webView.navigationDelegate = spareWatcher
        webView.loadHTMLString("", baseURL: nil)
        spare = webView
    }

    private static let spareWatcher = SpareProcessWatcher()

    fileprivate static func spareProcessEnded(_ webView: WKWebView) {
        guard webView === spare else { return }
        spare = nil
        prewarm()
    }

    static func take() -> WKWebView {
        guard isEnabled else { return HTMLMessageView.makeBareWebView() }
        let webView = spare ?? HTMLMessageView.makeBareWebView()
        spare = nil
        if webView.navigationDelegate === spareWatcher { webView.navigationDelegate = nil }
        replenish()
        return webView
    }

    /// Builds the next spare once the opening message has had the main thread to itself.
    private static func replenish() {
        guard !isReplenishing else { return }
        isReplenishing = true
        Task { @MainActor in
            try? await Task.sleep(for: .milliseconds(600))
            isReplenishing = false
            prewarm()
        }
    }
}

/// Rebuilds the pool's spare when its web content process ends.
@MainActor
private final class SpareProcessWatcher: NSObject, WKNavigationDelegate {
    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        notificationOpenLogger.notice("reader_spare_process_ended")
        HTMLMessageWebViewPool.spareProcessEnded(webView)
    }
}

enum HTMLMessageDocument {
    /// Hides an image that fails to load, such as a logo whose address is the sender's home
    /// page, rather than leaving WebKit's broken-image glyph in its place. A blocked remote
    /// image has no `src`, so it never fails.
    static let brokenImageScript = """
    (() => {
      const hide = image => image.style.setProperty('display', 'none', 'important');
      document.addEventListener('error', event => {
        if (event.target instanceof HTMLImageElement) hide(event.target);
      }, true);
      document.querySelectorAll('img[src]').forEach(image => {
        if (image.complete && image.naturalWidth === 0 && image.getAttribute('src')) hide(image);
      });
    })();
    """

    /// Hides the blank lines an email opens or closes with: `<br>`s, `&nbsp;` and empty
    /// paragraphs above its first and below its last content, which drew a band of empty card
    /// around a short message. It walks into the first (and last) block that holds content, so a
    /// wrapper's blank lines go too. Space the sender laid out stays: a blank element with its own
    /// height, padding, border or background (a spacer, a coloured band), anything in a row of
    /// several cells, and preformatted text. A message with no content is left as it is.
    static let blankEdgesScript = """
    (() => {
      const body = document.body;
      if (!body) return;
      const invisible = /[\\s\\u00A0\\u00AD\\u034F\\u200B-\\u200D\\u2060\\uFEFF]/g;
      const media = 'img, svg, video, canvas, picture, input, select, textarea, button, iframe, object, embed, hr, table';
      const pixel = image => ['width', 'height'].some(side =>
        parseFloat(image.getAttribute(side)) <= 2 || parseFloat(image.style[side]) <= 2);
      const laidOut = element => {
        if (['height', 'bgcolor', 'background'].some(name => element.hasAttribute(name))) return true;
        if (/(?:^|;)\\s*(?:min-)?height\\s*:/i.test(element.getAttribute('style') || '')) return true;
        const style = getComputedStyle(element);
        return parseFloat(style.paddingTop) > 0 || parseFloat(style.paddingBottom) > 0
          || (style.borderTopStyle !== 'none' && parseFloat(style.borderTopWidth) > 0)
          || (style.borderBottomStyle !== 'none' && parseFloat(style.borderBottomWidth) > 0)
          || style.backgroundImage !== 'none'
          || !/^(?:transparent|rgba\\(0, 0, 0, 0\\))$/.test(style.backgroundColor);
      };
      // What an edge node is: blank (hidden), not drawn at all (passed over), or content.
      const kind = node => {
        if (node.nodeType === 3) return node.data.replace(invisible, '') === '' ? 'blank' : 'content';
        if (node.nodeType !== 1) return 'none';
        if (getComputedStyle(node).display === 'none') return 'none';
        if (node.tagName === 'BR') return 'blank';
        if (node.matches('img') && pixel(node)) return 'blank';
        if (node.textContent.replace(invisible, '') !== '') return 'content';
        for (const element of node.querySelectorAll(media)) {
          if (!(element.matches('img') && pixel(element))) return 'content';
        }
        for (const element of [node, ...node.querySelectorAll('*')]) {
          if (laidOut(element)) return 'content';
        }
        return 'blank';
      };
      const enterable = element => !element.matches('pre, textarea, button, select, a')
        && !getComputedStyle(element).whiteSpace.startsWith('pre')
        && !(element.matches('tr') && element.querySelectorAll(':scope > td, :scope > th').length > 1);
      // The blank nodes from one edge of `container` to its first content, or null when the
      // container holds no content. The content it reaches is marked as the edge, which drops
      // the reader's own paragraph margin there (a sender's margin stays).
      const blanks = (container, first, next, edge) => {
        const found = [];
        for (let node = container[first]; node; node = node[next]) {
          const what = kind(node);
          if (what === 'blank') found.push(node);
          else if (what === 'content') {
            if (node.nodeType === 1) {
              node.setAttribute(edge, '');
              if (enterable(node)) found.push(...(blanks(node, first, next, edge) || []));
            }
            return found;
          }
        }
        return null;
      };
      const leading = blanks(body, 'firstChild', 'nextSibling', 'data-plainpost-first');
      if (!leading) return;
      const trailing = blanks(body, 'lastChild', 'previousSibling', 'data-plainpost-last') || [];
      for (const node of [...leading, ...trailing]) {
        if (node.nodeType === 3) node.remove();
        else node.style.setProperty('display', 'none', 'important');
      }
    })();
    """

    /// Reports the page's height to `mailHeight`, or 0 when the page shows nothing: no text a
    /// person can see (text a sender's stylesheet hides, as a mobile-only `display: none`, doesn't
    /// count) and no image, drawing, control or background bigger than a tracking pixel. A
    /// blocked remote image counts unless it declares itself a pixel; so does one still loading.
    static let heightObserverScript = """
    (() => {
      let lastHeight = -2; // so a blank page's first 0 is reported
      const invisible = /[\\s\\u00AD\\u034F\\u200B-\\u200D\\u2060\\uFEFF]/g;
      const visible = element => !element.checkVisibility
        || element.checkVisibility({ opacityProperty: true, visibilityProperty: true });
      const pixel = element => [element.getAttribute('width'), element.getAttribute('height'),
        element.style.width, element.style.height].some(value => parseFloat(value) <= 2);
      const drawn = element => {
        const box = element.getBoundingClientRect();
        return box.width > 2 && box.height > 2 && visible(element);
      };
      const media = 'img, svg, video, canvas, picture, input, select, textarea, button, iframe, object, embed';
      const showsNothing = body => {
        // A long page is never blank; this keeps the check off newsletters.
        if (body.textContent.length > 20000) return false;
        if ((body.innerText || '').replace(invisible, '') !== '') return false;
        for (const element of body.querySelectorAll(media)) {
          const waiting = element instanceof HTMLImageElement
            && (element.hasAttribute('data-mail-remote-src') || !element.complete);
          if (waiting ? !pixel(element) && visible(element) : drawn(element)) return false;
        }
        for (const element of [body, ...body.querySelectorAll('*')]) {
          if (getComputedStyle(element).backgroundImage !== 'none' && drawn(element)) return false;
        }
        return true;
      };
      let scheduled = false;
      // A page in a view that isn't on screen yet gets no animation frames.
      const defer = callback => document.visibilityState === 'hidden' ? setTimeout(callback, 0) : requestAnimationFrame(callback);
      const contentBottom = body => {
        const content = document.createRange();
        content.selectNodeContents(body);
        const style = getComputedStyle(body);
        const inset = (parseFloat(style.paddingBottom) || 0) + (parseFloat(style.borderBottomWidth) || 0)
          + (parseFloat(style.marginBottom) || 0);
        // A fitted body's transform is "scale(<factor>)".
        const scale = parseFloat(body.style.transform.slice('scale('.length)) || 1;
        return content.getBoundingClientRect().bottom + window.scrollY + inset * scale;
      };
      const reportHeight = () => {
        if (scheduled) return;
        scheduled = true;
        defer(() => {
          scheduled = false;
        const body = document.body;
        const root = document.documentElement;
        // The page's scroll height never drops below the view's own height, and in quirks mode
        // (mail with its own <html> and no doctype) neither do the page's and the body's boxes.
        // Measuring those would keep a reader that opened taller than its message (or that
        // showed a folded history) at that height. So quirks mode, a folded history and a
        // fitted (scaled) email, whose page still has its unscaled height, are measured by
        // where the shown content ends, and standards mode by the body's and the page's boxes.
        const folded = document.querySelector('[data-plainpost-quoted-history][aria-expanded="false"]');
        const height = !body || showsNothing(body)
          ? 0
          : folded || body.style.transform || document.compatMode !== 'CSS1Compat'
          ? contentBottom(body)
          : Math.max(body.scrollHeight, body.offsetHeight, root ? root.offsetHeight : 0);
          const roundedHeight = Math.ceil(height);
          if (Math.abs(roundedHeight - lastHeight) > 1) {
            lastHeight = roundedHeight;
            window.webkit.messageHandlers.mailHeight.postMessage(roundedHeight);
          }
        });
      };
      new ResizeObserver(reportHeight).observe(document.documentElement);
      window.addEventListener('load', reportHeight);
      window.addEventListener('plainpost-refit', reportHeight);
      document.querySelectorAll('img').forEach(image => {
        image.addEventListener('load', reportHeight);
        image.addEventListener('error', reportHeight);
      });
      reportHeight();
    })();
    """

    /// Runs after the message loads: in dark mode it recolours the email (mp-darkmode, after
    /// carrying each element's stylesheet colours inline, since mp-darkmode reads only inline
    /// styles and `bgcolor`), then scales an email wider than the reader down to fit.
    static let appearanceScript = """
    (() => {
      const body = document.body;
      if (!body) return;
      const appearance = document.querySelector('meta[name="plainpost-appearance"]');
      if (appearance && appearance.content === 'dark' && window.Darkmode) {
        const nodes = [body, ...body.querySelectorAll('*')];
        for (const node of nodes) {
          const style = getComputedStyle(node);
          if (!node.style.color) node.style.color = style.color;
          const background = style.backgroundColor;
          if (!node.style.backgroundColor && background && background !== 'transparent' && background !== 'rgba(0, 0, 0, 0)') {
            node.style.backgroundColor = background;
          }
        }
        try {
          window.Darkmode.run(nodes, {
            mode: 'dark',
            defaultDarkBgColor: '\(darkPalette.surface)',
            defaultDarkTextColor: '\(darkPalette.text)'
          });
        } catch (error) {}
        document.documentElement.style.backgroundColor = '\(darkPalette.page)';
      }
      // The view is as tall as the page reports, so a page as tall as the view (a sender's
      // `height: 100%` on the page or on a wrapper table) would hold the reader at whatever
      // height it opened at, the wrapper's rows stretched apart.
      for (const element of [document.documentElement, body]) {
        element.style.setProperty('height', 'auto', 'important');
        element.style.setProperty('min-height', '0', 'important');
      }
      // In quirks mode a percentage height passes over every block of automatic height up
      // to the view itself. A positioned page stops it there.
      if (document.compatMode !== 'CSS1Compat') {
        const root = document.documentElement.style;
        root.setProperty('position', 'absolute', 'important');
        root.setProperty('inset', '0 0 auto 0', 'important');
      }
      // A transform, not CSS zoom: iOS sizes text with -webkit-text-size-adjust set (as many
      // senders set it) without the zoom, so zoomed text stayed full size, wider than the
      // reader. The email is laid out at its own width and drawn scaled to the reader's.
      // The body's own values for what the fit sets, put back before each fit.
      const own = ['transform', 'transform-origin', 'width', 'max-width']
        .map(property => [property, body.style.getPropertyValue(property), body.style.getPropertyPriority(property)]);
      // The width the page is laid out at. Unlike `innerWidth` it ignores a zoom WebKit applies
      // on its own, as it does for a moment to a page wider than the view.
      const readerWidth = () => document.documentElement.clientWidth;
      const refit = () => window.dispatchEvent(new Event('plainpost-refit'));
      // The reader can load a message before it has its final width (none yet, or WebKit's 980 px
      // until the view has its size), and WebKit can be back at the reader's width by the next
      // frame without a resize event. An email fitted to the passing width then stayed cut off
      // on the right until it was opened again. A media query on the width fitted to reports the
      // next change of width, whatever its cause; when it doesn't hold already, the fit is
      // checked again once the page has settled.
      let fittedWidth = -1;
      let widthWatch = null;
      const watchWidth = width => {
        fittedWidth = width;
        if (widthWatch) widthWatch.removeEventListener('change', refit);
        widthWatch = window.matchMedia('(min-width: ' + (width - 0.5) + 'px) and (max-width: ' + (width + 0.5) + 'px)');
        widthWatch.addEventListener('change', refit);
        if (!widthWatch.matches) setTimeout(() => { if (readerWidth() !== fittedWidth) refit(); }, 0);
      };
      const fit = () => {
        for (const [property, value, priority] of own) body.style.setProperty(property, value, priority);
        const width = document.documentElement.scrollWidth;
        const viewport = readerWidth();
        if (viewport > 0 && width > viewport + 1) {
          body.style.setProperty('width', width + 'px', 'important');
          body.style.setProperty('max-width', 'none', 'important');
          body.style.setProperty('transform-origin', '0 0', 'important');
          body.style.setProperty('transform', 'scale(' + viewport / width + ')', 'important');
        }
        if (viewport !== fittedWidth) watchWidth(viewport);
      };
      fit();
      window.addEventListener('load', fit);
      window.addEventListener('plainpost-refit', fit);
      // A change of width fits the email again, and the height observer re-measures it.
      window.addEventListener('resize', () => { if (readerWidth() !== fittedWidth) refit(); });
      document.querySelectorAll('img').forEach(image => image.addEventListener('load', fit));
    })();
    """

    /// Folds the history quoted under a reply behind a "Show quoted text" button, which shows it again. It
    /// finds a trailing quote block (Gmail, Apple Mail and other clients' markup, or a plain
    /// `<blockquote>` with nothing after it, with the quote blocks right above it) or an Outlook "From: … Sent: …" header, whichever
    /// comes first. A message with nothing above its quote, such as a forward, is left whole.
    static let quotedHistoryScript = #"""
    (() => {
      const body = document.body;
      if (!body) return;
      const quoteMarkup = '.gmail_quote_container, .gmail_quote, .yahoo_quoted, .protonmail_quote, .zmail_extra, .tutanota_quote, blockquote';
      const knownQuote = '.gmail_quote_container, .gmail_quote, .yahoo_quoted, .protonmail_quote, .zmail_extra, .tutanota_quote, blockquote[type="cite"]';
      const fromLabel = '(?:From|Von|De|Da|Van|Od|Від|От)';
      const sentLabel = '(?:Sent|Date|Gesendet|Datum|Envoyé|Enviado|Fecha|Inviato|Data|Verzonden|Надіслано|Отправлено|Дата)';
      const fromStart = new RegExp('^\\s*' + fromLabel + '\\s*:', 'i');
      const header = new RegExp('^\\s*(?:[-_]{2,}[^\\n]{0,60}?[-_]{2,}\\s*)?' + fromLabel + '\\s*:[\\s\\S]{1,400}?' + sentLabel + '\\s*:', 'i');
      const separator = /^[-_\s]*(?:Original Message|Ursprüngliche Nachricht|Message d'origine|Mensaje original|Messaggio originale|Oorspronkelijk bericht)[-_\s]*$/i;
      // An "On … wrote:" line carries a date, an address or the verb; "See below:" has none.
      const attribution = /\d|@|wrote|schrieb|écrit|escribió|scritto|schreef|пише|написа/i;
      const forwarded = /forwarded message|weitergeleitete nachricht|message transféré|mensaje reenviado|messaggio inoltrato|doorgestuurd bericht|пересла/i;

      // A line holding only ">" is a quote's empty line that its sender left unquoted.
      const hasContent = node => node.nodeType === 3
        ? node.data.replace(/>/g, '').trim() !== ''
        : node.nodeType === 1 && node.tagName !== 'HR'
          && (node.textContent.replace(/>/g, '').trim() !== '' || node.matches('img') || node.querySelector('img') !== null);
      const contentBeside = (node, sibling) => {
        for (let level = node; level && level !== body; level = level.parentNode) {
          for (let other = level[sibling]; other; other = other[sibling]) {
            if (hasContent(other)) return true;
          }
        }
        return false;
      };
      const opening = node => node.textContent.trim().slice(0, 160);

      // The last quote block that isn't inside another one.
      let quote = null;
      const blocks = [...body.querySelectorAll(quoteMarkup)].filter(block => !block.parentElement.closest(quoteMarkup));
      const last = blocks[blocks.length - 1];
      if (last && !forwarded.test(opening(last))) {
        const trailing = !contentBeside(last, 'nextSibling');
        // Quotes with replies between them are a conversation, not history.
        if (trailing || (blocks.length === 1 && last.matches(knownQuote))) quote = { start: last, end: trailing ? null : last };
      }

      // Outlook's header for the message below it, which it doesn't wrap in a quote block.
      let outlook = null;
      const texts = document.createTreeWalker(body, NodeFilter.SHOW_TEXT);
      for (let text = texts.nextNode(); text; text = texts.nextNode()) {
        if (!fromStart.test(text.data)) continue;
        let block = text.parentElement.closest('p, div, td, th, li, blockquote, body');
        // "From:" and "Sent:" may each sit in a block of their own.
        if (!header.test(block.textContent) && block !== body) block = block.parentElement;
        if (!header.test(block.textContent)) continue;
        if (!forwarded.test(opening(block))) {
          let start = block;
          if (block.matches('td, th, li, blockquote, body')) {
            start = block.firstChild;
            while (start && !hasContent(start)) start = start.nextSibling;
          }
          if (start) outlook = { start, end: null };
        }
        break;
      }

      let fold = quote;
      if (outlook && (!quote || (outlook.start.compareDocumentPosition(quote.start) & Node.DOCUMENT_POSITION_FOLLOWING))) {
        fold = outlook;
      }
      if (!fold) return;

      // Take the rule, the blank lines and the "On … wrote:" line above the quote with it.
      let attributed = fold === outlook;
      const lead = start => {
        for (;;) {
          let before = start.previousSibling;
          while (before && before.nodeType !== 1 && !hasContent(before)) before = before.previousSibling;
          if (!before || before.nodeType !== 1) return start;
          const text = before.textContent.trim();
          if (forwarded.test(text.slice(0, 160))) return null;
          // A quote sent as one block per line is still one quote.
          if (!hasContent(before) || separator.test(text) || (fold === quote && !fold.end && before.matches(quoteMarkup))) {
            start = before;
          } else if (!attributed && text.length <= 300 && text.endsWith(':') && attribution.test(text)) {
            attributed = true;
            start = before;
          } else {
            return start;
          }
        }
      };
      let start = fold.start;
      for (;;) {
        start = lead(start);
        if (!start) return;
        const parent = start.parentNode;
        if (fold.end || parent === body || parent.matches('td, th, li')) break;
        let before = start.previousSibling;
        while (before && !hasContent(before)) before = before.previousSibling;
        if (before) break;
        start = parent;
      }
      if (!contentBeside(start, 'previousSibling')) return;

      const toggle = document.createElement('button');
      toggle.type = 'button';
      toggle.setAttribute('data-plainpost-quoted-history', '');
      toggle.style.cssText = 'display:block;min-height:24px;margin:8px 0 0;padding:0 10px;border:0;border-radius:12px;'
        + 'background:rgba(127,127,127,0.22);color:inherit;opacity:0.75;font:500 12px/1 -apple-system,sans-serif;'
        + 'cursor:pointer;-webkit-appearance:none;appearance:none;';

      const folded = [];
      const sweep = (node, end) => {
        while (node) {
          const next = node === end ? null : node.nextSibling;
          if (node.nodeType === 3 && node.data.trim() !== '') {
            const wrapper = document.createElement('span');
            node.parentNode.insertBefore(wrapper, node);
            wrapper.appendChild(node);
            folded.push(wrapper);
          } else if (node.nodeType === 1) {
            folded.push(node);
          }
          node = next;
        }
      };
      const parent = start.parentNode;
      parent.insertBefore(toggle, start);
      sweep(start, fold.end);
      if (!fold.end) {
        for (let level = parent; level !== body; level = level.parentNode) sweep(level.nextSibling, null);
      }

      const shown = folded.map(node => [node.style.getPropertyValue('display'), node.style.getPropertyPriority('display')]);
      let collapsed = true;
      const apply = () => {
        folded.forEach((node, index) => {
          if (collapsed) node.style.setProperty('display', 'none', 'important');
          else node.style.setProperty('display', shown[index][0], shown[index][1]);
        });
        toggle.setAttribute('aria-expanded', String(!collapsed));
        toggle.textContent = collapsed ? 'Show quoted text' : 'Hide quoted text';
        toggle.setAttribute('aria-label', collapsed ? 'Show quoted text' : 'Hide quoted text');
        window.dispatchEvent(new Event('plainpost-refit'));
      };
      toggle.addEventListener('click', event => {
        event.preventDefault();
        collapsed = !collapsed;
        apply();
      });
      apply();
    })();
    """#

    static func document(
        html: String,
        allowsRemoteContent: Bool,
        colorScheme: ColorScheme = .light
    ) -> String {
        let imageSources = allowsRemoteContent ? "http: https: data: cid: \(RemoteImageSchemeHandler.scheme):" : "data: cid:"
        let csp = "default-src 'none'; img-src \(imageSources); style-src 'unsafe-inline'; font-src data:; media-src data:; script-src 'none'; frame-src 'none'; connect-src 'none'; form-action 'none'; base-uri 'none'"
        let displayedHTML = droppingSenderViewports(
            in: allowsRemoteContent ? routingRemoteImages(in: html) : blockingRemoteContent(in: html)
        )
        // Every email is laid out in light colours, as senders design them; in dark mode
        // `appearanceScript` recolours it as a whole, the email's own colours included.
        let palette = lightPalette
        let headContent = """
        <meta name="viewport" content="width=device-width, initial-scale=1.0">
        <meta name="plainpost-appearance" content="\(colorScheme == .dark ? "dark" : "light")">
        <meta http-equiv="Content-Security-Policy" content="\(csp)">
        <style>
          :root {
            color-scheme: \(palette.colorScheme);
            --plainpost-page: \(palette.page);
            --plainpost-surface: \(palette.surface);
            --plainpost-text: \(palette.text);
            --plainpost-muted: \(palette.muted);
            --plainpost-link: \(palette.link);
            --plainpost-link-visited: \(palette.visitedLink);
            --plainpost-rule: \(palette.rule);
            --plainpost-code: \(palette.code);
          }
          html {
            margin: 0;
            padding: 0;
            max-width: 100%;
            min-height: 1px;
            background: var(--plainpost-page);
            color: var(--plainpost-text);
          }
          /* iOS text autosizing enlarged an email's text after the reader had fitted it, with
             no event to fit it again, which pushed the email past the reader's right edge. Off
             on every element, ahead of a sender's own setting. */
          :root, :root * {
            -webkit-text-size-adjust: none !important;
            text-size-adjust: none !important;
          }
          body {
            margin: 0;
            padding: \(bodyPadding);
            max-width: 100%;
            min-height: 1px;
            box-sizing: border-box;
            overflow-wrap: anywhere;
            word-break: normal;
            background: var(--plainpost-surface);
            color: var(--plainpost-text);
            font-family: "Atkinson Hyperlegible", "Atkinson Hyperlegible Next", ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
            font-size: \(bodyFontSize)px;
            font-weight: 400;
            line-height: \(bodyLineHeight);
            letter-spacing: 0;
            -webkit-font-smoothing: antialiased;
            text-rendering: optimizeLegibility;
          }
          body > :first-child { margin-top: 0; }
          body > :last-child { margin-bottom: 0; }
          [data-plainpost-first] { margin-top: 0; }
          [data-plainpost-last] { margin-bottom: 0; }
          p, ul, ol, dl, blockquote, pre { margin: 0 0 1.15em; }
          ul, ol { padding-left: 1.35em; }
          h1, h2, h3, h4, h5, h6 {
            margin: 1.45em 0 0.55em;
            color: var(--plainpost-text);
            font-family: Charter, "Bitstream Charter", Georgia, serif;
            font-weight: 700;
            line-height: 1.2;
          }
          h1 { font-size: 1.7em; }
          h2 { font-size: 1.4em; }
          h3 { font-size: 1.18em; }
          h4, h5, h6 { font-size: 1em; }
          a { color: var(--plainpost-link); text-decoration-thickness: 0.08em; text-underline-offset: 0.14em; }
          a:visited { color: var(--plainpost-link-visited); }
          hr { height: 1px; margin: 1.5em 0; border: 0; background: var(--plainpost-rule); }
          blockquote { margin-left: 0; padding-left: 1em; border-left: 3px solid var(--plainpost-rule); color: var(--plainpost-muted); }
          pre, code { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
          pre { padding: 0.85em 1em; overflow-x: auto; background: var(--plainpost-code); border-radius: 6px; }
          img { max-width: 100%; height: auto; }
          table { max-width: 100%; height: auto; }
        </style>
        """

        // Match only structurally leading document tags. A header/custom tag,
        // late head in body content, or tag-looking text inside a quoted
        // attribute cannot choose the insertion point. Keep the generated CSP
        // ahead of resources without rewriting the accepted message markup.
        let attributes = #"(?:[^"'<>]|"[^"]*"|'[^']*')*"#
        let prefix = #"\A\s*(?:<!doctype\s+"# + attributes + #">\s*)?"#
        let htmlTag = #"<html(?=[\s/>])"# + attributes + ">"
        let headTag = #"<head(?=[\s/>])"# + attributes + ">"
        let leadingHead = "(?is)(" + prefix + "(?:" + htmlTag + #"\s*)?"# + headTag + ")"
        if displayedHTML.range(of: leadingHead, options: .regularExpression) != nil {
            return displayedHTML.replacingFirstMatch(
                pattern: leadingHead,
                with: "$1\n\(headContent)"
            )
        }
        let leadingHTML = "(?is)(" + prefix + htmlTag + ")"
        if displayedHTML.range(of: leadingHTML, options: .regularExpression) != nil {
            return displayedHTML.replacingFirstMatch(
                pattern: leadingHTML,
                with: "$1<head>\(headContent)</head>"
            )
        }
        return "<!doctype html><html><head>\(headContent)</head><body>\(displayedHTML)</body></html>"
    }

    /// Removes the email's own viewport tags. WebKit on iOS honours the last one, so a sender's
    /// `width=750` replaced the reader's `width=device-width`: the email was laid out 750 px wide
    /// and zoomed to the phone, while the reader took its unzoomed height and showed the rest
    /// blank. The Mac ignores viewport tags.
    static func droppingSenderViewports(in html: String) -> String {
        let attribute = #"(?:[^"'<>]|"[^"]*"|'[^']*')"#
        let names = #"[\s/]name\s*=\s*["']?\s*viewport(?![\w-])"#
        return html.replacingAllMatches(
            pattern: "(?i)<meta(?=[\\s/])(?=" + attribute + "*?" + names + ")" + attribute + "*>",
            with: ""
        )
    }

    static func loadOnceDocument(html: String, colorScheme: ColorScheme = .light) -> String {
        document(html: html, allowsRemoteContent: true, colorScheme: colorScheme)
    }

#if os(macOS)
    static func underPageBackgroundColor(for colorScheme: ColorScheme) -> NSColor {
        colorScheme == .dark
            ? NSColor(srgbRed: 0.055, green: 0.067, blue: 0.086, alpha: 1)
            : NSColor(srgbRed: 0.94, green: 0.95, blue: 0.97, alpha: 1)
    }
#endif

    /// The phone's reader is narrow: a slim inset leaves the email its width.
    #if os(iOS)
    static let bodyPadding = "12px 8px"
    static let bodyFontSize = "16"
    static let bodyLineHeight = "1.62"
    #else
    // The Mac reader's one body size, the plain-text body's too (`readerBodySize`, 15/1.5).
    static let bodyFontSize = "\(Int(PlainpostTokens.Typography.readerBodySize))"
    static let bodyLineHeight = "\(PlainpostTokens.Typography.readerBodyLineHeight)"
    // The Mac's message card pads the email already; this keeps a 600 px newsletter at its
    // width inside the 640 pt reading column.
    static let bodyPadding = "16px 20px"
    #endif

    private static let lightPalette = palette(for: .light)
    private static let darkPalette = palette(for: .dark)

    private static func palette(for colorScheme: ColorScheme) -> ReaderPalette {
        colorScheme == .dark
            ? ReaderPalette(
                colorScheme: "dark",
                page: "#0E1116",
                surface: "#171C24",
                text: "#EEF2F7",
                muted: "#AEB8C6",
                link: "#86B9FF",
                visitedLink: "#C7A8FF",
                rule: "#394250",
                code: "#202733"
            )
            : ReaderPalette(
                colorScheme: "light",
                page: "#F0F2F5",
                surface: "#FFFFFF",
                text: "#20242C",
                muted: "#5F6978",
                link: "#1557B0",
                visitedLink: "#7047B5",
                rule: "#D8DEE7",
                code: "#F4F6F9"
            )
    }

    private struct ReaderPalette {
        let colorScheme: String
        let page: String
        let surface: String
        let text: String
        let muted: String
        let link: String
        let visitedLink: String
        let rule: String
        let code: String
    }

    /// Shown https images load through `RemoteImageSchemeHandler`, not WebKit. App Transport
    /// Security keeps the app's own requests off cleartext http, so http images stay with WebKit.
    private static func routingRemoteImages(in html: String) -> String {
        html.replacingAllMatches(
            pattern: #"(?i)(<img\b[^>]*?\bsrc\s*=\s*["']?)(https://)"#,
            with: "$1\(RemoteImageSchemeHandler.scheme):$2"
        )
    }

    private static func blockingRemoteContent(in html: String) -> String {
        html
            .replacingAllMatches(
                pattern: #"(?is)\bsrcset\s*=\s*(["'])([^"']*https?://[^"']*)\1"#,
                with: "data-mail-remote-srcset=$1$2$1"
            )
            .replacingAllMatches(
                pattern: #"(?is)\bsrc\s*=\s*(["'])(https?://[^"']+)\1"#,
                with: "data-mail-remote-src=$1$2$1"
            )
            .replacingAllMatches(
                pattern: #"(?is)\bbackground\s*=\s*(["'])(https?://[^"']+)\1"#,
                with: "data-mail-remote-background=$1$2$1"
            )
            .replacingAllMatches(
                pattern: #"(?is)url\(\s*["']?https?://[^)]*\)"#,
                with: "none"
            )
    }
}

private extension String {
    func replacingFirstMatch(pattern: String, with replacement: String) -> String {
        guard let regex = try? NSRegularExpression(pattern: pattern) else {
            return self
        }
        let range = NSRange(startIndex..<endIndex, in: self)
        guard let match = regex.firstMatch(in: self, range: range) else {
            return self
        }
        return regex.stringByReplacingMatches(in: self, range: match.range, withTemplate: replacement)
    }

    func replacingAllMatches(pattern: String, with replacement: String) -> String {
        guard let regex = try? NSRegularExpression(pattern: pattern) else {
            return self
        }
        let range = NSRange(startIndex..<endIndex, in: self)
        return regex.stringByReplacingMatches(in: self, range: range, withTemplate: replacement)
    }
}
