import XCTest
@testable import PlainpostCore

final class FreeMailDomainsTests: XCTestCase {
    func testBigFreeMailProvidersAreListedInAnyCase() {
        for domain in ["gmail.com", "Outlook.com", "ICLOUD.com", "yahoo.com", "@hotmail.com"] {
            XCTAssertTrue(FreeMailDomains.contains(domain), domain)
        }
    }

    func testCompanyDomainsAreNot() {
        XCTAssertFalse(FreeMailDomains.contains("northwind.example"))
        XCTAssertFalse(FreeMailDomains.contains("mail.google.com"), "only the exact provider domains")
        XCTAssertFalse(FreeMailDomains.contains(""))
    }
}
