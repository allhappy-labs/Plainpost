import PlainpostCalendarPresentation
import XCTest

final class PersonalMeetingLinkTests: XCTestCase {
    func testAcceptsAnyServicesRoom() {
        for link in [
            "https://zoom.us/j/123", "https://acme.zoom.us/my/sam", "https://us02web.zoom.us/j/9?pwd=x", "https://zoomgov.com/j/1",
            "https://meet.google.com/abc-defg-hij", "https://teams.microsoft.com/l/meetup-join/19%3ameeting%40thread.v2/0",
            "https://acme.webex.com/meet/sam", "https://whereby.com/sam", "http://meet.jit.si/Sam", "  https://ZOOM.us/j/1\n",
            "https://meet.example.com", "https://zoom.us.example.com/j/1",
        ] {
            XCTAssertNotNil(PersonalMeetingLink.validated(link), link)
        }
    }

    func testRefusesWhatIsNoLinkToARoom() {
        for link in [
            "ftp://zoom.us/j/1", "zoom.us/j/1", "", "not a url", "mailto:sam@example.com", "javascript:alert(1)",
            "https://zoom.us@evil.com/j/1", "https://user:pw@zoom.us/j/1", "https://zoom.us:8443/j/1",
            "https://%7A%6F%6F%6D.us/j/1", "https://ac_me.zoom.us/j/1", "https://a..zoom.us/j/1", "https:///j/1",
            "https://zoom.us/%FF",
        ] {
            XCTAssertNil(PersonalMeetingLink.validated(link), link)
        }
    }

    func testHostNamesTheService() {
        XCTAssertEqual(PersonalMeetingLink.host("https://us02web.zoom.us/j/1"), "us02web.zoom.us")
        XCTAssertEqual(PersonalMeetingLink.host("https://www.Whereby.com/sam"), "whereby.com")
        XCTAssertNil(PersonalMeetingLink.host("zoom.us/j/1"))
    }
}
