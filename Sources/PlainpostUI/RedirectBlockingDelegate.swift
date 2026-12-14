import Foundation

/// A session delegate that never follows an HTTP redirect: the task completes with the 3xx
/// response itself. Site icons follow a redirect only after checking it themselves; the
/// one-click unsubscribe never follows one.
final class RedirectBlockingDelegate: NSObject, URLSessionTaskDelegate {
    func urlSession(
        _ session: URLSession,
        task: URLSessionTask,
        willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest,
        completionHandler: @escaping @Sendable (URLRequest?) -> Void
    ) {
        completionHandler(nil)
    }
}
