import CryptoKit
import Foundation

/// The page the browser shows after a Mac sign-in hands back to Plainpost's loopback receiver
/// (Google Calendar, Gmail, Microsoft mail): one small centred card in Plainpost's settings look
/// (the grey canvas, a white card, the app's blue), light and dark by `prefers-color-scheme`,
/// with the app icon drawn inline. The iPhone signs in through `ASWebAuthenticationSession`,
/// which closes itself, so only the Mac serves it.
///
/// Every page is a constant: nothing from the request is ever written into it. It loads
/// nothing (no script, image, font or stylesheet URL); its one inline `<style>` is allowed by
/// hash in `contentSecurityPolicy`, which otherwise allows nothing.
enum OAuthReturnPage: CaseIterable, Sendable {
    /// The provider handed back a sign-in: Plainpost finishes it.
    case signedIn
    /// The person (or their organization) didn't give Plainpost access.
    case notGranted
    /// The callback wasn't a sign-in Plainpost started (wrong or missing state, no code).
    case failed
    /// Any other request to the receiver: another path, method or host, or a malformed request.
    case unavailable

    var title: String {
        switch self {
        case .signedIn: "You're signed in"
        case .notGranted: "Plainpost wasn't given access"
        case .failed: "Sign-in didn't finish"
        case .unavailable: "This page isn't available"
        }
    }

    var message: String {
        switch self {
        case .signedIn: "You can return to Plainpost now and close this tab."
        case .notGranted: "You can return to Plainpost to see what to do next and close this tab."
        case .failed: "You can return to Plainpost to try again and close this tab."
        case .unavailable: "Plainpost only answers its own sign-in here."
        }
    }

    /// The whole response body.
    var html: String {
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">"
            + "<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">"
            + "<meta name=\"color-scheme\" content=\"light dark\">"
            + "<title>\(title) – Plainpost</title><style>\(Self.style)</style></head>"
            + "<body><main class=\"card\">\(Self.icon)<h1>\(title)</h1><p>\(message)</p></main></body></html>"
    }

    /// The response's Content-Security-Policy: nothing but the page's own inline style.
    static let contentSecurityPolicy =
        "default-src 'none'; style-src '\(styleHash)'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

    static let styleHash: String = "sha256-" + Data(SHA256.hash(data: Data(style.utf8))).base64EncodedString()

    /// The settings window's colours (`PlainpostTokens`: settingsCanvas, cardSurface,
    /// cardStroke, the system's label greys) and its type: the system font, a 20 pt semibold
    /// title over 14 pt secondary text.
    static let style = """
    :root{color-scheme:light dark;--canvas:#F5F5F7;--card:#FFFFFF;--stroke:#E6E6E6;--text:#1D1D1F;\
    --secondary:#6E6E73;--shadow:0 1px 2px rgba(0,0,0,.04),0 8px 24px rgba(0,0,0,.06)}\
    @media (prefers-color-scheme:dark){:root{--canvas:#1C1C1E;--card:#29292B;\
    --stroke:rgba(255,255,255,.10);--text:#F5F5F7;--secondary:#98989D;--shadow:none}}\
    *{box-sizing:border-box}\
    html,body{height:100%;margin:0}\
    body{display:flex;align-items:center;justify-content:center;padding:24px;background:var(--canvas);\
    color:var(--text);font:14px/1.45 -apple-system,BlinkMacSystemFont,"SF Pro Text","Helvetica Neue",\
    system-ui,sans-serif;-webkit-font-smoothing:antialiased}\
    .card{width:100%;max-width:400px;padding:36px 32px 32px;text-align:center;background:var(--card);\
    border:1px solid var(--stroke);border-radius:12px;box-shadow:var(--shadow)}\
    .icon{display:block;width:72px;height:72px;margin:0 auto 20px}\
    h1{margin:0 0 8px;font-size:20px;line-height:1.25;font-weight:600;letter-spacing:-.01em}\
    p{margin:0;color:var(--secondary)}
    """

    /// The app icon (`Support/AppIcon.icon`): its blue fill and five layers, flat, in the
    /// system's rounded square.
    static let icon = """
    <svg class="icon" viewBox="0 0 1024 1024" role="img" aria-label="Plainpost" \
    xmlns="http://www.w3.org/2000/svg"><defs>\
    <clipPath id="pp-shape"><rect width="1024" height="1024" rx="228"/></clipPath>\
    <linearGradient id="pp-fill" x1="0" y1="0" x2="0" y2="1">\
    <stop offset="0" stop-color="#1F5CEB"/><stop offset="1" stop-color="#052475"/></linearGradient>\
    <radialGradient id="pp-interior" cx="560" cy="520" r="520" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#03184A"/><stop offset=".6" stop-color="#062C78"/>\
    <stop offset="1" stop-color="#0B4FB8"/></radialGradient>\
    <radialGradient id="pp-seal" cx="486" cy="508" r="64" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#B8FBFF"/><stop offset=".55" stop-color="#3FDDF0"/>\
    <stop offset="1" stop-color="#14A9D8"/></radialGradient>\
    <linearGradient id="pp-left" x1="0" y1="640" x2="420" y2="1000" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#1650E0"/><stop offset="1" stop-color="#2FA4FF"/></linearGradient>\
    <linearGradient id="pp-right" x1="1024" y1="460" x2="560" y2="1000" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#CFE3FF"/><stop offset="1" stop-color="#7FA8F5"/></linearGradient>\
    <linearGradient id="pp-bottom" x1="512" y1="850" x2="512" y2="1024" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#A9C8FF"/><stop offset="1" stop-color="#78A2F2"/></linearGradient>\
    <linearGradient id="pp-flap" x1="0" y1="560" x2="1024" y2="40" gradientUnits="userSpaceOnUse">\
    <stop offset="0" stop-color="#2A5FE6"/><stop offset=".5" stop-color="#7FA9F8"/>\
    <stop offset="1" stop-color="#E2F0FF"/></linearGradient></defs>\
    <g clip-path="url(#pp-shape)"><rect width="1024" height="1024" fill="url(#pp-fill)"/>\
    <path d="M90 572 L1064 140 L1064 430 L512 842 Z" fill="url(#pp-interior)"/>\
    <circle cx="500" cy="525" r="52" fill="url(#pp-seal)"/>\
    <path d="M-40 530 L110 572 L522 838 L262 1064 L-40 1064 Z" fill="url(#pp-left)"/>\
    <path d="M502 842 L1064 420 L1064 1064 L836 1064 Z" fill="url(#pp-right)"/>\
    <path d="M512 836 L846 1064 L244 1064 Z" fill="url(#pp-bottom)"/>\
    <path d="M-40 -40 L1064 -40 L1064 132 L190 520 C110 556 50 586 -40 660 Z" fill="url(#pp-flap)"/>\
    </g></svg>
    """
}
