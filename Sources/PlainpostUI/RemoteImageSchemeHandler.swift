import Foundation
import WebKit

/// Fetches a shown email's remote images for the reader, as a mail app does, rather than
/// leaving them to WebKit. WebKit honours a site's `Cross-Origin-Resource-Policy`, which keeps
/// images such as claude.ai's to the site's own pages and leaves an email its broken-image glyph.
@MainActor
final class RemoteImageSchemeHandler: NSObject, WKURLSchemeHandler {
    nonisolated static let scheme = "plainpost-image"
    static let shared = RemoteImageSchemeHandler()

    /// No cookies or cache shared with anything else.
    private let session = URLSession(configuration: .ephemeral)
    private var loads: [ObjectIdentifier: Task<Void, Never>] = [:]

    /// `plainpost-image:https://example.com/a.png` names `https://example.com/a.png`.
    nonisolated static func remoteURL(from url: URL?) -> URL? {
        guard let string = url?.absoluteString, string.hasPrefix(scheme + ":") else { return nil }
        guard let remote = URL(string: String(string.dropFirst(scheme.count + 1))),
              remote.scheme == "http" || remote.scheme == "https" else { return nil }
        return remote
    }

    func webView(_ webView: WKWebView, start urlSchemeTask: any WKURLSchemeTask) {
        let key = ObjectIdentifier(urlSchemeTask)
        guard let requestURL = urlSchemeTask.request.url, let remote = Self.remoteURL(from: requestURL) else {
            urlSchemeTask.didFailWithError(URLError(.badURL))
            return
        }
        loads[key] = Task { [session] in
            let fetched: (Data, URLResponse)
            do {
                fetched = try await session.data(from: remote)
            } catch {
                // A stopped task must not hear from us again.
                guard loads.removeValue(forKey: key) != nil else { return }
                urlSchemeTask.didFailWithError(error)
                return
            }
            guard loads.removeValue(forKey: key) != nil else { return }
            let (data, response) = fetched
            guard let response = response as? HTTPURLResponse, (200..<300).contains(response.statusCode) else {
                urlSchemeTask.didFailWithError(URLError(.badServerResponse))
                return
            }
            urlSchemeTask.didReceive(URLResponse(
                url: requestURL,
                mimeType: response.mimeType,
                expectedContentLength: data.count,
                textEncodingName: nil
            ))
            urlSchemeTask.didReceive(data)
            urlSchemeTask.didFinish()
        }
    }

    func webView(_ webView: WKWebView, stop urlSchemeTask: any WKURLSchemeTask) {
        loads.removeValue(forKey: ObjectIdentifier(urlSchemeTask))?.cancel()
    }
}
