import XCTest

final class SharedCorePortabilityTests: XCTestCase {
    func testPackageDeclaresIOSPlatform() throws {
        let package = try String(contentsOfFile: "\(Self.repositoryRoot)/Package.swift", encoding: .utf8)

        XCTAssertTrue(package.contains(".iOS("))
    }

    func testSharedModulesAvoidAppleUIAndSecurity() throws {
        let sharedModulePaths = [
            "Sources/PlainpostCore",
            "Sources/PlainpostAI",
            "Sources/PlainpostDB"
        ]
        let forbiddenUIImports = [
            "import AppKit",
            "import UIKit",
            "import SwiftUI"
        ]

        for modulePath in sharedModulePaths {
            let root = "\(Self.repositoryRoot)/\(modulePath)"
            let files = try FileManager.default.subpathsOfDirectory(atPath: root)
                .filter { $0.hasSuffix(".swift") }
            for file in files {
                let path = "\(root)/\(file)"
                let contents = try String(contentsOfFile: path, encoding: .utf8)
                for forbiddenImport in forbiddenUIImports {
                    XCTAssertFalse(contents.contains(forbiddenImport), "\(modulePath)/\(file) imports \(forbiddenImport)")
                }
                // The mail transports (and their certificate trust) run in the Go core:
                // no shared source file needs Security.
                XCTAssertFalse(contents.contains("import Security"), "\(modulePath)/\(file) imports Security")
            }
        }
    }

    private static var repositoryRoot: String {
        String(URL(fileURLWithPath: #filePath).pathComponents.dropLast(3).joined(separator: "/"))
    }
}
