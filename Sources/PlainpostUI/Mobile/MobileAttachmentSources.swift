#if os(iOS)
import CoreTransferable
import SwiftUI
import UIKit
import UniformTypeIdentifiers

/// Where Compose's Attach menu takes an attachment from, besides Files: the photo library and
/// the camera. Each lands as a file in its own temporary folder, read like a picked file by
/// `AttachmentImport`, then removed with `MobileAttachmentStaging.remove(_:)`.
enum MobileAttachmentStaging {
    /// A new file named `filename` in a folder of its own, so two photos can share a name.
    static func newFileURL(named filename: String) throws -> URL {
        let folder = FileManager.default.temporaryDirectory
            .appendingPathComponent("ComposeAttachments", isDirectory: true)
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        return folder.appendingPathComponent(filename)
    }

    /// Copies a file the system hands over only for the length of a callback.
    static func copy(_ file: URL) throws -> URL {
        let name = file.lastPathComponent.isEmpty ? "Attachment" : file.lastPathComponent
        let url = try newFileURL(named: name)
        try FileManager.default.copyItem(at: file, to: url)
        return url
    }

    /// A camera photo as a JPEG named for when it was taken.
    static func photo(_ image: UIImage, takenAt date: Date = Date()) throws -> URL {
        guard let data = image.jpegData(compressionQuality: 0.85) else { throw CocoaError(.fileWriteUnknown) }
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "yyyy-MM-dd 'at' HH.mm.ss"
        let url = try newFileURL(named: "Photo \(formatter.string(from: date)).jpg")
        try data.write(to: url)
        return url
    }

    /// Removes staged files along with their folders once they've been read.
    static func remove(_ urls: [URL]) {
        for url in urls {
            try? FileManager.default.removeItem(at: url.deletingLastPathComponent())
        }
    }
}

/// A photo or video picked from the library, copied out as a file. The picker is asked for
/// compatible encoding, so a HEIC photo arrives as a JPEG any recipient can open.
struct PickedMediaFile: Transferable {
    let url: URL

    static var transferRepresentation: some TransferRepresentation {
        FileRepresentation(importedContentType: .image) { received in
            PickedMediaFile(url: try MobileAttachmentStaging.copy(received.file))
        }
        FileRepresentation(importedContentType: .movie) { received in
            PickedMediaFile(url: try MobileAttachmentStaging.copy(received.file))
        }
    }
}

/// The system camera, for Attach > Take Photo.
struct MobileCameraPicker: UIViewControllerRepresentable {
    static var isAvailable: Bool { UIImagePickerController.isSourceTypeAvailable(.camera) }

    let onPhoto: (UIImage) -> Void
    @Environment(\.dismiss) private var dismiss

    func makeUIViewController(context: Context) -> UIImagePickerController {
        let picker = UIImagePickerController()
        picker.sourceType = .camera
        picker.cameraCaptureMode = .photo
        picker.delegate = context.coordinator
        return picker
    }

    func updateUIViewController(_: UIImagePickerController, context _: Context) {}

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    final class Coordinator: NSObject, UIImagePickerControllerDelegate, UINavigationControllerDelegate {
        private let parent: MobileCameraPicker

        init(_ parent: MobileCameraPicker) { self.parent = parent }

        func imagePickerController(
            _: UIImagePickerController,
            didFinishPickingMediaWithInfo info: [UIImagePickerController.InfoKey: Any]
        ) {
            if let image = info[.originalImage] as? UIImage { parent.onPhoto(image) }
            parent.dismiss()
        }

        func imagePickerControllerDidCancel(_: UIImagePickerController) { parent.dismiss() }
    }
}
#endif
