import PlainpostCalendarPresentation
import XCTest

final class ZoomMeetingLinkTests: XCTestCase {
    func testAcceptsZoomAndZoomGovHosts() {
        for link in [
            "https://zoom.us/j/123", "https://acme.zoom.us/my/sam", "https://us02web.zoom.us/j/9?pwd=x",
            "https://zoomgov.com/j/1", "https://agency.zoomgov.com/j/1", "  https://ZOOM.us/j/1\n",
        ] {
            XCTAssertNotNil(ZoomMeetingLink.validated(link), link)
        }
    }

    func testRejectsHTTPOtherHostsAndBarePaths() {
        for link in [
            "http://zoom.us/j/1", "https://zoom.us", "https://zoom.us/", "https://acme.zoom.us/",
            "https://zoom.us.evil.com/j/1", "https://evilzoom.us/j/1", "https://notzoomgov.com/j/1",
            "https://zoom.us@evil.com/j/1", "https://user:pw@zoom.us/j/1", "zoom.us/j/1", "", "not a url",
            "https://zoom.us:8443/j/1", "https://%7A%6F%6F%6D.us/j/1", "https://acme%2Eevil.zoom.us/j/1", "https://ac_me.zoom.us/j/1",
            "https://a..zoom.us/j/1",
        ] {
            XCTAssertNil(ZoomMeetingLink.validated(link), link)
        }
    }
}
