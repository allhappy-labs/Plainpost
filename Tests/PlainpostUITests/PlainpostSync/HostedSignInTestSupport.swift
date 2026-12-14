import Combine
import Foundation
@testable import PlainpostUI

/// Plays the person at the sign-in sheet for flows tested end to end: whenever the turn-on flow or Settings shows
/// one, it taps Sign in with Apple, and closes the sheet when that didn't sign in (a cancelled or refused
/// Apple sheet), as the person would. The Apple prompt is the harness's own `appleSignIn`.
@MainActor
final class AppleSignInDriver {
    private var subscriptions: Set<AnyCancellable> = []
    private(set) var sheets = 0
    /// Off: a sheet Apple didn't sign in stays open, for the test to look at and act on.
    var closesWhenNotSignedIn = true

    init(_ model: PlainpostSyncModel) {
        model.$signInSheet.merge(with: model.$settingsSignIn).compactMap { $0 }.sink { [weak self] sheet in
            self?.sheets += 1
            Task { @MainActor in
                await sheet.signInWithApple()
                if self?.closesWhenNotSignedIn != false, !sheet.isFinished { sheet.cancel() }
            }
        }
        .store(in: &subscriptions)
    }
}
