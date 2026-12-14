@testable import PlainpostAgent
import XCTest

final class AgentJSONTests: XCTestCase {
    func testParsesAndPrintsCompactSortedJSON() throws {
        let json = try AgentJSON.parse(#"{"b":[1,true,null],"a":"x","n":2.5}"#)
        XCTAssertEqual(json["a"]?.string, "x")
        XCTAssertEqual(json["b"]?.array?.count, 3)
        XCTAssertEqual(json.compactString, #"{"a":"x","b":[1,true,null],"n":2.5}"#)
    }

    func testIntegersPrintWithoutDecimals() {
        let json: AgentJSON = ["count": 6]
        XCTAssertEqual(json.compactString, #"{"count":6}"#)
        XCTAssertEqual(json["count"]?.int, 6)
    }

    func testRejectsMalformedJSON() {
        XCTAssertThrowsError(try AgentJSON.parse("{not json"))
    }

    func testMessagesRoundTripThroughCodable() throws {
        let messages: [AgentMessage] = [
            .system("s"), .user("u"),
            .assistant(text: "", toolCalls: [AgentToolCall(id: "c1", name: "search_mail", argumentsJSON: "{}")]),
            .tool(callID: "c1", name: "search_mail", content: "{}"),
        ]
        XCTAssertEqual(try JSONDecoder().decode([AgentMessage].self, from: JSONEncoder().encode(messages)), messages)
    }
}
