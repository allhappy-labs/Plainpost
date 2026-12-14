import Foundation
import SwiftUI

/// Photos waiting on the person's choice of a smaller version (both apps' compose), with the
/// temporary copies to remove once they are attached or skipped and notes to report with the
/// import's own failures.
struct PendingPhotoSizing {
    let offer: PhotoSizing.Offer
    var staged: [URL] = []
    var notes: [String] = []
}

extension PhotoSizing {
    /// The offer for `urls` when there is a choice to make: a photo over the cap that a smaller
    /// version brings under it. Nil means attach them as picked (an offer with no option that fits
    /// is discarded here, and the import names why). Encodes off the main thread.
    static func choice(for urls: [URL], existingBytes: Int) async -> Offer? {
        let offer = await Task.detached(priority: .userInitiated) {
            PhotoSizing.offer(for: urls, existingBytes: existingBytes)
        }.value
        guard let offer else { return nil }
        guard !offer.options.isEmpty else {
            offer.discard()
            return nil
        }
        return offer
    }
}

extension View {
    /// "<photo> is too large to attach": Compress, Medium or Small (each with its size), or
    /// Cancel, which attaches only what fits. The same choice on the iPhone and the Mac: an
    /// alert on the iPhone, a dialog on the Mac (its alerts draw three buttons at most, which
    /// would leave Cancel out).
    func photoSizingAlert(
        _ pending: Binding<PendingPhotoSizing?>,
        choose: @escaping (PendingPhotoSizing, PhotoSizing.Option?) -> Void
    ) -> some View {
        let isPresented = Binding(get: { pending.wrappedValue != nil }, set: { if !$0 { pending.wrappedValue = nil } })
        let title = pending.wrappedValue?.offer.title ?? ""
        #if os(macOS)
        return confirmationDialog(title, isPresented: isPresented, titleVisibility: .visible, presenting: pending.wrappedValue) {
            PhotoSizingChoices(pending: $0, choose: choose)
        } message: { pending in
            Text(pending.offer.message)
        }
        #else
        return alert(title, isPresented: isPresented, presenting: pending.wrappedValue) {
            PhotoSizingChoices(pending: $0, choose: choose)
        } message: { pending in
            Text(pending.offer.message)
        }
        #endif
    }
}

/// The choices: each smaller version with its size, then Cancel.
private struct PhotoSizingChoices: View {
    let pending: PendingPhotoSizing
    let choose: (PendingPhotoSizing, PhotoSizing.Option?) -> Void

    var body: some View {
        ForEach(pending.offer.options) { option in
            Button(pending.offer.label(for: option)) { choose(pending, option) }
                .accessibilityIdentifier("compose.photoSize.\(option.rawValue)")
        }
        Button("Cancel", role: .cancel) { choose(pending, nil) }
    }
}
