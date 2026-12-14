import CoreGraphics
import Foundation
import ImageIO
import Intents
import UserNotifications
import XCTest
@testable import PlainpostNotificationAvatar

/// The sender photo every new-mail notification shows (the iPhone's extension, the iPhone's and
/// the Mac's own alerts): one monogram, one cache, one intent, for both apps.
final class SenderMonogramTests: XCTestCase {
    func testInitialsBrandAndHueAreTheMailListsOwn() {
        let ada = SenderMonogram(sender: "Ada Lovelace <ada@example.com>")
        XCTAssertEqual(ada.address, "ada@example.com")
        XCTAssertEqual(ada.initials, "AD", "no display name: the humanized local part")
        XCTAssertEqual(SenderMonogram(sender: "ada@example.com", displayName: "Ada Lovelace").initials, "AL")
        XCTAssertEqual(SenderMonogram(sender: "noreply@github.com").brand, .github)
        XCTAssertEqual(SenderMonogram(sender: "noreply@notifications.homegate.ch").displayName, "Homegate")
        XCTAssertEqual(
            SenderMonogram(sender: "Priya@Northwind.example").paletteIndex,
            SenderMonogram(sender: "priya@northwind.example").paletteIndex,
            "an address keeps its hue whatever its case"
        )
        XCTAssertEqual(SenderMonogram(sender: "x@github.com").colors.light, 0x4B5563, "a brand keeps its colours")
        let plain = SenderMonogram(sender: "sam@northwind.example")
        XCTAssertEqual(plain.colors.light, SenderMonogram.palettes[plain.paletteIndex].light)
    }
}

final class SenderAvatarImageTests: XCTestCase {
    func testTheMonogramIsAGradientDiscInTheSendersColours() throws {
        let monogram = SenderMonogram(sender: "ada@example.com", displayName: "Ada Lovelace")
        let png = try XCTUnwrap(SenderAvatarImage.monogramPNG(monogram))
        let image = try decode(png)
        XCTAssertEqual(image.width, SenderAvatarImage.pixelSize)
        XCTAssertEqual(image.height, SenderAvatarImage.pixelSize)
        let pixels = try rgba(image)
        XCTAssertEqual(pixels.pixel(0, 0).a, 0, "outside the disc is clear")
        // Just inside the disc's top-left edge the gradient is near the lighter colour.
        let light = monogram.colors.light
        let sample = pixels.pixel(30, 30)
        XCTAssertEqual(sample.a, 255)
        XCTAssertEqual(Double(sample.r), Double((light >> 16) & 0xFF), accuracy: 40)
        XCTAssertEqual(Double(sample.g), Double((light >> 8) & 0xFF), accuracy: 40)
        // The centre carries white letters.
        let lettersAreWhite = (40..<80).contains { y in (40..<80).contains { x in
            let p = pixels.pixel(x, y); return p.r > 240 && p.g > 240 && p.b > 240
        } }
        XCTAssertTrue(lettersAreWhite, "the initials are drawn")
    }

    func testABrandIsDrawnAsItsGlyph() throws {
        let png = try XCTUnwrap(SenderAvatarImage.monogramPNG(SenderMonogram(sender: "noreply@github.com")))
        XCTAssertEqual(try decode(png).width, SenderAvatarImage.pixelSize)
    }

    func testAPhotoIsCroppedToTheSquareAndScaledDown() throws {
        let source = try XCTUnwrap(makeJPEG(width: 300, height: 200))
        let photo = try XCTUnwrap(SenderAvatarImage.normalized(source, opaque: true))
        let image = try decode(photo)
        XCTAssertEqual(image.width, SenderAvatarImage.pixelSize)
        XCTAssertEqual(image.height, SenderAvatarImage.pixelSize)
        XCTAssertEqual(try type(photo), "public.jpeg")
        let icon = try XCTUnwrap(SenderAvatarImage.normalized(source, opaque: false))
        XCTAssertEqual(try type(icon), "public.png", "a site icon keeps its transparency")
        XCTAssertNil(SenderAvatarImage.normalized(Data("not an image".utf8), opaque: true))
    }
}

final class NotificationAvatarCacheTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("avatar-cache-\(UUID().uuidString)", isDirectory: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: directory)
    }

    func testAContactPhotoWinsOverTheDomainsSiteIconAndKeysIgnoreCase() throws {
        let cache = NotificationAvatarCache(directory: directory)
        let photo = try XCTUnwrap(makeJPEG(width: 64, height: 64, red: 255))
        let icon = try XCTUnwrap(makeJPEG(width: 32, height: 32, red: 0))
        cache.storeSiteIcon(icon, forSender: "news@example.com")
        cache.syncContactPhotos([.init(address: "Ada@Example.com", imageData: photo)])

        let adas = try XCTUnwrap(cache.avatar(forSender: "Ada Lovelace <ada@EXAMPLE.com>"))
        XCTAssertEqual(try type(adas), "public.jpeg", "Ada's contact photo")
        let colleague = try XCTUnwrap(cache.avatar(forSender: "bob@example.com"))
        XCTAssertEqual(try type(colleague), "public.png", "Bob has no photo: the domain's site icon")
        XCTAssertNil(cache.avatar(forSender: "bob@example.com", includeSiteIcons: false), "Load Site Icons off")
        XCTAssertNotNil(cache.avatar(forSender: "ada@example.com", includeSiteIcons: false))
        XCTAssertNil(cache.avatar(forSender: "someone@elsewhere.example"))
        XCTAssertNil(cache.avatar(forSender: "not an address"))
    }

    func testFilesAreNamedByDigestNeverByAddress() throws {
        let cache = NotificationAvatarCache(directory: directory)
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: try XCTUnwrap(makeJPEG(width: 40, height: 40)))])
        cache.storeSiteIcon(try XCTUnwrap(makeJPEG(width: 16, height: 16)), forSender: "news@example.com")
        let names = try FileManager.default.contentsOfDirectory(atPath: directory.path).joined(separator: " ")
        XCTAssertFalse(names.contains("ada"))
        XCTAssertFalse(names.contains("example"))
        let manifest = try String(contentsOf: directory.appendingPathComponent("contacts.json"), encoding: .utf8)
        XCTAssertFalse(manifest.contains("ada"), "the manifest is keyed by digest too")
    }

    func testSyncingContactsRemovesOnesNoLongerThereAndNoAccessRemovesAll() throws {
        let cache = NotificationAvatarCache(directory: directory)
        let photo = try XCTUnwrap(makeJPEG(width: 40, height: 40))
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: photo), .init(address: "bob@example.com", imageData: photo)])
        cache.storeSiteIcon(photo, forSender: "x@icons.example")
        cache.syncContactPhotos([.init(address: "bob@example.com", imageData: photo)])
        XCTAssertNil(cache.avatar(forSender: "ada@example.com", includeSiteIcons: false))
        XCTAssertNotNil(cache.avatar(forSender: "bob@example.com", includeSiteIcons: false))

        cache.syncContactPhotos([])
        XCTAssertNil(cache.avatar(forSender: "bob@example.com", includeSiteIcons: false))
        XCTAssertNotNil(cache.avatar(forSender: "x@icons.example"), "site icons stay")
        cache.removeSiteIcons()
        XCTAssertNil(cache.avatar(forSender: "x@icons.example"))
    }

    func testAChangedContactPhotoIsRewrittenAnUnchangedOneIsNot() throws {
        let cache = NotificationAvatarCache(directory: directory)
        let first = try XCTUnwrap(makeJPEG(width: 40, height: 40, red: 255))
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: first)])
        let written = try XCTUnwrap(cache.avatar(forSender: "ada@example.com"))
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: first)])
        XCTAssertEqual(cache.avatar(forSender: "ada@example.com"), written)
        let second = try XCTUnwrap(makeJPEG(width: 40, height: 40, red: 0))
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: second)])
        XCTAssertNotEqual(cache.avatar(forSender: "ada@example.com"), written)
    }

    func testTheLeastRecentlyUsedEntryGoesFirst() throws {
        let clock = TestClock()
        let cache = NotificationAvatarCache(directory: directory, maxEntries: 2, clock: { clock.tick() })
        let icon = try XCTUnwrap(makeJPEG(width: 16, height: 16))
        cache.storeSiteIcon(icon, forSender: "a@one.example")
        cache.storeSiteIcon(icon, forSender: "b@two.example")
        XCTAssertNotNil(cache.avatar(forSender: "a@one.example"), "reading one.example makes two.example the oldest")
        cache.storeSiteIcon(icon, forSender: "c@three.example")
        XCTAssertNotNil(cache.avatar(forSender: "a@one.example"))
        XCTAssertNil(cache.avatar(forSender: "b@two.example"))
        XCTAssertNotNil(cache.avatar(forSender: "c@three.example"))
    }

    func testTheCacheStaysWithinItsBytes() throws {
        let photo = try XCTUnwrap(makeJPEG(width: 200, height: 200))
        let entry = try XCTUnwrap(SenderAvatarImage.normalized(photo, opaque: false)).count
        let cache = NotificationAvatarCache(directory: directory, maxBytes: entry * 3 + entry / 2)
        for index in 0..<6 { cache.storeSiteIcon(photo, forSender: "x@site\(index).example") }
        let names = try FileManager.default.contentsOfDirectory(atPath: directory.path).filter { $0.hasSuffix(".img") }
        XCTAssertEqual(names.count, 3)
    }

    func testContactsLeaveRoomForSiteIcons() throws {
        let cache = NotificationAvatarCache(directory: directory, maxEntries: 4)
        let photo = try XCTUnwrap(makeJPEG(width: 16, height: 16))
        cache.syncContactPhotos((0..<10).map { .init(address: "p\($0)@example.com", imageData: photo) })
        let contacts = (0..<10).filter { cache.avatar(forSender: "p\($0)@example.com", includeSiteIcons: false) != nil }
        XCTAssertEqual(contacts, [0, 1, 2], "three quarters of the entries, in the order given")
    }

    /// The extension can't read the app's settings: Load Site Icons off, mirrored here, keeps
    /// every reader from site icons, whatever it asks for.
    func testSiteIconsOffInTheCacheHoldsForEveryReader() throws {
        let cache = NotificationAvatarCache(directory: directory)
        let icon = try XCTUnwrap(makeJPEG(width: 16, height: 16))
        cache.storeSiteIcon(icon, forSender: "x@one.example")
        cache.syncContactPhotos([.init(address: "ada@one.example", imageData: icon)])
        XCTAssertTrue(cache.siteIconsEnabled)

        cache.setSiteIconsEnabled(false)
        XCTAssertNil(cache.avatar(forSender: "x@one.example", includeSiteIcons: true))
        XCTAssertNotNil(cache.avatar(forSender: "ada@one.example"), "contact photos aren't site icons")
        XCTAssertFalse(NotificationAvatarCache(directory: directory).siteIconsEnabled, "another process sees it")
        cache.storeSiteIcon(icon, forSender: "x@one.example")
        cache.setSiteIconsEnabled(true)
        XCTAssertNil(cache.avatar(forSender: "x@one.example"), "nothing was written while off")
        cache.storeSiteIcon(icon, forSender: "x@one.example")
        XCTAssertNotNil(cache.avatar(forSender: "x@one.example"))
    }

    func testRemoveAllEmptiesTheCache() throws {
        let cache = NotificationAvatarCache(directory: directory)
        cache.storeSiteIcon(try XCTUnwrap(makeJPEG(width: 16, height: 16)), forSender: "x@one.example")
        cache.removeAll()
        XCTAssertNil(cache.avatar(forSender: "x@one.example"))
    }
}

final class CommunicationNotificationTests: XCTestCase {
    func testTheSendersPhotoIsTheCachedOneElseTheMonogram() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("avatar-sender-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let cache = NotificationAvatarCache(directory: directory)
        cache.syncContactPhotos([.init(address: "ada@example.com", imageData: try XCTUnwrap(makeJPEG(width: 40, height: 40)))])

        let ada = NotificationSender(name: "Ada Lovelace", address: "ada@example.com").withAvatar(from: cache, includeSiteIcons: true)
        XCTAssertEqual(ada.imageData, cache.avatar(forSender: "ada@example.com"))
        let bob = NotificationSender(name: "Bob Stone", address: "bob@example.com").withAvatar(from: cache, includeSiteIcons: true)
        XCTAssertEqual(bob.imageData, SenderAvatarImage.monogramPNG(SenderMonogram(sender: "bob@example.com", displayName: "Bob Stone")))
        let uncached = NotificationSender(name: "Bob Stone", address: "bob@example.com").withAvatar(from: nil, includeSiteIcons: true)
        XCTAssertEqual(uncached.imageData, bob.imageData, "no cache (the extension without its App Group): the monogram")
    }

    /// Without the Communication Notifications entitlement the content goes unchanged and
    /// nothing is donated to the system's suggestions (the update and donation are skipped).
    func testWithoutTheEntitlementTheContentGoesAsItWasAndNothingIsDonated() async throws {
#if os(macOS)
        XCTAssertFalse(CommunicationNotification.isEntitled, "a test process isn't signed with it")
#endif
        let content = UNMutableNotificationContent()
        content.title = "Ada Lovelace"
        let sender = NotificationSender(name: "Ada Lovelace", address: "ada@example.com")
        let updated = await CommunicationNotification.updating(content, sender: sender, conversationIdentifier: nil, entitled: false)
        XCTAssertTrue(updated === content)
        let delivered = expectation(description: "completion")
        let original = ObjectIdentifier(content)
        CommunicationNotification.update(content, sender: sender, conversationIdentifier: nil, entitled: false) { result in
            XCTAssertEqual(ObjectIdentifier(result), original)
            delivered.fulfill()
        }
        await fulfillment(of: [delivered], timeout: 5)
    }

    func testTheIntentNamesTheSenderWithItsPhotoAndNoMailText() throws {
        let image = try XCTUnwrap(SenderAvatarImage.monogramPNG(SenderMonogram(sender: "ada@example.com")))
        let intent = CommunicationNotification.intent(
            for: NotificationSender(name: "Ada Lovelace", address: "ada@example.com", imageData: image),
            conversationIdentifier: "plainpost-mail-abc"
        )
        let sender = try XCTUnwrap(intent.sender)
        XCTAssertEqual(sender.displayName, "Ada Lovelace")
        XCTAssertEqual(sender.personHandle?.value, "ada@example.com")
        XCTAssertEqual(sender.personHandle?.type, .emailAddress)
        XCTAssertNotNil(sender.image)
#if !os(macOS)
        XCTAssertNotNil(intent.image(forParameterNamed: \.sender))
#endif
        XCTAssertEqual(intent.conversationIdentifier, "plainpost-mail-abc")
        XCTAssertNil(intent.content, "no subject or preview is donated to the system")
        XCTAssertNil(intent.recipients)
    }
}

// MARK: Helpers

private final class TestClock: @unchecked Sendable {
    private var now = Date(timeIntervalSince1970: 1_800_000_000)
    private let lock = NSLock()
    func tick() -> Date { lock.withLock { now.addTimeInterval(10); return now } }
}

private struct RGBA { let r: UInt8; let g: UInt8; let b: UInt8; let a: UInt8 }

private struct Pixels {
    let bytes: [UInt8]
    let width: Int
    func pixel(_ x: Int, _ y: Int) -> RGBA {
        let i = (y * width + x) * 4
        return RGBA(r: bytes[i], g: bytes[i + 1], b: bytes[i + 2], a: bytes[i + 3])
    }
}

private func decode(_ data: Data) throws -> CGImage {
    let source = try XCTUnwrap(CGImageSourceCreateWithData(data as CFData, nil))
    return try XCTUnwrap(CGImageSourceCreateImageAtIndex(source, 0, nil))
}

private func type(_ data: Data) throws -> String {
    let source = try XCTUnwrap(CGImageSourceCreateWithData(data as CFData, nil))
    return try XCTUnwrap(CGImageSourceGetType(source)) as String
}

/// Top row first, un-premultiplied enough for opaque pixels.
private func rgba(_ image: CGImage) throws -> Pixels {
    let width = image.width, height = image.height
    var bytes = [UInt8](repeating: 0, count: width * height * 4)
    let context = try XCTUnwrap(CGContext(
        data: &bytes, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
        space: CGColorSpace(name: CGColorSpace.sRGB)!, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
    ))
    context.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))
    return Pixels(bytes: bytes, width: width)
}

private func makeJPEG(width: Int, height: Int, red: CGFloat = 128) -> Data? {
    guard let context = CGContext(
        data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0,
        space: CGColorSpace(name: CGColorSpace.sRGB)!, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
    ) else { return nil }
    context.setFillColor(CGColor(srgbRed: red / 255, green: 0.4, blue: 0.6, alpha: 1))
    context.fill(CGRect(x: 0, y: 0, width: width, height: height))
    guard let image = context.makeImage() else { return nil }
    let data = NSMutableData()
    guard let destination = CGImageDestinationCreateWithData(data, "public.jpeg" as CFString, 1, nil) else { return nil }
    CGImageDestinationAddImage(destination, image, nil)
    return CGImageDestinationFinalize(destination) ? data as Data : nil
}
