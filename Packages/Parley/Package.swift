// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "Parley",
    platforms: [.macOS(.v26), .iOS(.v26)],
    products: [
        .library(name: "ParleyCore", targets: ["ParleyCore"]),
        .library(name: "Parley", targets: ["Parley"]),
    ],
    dependencies: [
        .package(url: "https://github.com/LiYanan2004/MarkdownView.git", exact: "3.0.0", traits: []),
    ],
    targets: [
        .target(name: "ParleyCore"),
        .target(
            name: "Parley",
            dependencies: ["ParleyCore", .product(name: "MarkdownView", package: "MarkdownView")]
        ),
        .testTarget(name: "ParleyCoreTests", dependencies: ["ParleyCore"]),
        .testTarget(name: "ParleyTests", dependencies: ["Parley"]),
    ]
)

// A file sees a type's members only from modules it imports itself (SE-0444), so MarkdownView's
// View extensions stay out of files (and clients) that don't import it.
for target in package.targets {
    target.swiftSettings = (target.swiftSettings ?? []) + [.enableUpcomingFeature("MemberImportVisibility")]
}
