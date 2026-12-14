import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

final class NodeSyncMailModeCodecTests: XCTestCase {
    func testGoogleTokenImportRequestIsCanonicalAndRedacted() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let request = try NodeSyncGoogleTokenImportRequest(
            expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, refreshToken: "1//refresh-secret")
        let wire = try NodeSyncMailModeCodec.encodeGoogleTokenImportRequest(request)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self),
            #"{"expectedProviderIdentity":"ada@example.test","kind":"node-sync.google-token-import-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","refreshToken":"1//refresh-secret"}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeGoogleTokenImportRequest(wire), request)
        XCTAssertFalse(String(describing: request).contains("refresh-secret"))
        XCTAssertFalse(String(reflecting: request).contains("refresh-secret"))
    }

    func testGoogleAuthorizeRequestIsCanonicalAndRedacted() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let verifier = "verifier-secret-" + String(repeating: "v", count: 30)
        let request = try NodeSyncGoogleAuthorizeRequest(
            authorizationCode: "4/code-secret", codeVerifier: verifier, expectedProviderIdentity: "ada@example.test",
            logicalMailboxID: logical, redirectURI: "http://127.0.0.1:49152/oauth/mail/google")
        let wire = try NodeSyncMailModeCodec.encodeGoogleAuthorizeRequest(request)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self),
            #"{"authorizationCode":"4/code-secret","codeVerifier":"verifier-secret-vvvvvvvvvvvvvvvvvvvvvvvvvvvvvv","expectedProviderIdentity":"ada@example.test","kind":"node-sync.google-authorize-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","redirectURI":"http://127.0.0.1:49152/oauth/mail/google"}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeGoogleAuthorizeRequest(wire), request)
        for text in [String(describing: request), String(reflecting: request), "\(request)", String(describing: Mirror(reflecting: request).children.map(\.value))] {
            for secret in ["code-secret", "verifier-secret", "ada@example.test", "49152"] {
                XCTAssertFalse(text.contains(secret), text)
            }
        }
        XCTAssertTrue(Mirror(reflecting: request).children.isEmpty)
    }

    func testGoogleAuthorizeRequestAcceptsOnlyLoopbackRedirectsAndPKCEVerifiers() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let verifier = String(repeating: "v", count: 43)
        func request(code: String = "4/code", verifier: String = verifier, redirect: String) throws -> NodeSyncGoogleAuthorizeRequest {
            try NodeSyncGoogleAuthorizeRequest(authorizationCode: code, codeVerifier: verifier, expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, redirectURI: redirect)
        }
        for redirect in ["http://127.0.0.1:1024/", "http://[::1]:65535/oauth/mail/google", "http://127.0.0.1:8080/a/b-c_d.e~f", GmailOAuthAuthorizerRedirect.example] {
            XCTAssertNoThrow(try request(redirect: redirect), redirect)
        }
        for redirect in ["https://127.0.0.1:8080/", "http://localhost:8080/", "http://127.0.0.1:1023/", "http://127.0.0.1:65536/", "http://127.0.0.1:08080/",
                         "http://127.0.0.1:8080", "http://127.0.0.1:8080/?x=1", "http://127.0.0.1:8080/#x", "http://user@127.0.0.1:8080/",
                         "http://127.0.0.1:8080/a%2Fb", "http://[::2]:8080/", "com.plainpost.app:/oauth", "http://127.0.0.1:8080/" + String(repeating: "x", count: 2027)] {
            XCTAssertThrowsError(try request(redirect: redirect), redirect)
        }
        XCTAssertNoThrow(try request(redirect: "http://127.0.0.1:8080/" + String(repeating: "x", count: 2026)))
        for bad in [String(repeating: "v", count: 42), String(repeating: "v", count: 129), String(repeating: "v", count: 42) + "+"] {
            XCTAssertThrowsError(try request(verifier: bad, redirect: "http://127.0.0.1:8080/"), bad)
        }
        XCTAssertNoThrow(try request(verifier: "-._~" + String(repeating: "v", count: 124), redirect: "http://127.0.0.1:8080/"))
        for code in ["", "a\rb", "a\nb", "a\u{0}b", String(repeating: "x", count: 4097)] {
            XCTAssertThrowsError(try request(code: code, redirect: "http://127.0.0.1:8080/"))
        }
        XCTAssertNoThrow(try request(code: String(repeating: "x", count: 4096), redirect: "http://127.0.0.1:8080/"))
    }

    func testGoogleProviderCapabilitiesIsItsOwnClosedFamily() throws {
        for value in [true, false] {
            let capabilities = NodeSyncGoogleProviderCapabilities(googleAuthorize: value)
            let wire = try NodeSyncMailModeCodec.encodeGoogleProviderCapabilities(capabilities)
            XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"googleAuthorize":\#(value),"kind":"node-sync.google-provider-capabilities.v1"}"#)
            XCTAssertEqual(try NodeSyncMailModeCodec.decodeGoogleProviderCapabilities(wire), capabilities)
        }
        XCTAssertEqual(NodeSyncGoogleProviderCapabilities.unavailable, NodeSyncGoogleProviderCapabilities(googleAuthorize: false))
        // The client ID is published only by the calendar Google availability: a member of
        // that name here is one this reader doesn't know, and is set aside.
        XCTAssertEqual(
            try NodeSyncMailModeCodec.decodeGoogleProviderCapabilities(Data(#"{"clientID":"desktop","googleAuthorize":true,"kind":"node-sync.google-provider-capabilities.v1"}"#.utf8)),
            NodeSyncGoogleProviderCapabilities(googleAuthorize: true)
        )
        // The flag doesn't live in node-sync.mail-capabilities.v1: there it is set aside too.
        let extended = Data(#"{"googleAuthorize":true,"googleImport":true,"imapImport":true,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"1"}"#.utf8)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailCapabilities(extended), NodeSyncMailCapabilities(googleImport: true, imapImport: true, mirrorCoordinates: true, multiAccount: true))
    }

    func testGoogleAuthorizeIsSingleDispatchAndOldNodesLackTheCapability() async throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let url = try XCTUnwrap(URL(string: "https://node.example.ts.net/v1/mail"))
        let unavailable = NodeHTTPResponse(statusCode: 503, url: url, headers: [:], body: Data())
        let imported = try NodeSyncMailModeCodec.encodeProviderImportResult(NodeSyncProviderImportResult(assignments: [], logicalMailboxID: logical, providerIdentity: "ada@example.test", state: .created))
        let request = try NodeSyncGoogleAuthorizeRequest(
            authorizationCode: "4/code-secret", codeVerifier: String(repeating: "v", count: 43), expectedProviderIdentity: "ada@example.test",
            logicalMailboxID: logical, redirectURI: "http://127.0.0.1:49152/oauth/mail/google")

        let failing = RecordingNodeSessionSender(responses: [unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: imported)])
        do {
            _ = try await NodeSyncClient(sender: failing).authorizeGoogleProvider(request)
            XCTFail("unavailable authorization succeeded")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
        let failingRequests = await failing.requests()
        XCTAssertEqual(failingRequests.map(\.path), ["/v1/mail/providers/google/authorize"])
        XCTAssertEqual(failingRequests.map(\.method), ["POST"])

        let succeeding = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: imported)])
        let result = try await NodeSyncClient(sender: succeeding).authorizeGoogleProvider(request)
        XCTAssertEqual(result.state, .created)
        let sent = await succeeding.requests()
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeGoogleAuthorizeRequest(try XCTUnwrap(sent.first).body), request)

        let problem = Data(#"{"category":"unauthorized","kind":"node-sync.problem.v1"}"#.utf8)
        let refused = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 403, url: url, headers: [:], body: problem)])
        do {
            _ = try await NodeSyncClient(sender: refused).authorizeGoogleProvider(request)
            XCTFail("refused authorization succeeded")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unauthorized))
        }

        let capabilities = try NodeSyncMailModeCodec.encodeGoogleProviderCapabilities(NodeSyncGoogleProviderCapabilities(googleAuthorize: true))
        let reads = RecordingNodeSessionSender(responses: [unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: capabilities)])
        let decoded = try await NodeSyncClient(sender: reads).googleProviderCapabilities()
        XCTAssertTrue(decoded.googleAuthorize)
        let readRequests = await reads.requests()
        XCTAssertEqual(readRequests.map(\.path), ["/v1/mail/providers/google/capabilities", "/v1/mail/providers/google/capabilities"])
        XCTAssertEqual(readRequests.map(\.method), ["GET", "GET"])

        // A Node that predates the route answers 404: Google authorization is unavailable.
        let old = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())])
        let oldCapabilities = try await NodeSyncClient(sender: old).googleProviderCapabilities()
        XCTAssertEqual(oldCapabilities, .unavailable)
    }

    func testAccountSnapshotUsesAccountRouteAndExistingPageFamily() async throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let page = try NodeSyncCodec.encodeSnapshotPage(NodeSyncSnapshotPage(messages: [], nextCursor: "", revision: "3"))
        let url = try XCTUnwrap(URL(string: "https://node.example.ts.net/v1/mail/snapshot"))
        let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: page)])
        let result = try await NodeSyncClient(sender: sender).mailSnapshot(
            try NodeSyncAccountSnapshotRequest(after: "", limit: 50, logicalMailboxID: logical))
        XCTAssertEqual(result.revision, "3")
        let requests = await sender.requests()
        XCTAssertEqual(requests.map(\.path), ["/v1/mail/snapshot"])
        XCTAssertTrue(String(decoding: try XCTUnwrap(requests.first).body, as: UTF8.self)
            .contains(#""kind":"node-sync.account-snapshot-request.v1""#))
    }

    func testMirrorCoordinatesRejectUnknownFieldsAndZeroUID() {
        let unknown = Data(#"{"extra":1,"kind":"node-sync.mirror-coordinates-result.v1","records":[]}"#.utf8)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMirrorCoordinatesResult(unknown))
        let zero = Data(#"{"kind":"node-sync.mirror-coordinates-result.v1","records":[{"memberships":[{"flags":[],"logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","mailboxPath":"INBOX","uid":"0","uidValidity":"7"}],"messageID":"m1","rfcMessageID":null}]}"#.utf8)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMirrorCoordinatesResult(zero))
    }

    func testIMAPProviderImportRequestIsCanonicalAndRedacted() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let request = try NodeSyncIMAPProviderImportRequest(
            expectedProviderIdentity: "grace@example.test",
            imap: NodeSyncMailEndpoint(host: "imap.example.test", port: 993, security: "implicit_tls"),
            logicalMailboxID: logical,
            password: "app-password-secret",
            roles: NodeSyncMailboxRolePaths(archive: nil, drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"),
            smtp: NodeSyncMailEndpoint(host: "smtp.example.test", port: 587, security: "starttls"),
            username: "grace-login")
        let wire = try NodeSyncMailModeCodec.encodeIMAPProviderImportRequest(request)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self),
            #"{"expectedProviderIdentity":"grace@example.test","imap":{"host":"imap.example.test","port":"993","security":"implicit_tls"},"kind":"node-sync.imap-provider-import-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","password":"app-password-secret","roles":{"drafts":"Drafts","inbox":"INBOX","sent":"Sent","trash":"Trash"},"smtp":{"host":"smtp.example.test","port":"587","security":"starttls"},"username":"grace-login"}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeIMAPProviderImportRequest(wire), request)
        for text in [String(describing: request), String(reflecting: request), "\(request)", String(describing: Mirror(reflecting: request).children.map(\.value))] {
            XCTAssertFalse(text.contains("app-password-secret"), text)
        }
        XCTAssertTrue(Mirror(reflecting: request).children.isEmpty)
        let google = try NodeSyncGoogleTokenImportRequest(expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, refreshToken: "1//refresh-secret")
        XCTAssertTrue(Mirror(reflecting: google).children.isEmpty)
    }

    func testCredentialAndIdentityValidation() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        for token in ["", "a\rb", "a\nb", "a\u{0}b", String(repeating: "x", count: 16_385)] {
            XCTAssertThrowsError(try NodeSyncGoogleTokenImportRequest(expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, refreshToken: token))
        }
        XCTAssertNoThrow(try NodeSyncGoogleTokenImportRequest(expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, refreshToken: String(repeating: "x", count: 16_384)))
        for identity in ["Ada@example.test", "ada", "ada@", "@example.test", "a@b@c", "ada @example.test", String(repeating: "a", count: 309) + "@example.test"] {
            XCTAssertThrowsError(try NodeSyncProviderRemoveRequest(expectedProviderIdentity: identity, logicalMailboxID: logical), identity)
        }
        XCTAssertNoThrow(try NodeSyncProviderRemoveRequest(expectedProviderIdentity: String(repeating: "a", count: 307) + "@example.test", logicalMailboxID: logical))
        XCTAssertThrowsError(try NodeSyncMailEndpoint(host: "imap.example.test", port: 0, security: "implicit_tls"))
        XCTAssertThrowsError(try NodeSyncMailEndpoint(host: "imap.example.test", port: 993, security: "tls"))
        XCTAssertThrowsError(try NodeSyncMailboxRolePaths(archive: "INBOX", drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"))
    }

    func testMailCapabilitiesRequireVersionOne() throws {
        let capabilities = NodeSyncMailCapabilities(googleImport: true, imapImport: true, mirrorCoordinates: true, multiAccount: true)
        let wire = try NodeSyncMailModeCodec.encodeMailCapabilities(capabilities)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"googleImport":true,"imapImport":true,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"1"}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailCapabilities(wire), capabilities)
        let future = Data(String(decoding: wire, as: UTF8.self).replacingOccurrences(of: #""version":"1""#, with: #""version":"2""#).utf8)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailCapabilities(future))
    }

    func testMailCapabilitiesCarryTheMailboxLimit() throws {
        let capped = NodeSyncMailCapabilities(googleImport: false, imapImport: true, mirrorCoordinates: true, multiAccount: true, mailboxLimit: 10)
        let wire = try NodeSyncMailModeCodec.encodeMailCapabilities(capped)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"googleImport":false,"imapImport":true,"kind":"node-sync.mail-capabilities.v1","mailboxLimit":10,"mirrorCoordinates":true,"multiAccount":true,"version":"1"}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailCapabilities(wire), capped)
        XCTAssertNil(try NodeSyncMailModeCodec.decodeMailCapabilities(NodeSyncMailModeCodec.encodeMailCapabilities(
            NodeSyncMailCapabilities(googleImport: false, imapImport: true, mirrorCoordinates: true, multiAccount: true))).mailboxLimit)
        for bad in ["0", "201", "-1", "\"10\""] {
            let text = String(decoding: wire, as: UTF8.self).replacingOccurrences(of: #""mailboxLimit":10"#, with: #""mailboxLimit":"# + bad)
            XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailCapabilities(Data(text.utf8)), bad)
        }
    }

    func testMailAccountsRequireExactlyOnePrimaryAndOwnAssignments() throws {
        let ada = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let grace = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 8, count: 32)))
        let inbox = try NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: grace, mailboxHandle: "handle-1", role: "inbox", authorityEpoch: "2")
        let first = try NodeSyncMailAccount(assignments: [], logicalMailboxID: ada, primary: true, providerIdentity: "ada@example.test", providerKind: "gmail", state: .ready)
        let second = try NodeSyncMailAccount(assignments: [inbox], logicalMailboxID: grace, primary: false, providerIdentity: "grace@example.test", providerKind: "generic", state: .authenticationRequired)
        let result = try NodeSyncMailAccountsResult(accounts: [first, second], primaryState: .available)
        XCTAssertEqual(result.primaryAccount, first)
        let wire = try NodeSyncMailModeCodec.encodeMailAccountsResult(result)
        XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains(#""state":"authentication_required""#))
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailAccountsResult(wire), result)
        XCTAssertNoThrow(try NodeSyncMailAccountsResult(accounts: [], primaryState: .none))
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [], primaryState: .available))
        let notPrimary = try NodeSyncMailAccount(assignments: [], logicalMailboxID: ada, primary: false, providerIdentity: "ada@example.test", providerKind: "gmail", state: .ready)
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [notPrimary, second], primaryState: .available))
        let unavailable = try NodeSyncMailAccountsResult(accounts: [second], primaryState: .unavailable)
        XCTAssertNil(unavailable.primaryAccount)
        XCTAssertTrue(String(decoding: try NodeSyncMailModeCodec.encodeMailAccountsResult(unavailable), as: UTF8.self).contains(#""primaryState":"unavailable""#))
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [first], primaryState: .unavailable))
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [second], primaryState: .none))
        let otherPrimary = try NodeSyncMailAccount(assignments: [inbox], logicalMailboxID: grace, primary: true, providerIdentity: "grace@example.test", providerKind: "generic", state: .ready)
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [first, otherPrimary], primaryState: .available))
        XCTAssertThrowsError(try NodeSyncMailAccountsResult(accounts: [first, first], primaryState: .available))
        XCTAssertThrowsError(try NodeSyncMailAccount(assignments: [inbox], logicalMailboxID: ada, primary: true, providerIdentity: "ada@example.test", providerKind: "gmail", state: .ready))
        XCTAssertThrowsError(try NodeSyncMailAccount(assignments: [], logicalMailboxID: ada, primary: true, providerIdentity: "ada@example.test", providerKind: "exchange", state: .ready))
    }

    func testMirrorCoordinatesRequestBoundsAndOrdering() throws {
        XCTAssertThrowsError(try NodeSyncMirrorCoordinatesRequest(messageIDs: []))
        XCTAssertThrowsError(try NodeSyncMirrorCoordinatesRequest(messageIDs: ["m2", "m1"]))
        XCTAssertThrowsError(try NodeSyncMirrorCoordinatesRequest(messageIDs: ["m1", "m1"]))
        let twoHundred = (0..<200).map { String(format: "m%03d", $0) }
        XCTAssertNoThrow(try NodeSyncMirrorCoordinatesRequest(messageIDs: twoHundred))
        XCTAssertThrowsError(try NodeSyncMirrorCoordinatesRequest(messageIDs: (0..<201).map { String(format: "m%03d", $0) }))
        let request = try NodeSyncMirrorCoordinatesRequest(messageIDs: ["m1", "m2"])
        XCTAssertEqual(String(decoding: try NodeSyncMailModeCodec.encodeMirrorCoordinatesRequest(request), as: UTF8.self), #"{"kind":"node-sync.mirror-coordinates-request.v1","messageIDs":["m1","m2"]}"#)
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let membership = try NodeSyncMirrorMembership(flags: ["flagged", "seen"], logicalMailboxID: logical, mailboxPath: "INBOX", uid: UInt32.max, uidValidity: 7)
        let coordinate = try NodeSyncMirrorCoordinate(memberships: [membership], messageID: "m1", rfcMessageID: "<m1@example.test>")
        let result = try NodeSyncMirrorCoordinatesResult(records: [coordinate])
        let wire = try NodeSyncMailModeCodec.encodeMirrorCoordinatesResult(result)
        XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains(#""uid":"4294967295","uidValidity":"7""#))
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMirrorCoordinatesResult(wire), result)
        XCTAssertThrowsError(try NodeSyncMirrorMembership(flags: ["seen", "flagged"], logicalMailboxID: logical, mailboxPath: "INBOX", uid: 1, uidValidity: 7))
        XCTAssertThrowsError(try NodeSyncMirrorMembership(flags: [], logicalMailboxID: logical, mailboxPath: "INBOX", uid: 1, uidValidity: 0))
    }

    func testCredentialRoutesAreSingleDispatchAndReadRoutesRetry() async throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let url = try XCTUnwrap(URL(string: "https://node.example.ts.net/v1/mail"))
        let unavailable = NodeHTTPResponse(statusCode: 503, url: url, headers: [:], body: Data())
        let imported = try NodeSyncMailModeCodec.encodeProviderImportResult(NodeSyncProviderImportResult(assignments: [], logicalMailboxID: logical, providerIdentity: "ada@example.test", state: .created))

        let google = RecordingNodeSessionSender(responses: [unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: imported)])
        do {
            _ = try await NodeSyncClient(sender: google).importGoogleToken(NodeSyncGoogleTokenImportRequest(expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical, refreshToken: "1//refresh-secret"))
            XCTFail("unavailable credential import succeeded")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
        let googleRequests = await google.requests()
        XCTAssertEqual(googleRequests.map(\.path), ["/v1/mail/providers/google/import"])
        XCTAssertEqual(googleRequests.map(\.method), ["POST"])

        let imap = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: imported)])
        let imapRequest = try NodeSyncIMAPProviderImportRequest(
            expectedProviderIdentity: "ada@example.test", imap: NodeSyncMailEndpoint(host: "imap.example.test", port: 993, security: "implicit_tls"),
            logicalMailboxID: logical, password: "secret", roles: NodeSyncMailboxRolePaths(archive: "Archive", drafts: "Drafts", inbox: "INBOX", sent: "Sent", trash: "Trash"),
            smtp: NodeSyncMailEndpoint(host: "smtp.example.test", port: 465, security: "implicit_tls"), username: "ada@example.test")
        let importResult = try await NodeSyncClient(sender: imap).importIMAPProvider(imapRequest)
        XCTAssertEqual(importResult.state, .created)
        let imapRequests = await imap.requests()
        XCTAssertEqual(imapRequests.map(\.path), ["/v1/mail/providers/imap/import"])
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeIMAPProviderImportRequest(try XCTUnwrap(imapRequests.first).body), imapRequest)

        let removed = try NodeSyncMailModeCodec.encodeProviderRemoveResult(NodeSyncProviderRemoveResult(logicalMailboxID: logical, state: "absent"))
        let remove = RecordingNodeSessionSender(responses: [unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: removed)])
        do {
            _ = try await NodeSyncClient(sender: remove).removeProvider(NodeSyncProviderRemoveRequest(expectedProviderIdentity: "ada@example.test", logicalMailboxID: logical))
            XCTFail("unavailable removal succeeded")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
        let removeRequests = await remove.requests()
        XCTAssertEqual(removeRequests.map(\.path), ["/v1/mail/providers/remove"])

        let capabilities = try NodeSyncMailModeCodec.encodeMailCapabilities(NodeSyncMailCapabilities(googleImport: true, imapImport: false, mirrorCoordinates: true, multiAccount: true))
        let accounts = try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailAccountsResult(accounts: [], primaryState: .none))
        let coordinates = try NodeSyncMailModeCodec.encodeMirrorCoordinatesResult(NodeSyncMirrorCoordinatesResult(records: []))
        let deltas = try NodeSyncMailModeCodec.encodeMailDeltaPage(NodeSyncMailDeltaPage(changes: [], nextCursor: "next", revision: "4", waitingAccounts: [logical]))
        let reads = RecordingNodeSessionSender(responses: [
            unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: capabilities),
            unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: accounts),
            unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: coordinates),
            unavailable, NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: deltas),
        ])
        let client = NodeSyncClient(sender: reads)
        let decodedCapabilities = try await client.mailCapabilities()
        XCTAssertFalse(decodedCapabilities.imapImport)
        let decodedAccounts = try await client.mailAccounts()
        XCTAssertEqual(decodedAccounts.accounts, [])
        let decodedCoordinates = try await client.mirrorCoordinates(messageIDs: ["m1"])
        XCTAssertEqual(decodedCoordinates.records, [])
        let decodedDeltas = try await client.mailDeltas(after: "cursor", limit: 25)
        XCTAssertEqual(decodedDeltas.revision, "4")
        XCTAssertEqual(decodedDeltas.waitingAccounts, [logical])
        let readRequests = await reads.requests()
        XCTAssertEqual(readRequests.map(\.path), [
            "/v1/mail/capabilities", "/v1/mail/capabilities", "/v1/mail/accounts", "/v1/mail/accounts",
            "/v1/mail/mirror/coordinates", "/v1/mail/mirror/coordinates", "/v1/mail/deltas", "/v1/mail/deltas",
        ])
        XCTAssertEqual(readRequests.map(\.method), ["GET", "GET", "GET", "GET", "POST", "POST", "POST", "POST"])
        XCTAssertEqual(readRequests[0].body, Data())
        XCTAssertEqual(try NodeSyncCodec.decodeDeltaRequest(readRequests[7].body), try NodeSyncDeltaRequest(after: "cursor", limit: 25))
    }

    func testGmailPasswordImportRequestMatchesFixture() throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let request = try NodeSyncGmailPasswordImportRequest(
            expectedProviderIdentity: "me@gmail.com", logicalMailboxID: logical, password: "abcdabcdabcdabcd",
            roles: NodeSyncMailboxRolePaths(archive: nil, drafts: "[Gmail]/Drafts", inbox: "INBOX", sent: "[Gmail]/Sent Mail", trash: "[Gmail]/Trash"))
        let wire = try NodeSyncMailModeCodec.encodeGmailPasswordImportRequest(request)
        // The shared fixture's seed: the Go codec decodes and re-encodes these same bytes.
        let fixture = try MailModeContractFixture.load()
        let seed = try XCTUnwrap(fixture.vectors.first { $0.name == "gmailPasswordImportRequest.seed" })
        XCTAssertEqual(seed.expect, "accept")
        XCTAssertEqual(wire, try XCTUnwrap(mailModeVectorBase64URL(seed.wire)))
        XCTAssertEqual(String(decoding: wire, as: UTF8.self),
            #"{"expectedProviderIdentity":"me@gmail.com","kind":"node-sync.gmail-password-import-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","password":"abcdabcdabcdabcd","roles":{"drafts":"[Gmail]/Drafts","inbox":"INBOX","sent":"[Gmail]/Sent Mail","trash":"[Gmail]/Trash"}}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeGmailPasswordImportRequest(wire), request)
        for text in [String(describing: request), String(reflecting: request), "\(request)", String(describing: Mirror(reflecting: request).children.map(\.value))] {
            XCTAssertFalse(text.contains("abcdabcd"), text)
            XCTAssertFalse(text.contains("gmail.com"), text)
        }
        XCTAssertTrue(Mirror(reflecting: request).children.isEmpty)
        // Google shows the password in groups of four; the Node strips the spaces.
        XCTAssertNoThrow(try NodeSyncGmailPasswordImportRequest(expectedProviderIdentity: "me@gmail.com", logicalMailboxID: logical, password: "abcd abcd abcd abcd", roles: request.roles))
        for password in ["", "abcdabcdabcdabc", "abcdabcdabcdabcda", "ABCDABCDABCDABCD", "abcd-abcd-abcd-abcd", "abcd\tabcdabcdabcd"] {
            XCTAssertThrowsError(try NodeSyncGmailPasswordImportRequest(expectedProviderIdentity: "me@gmail.com", logicalMailboxID: logical, password: password, roles: request.roles), password)
        }
    }

    func testGmailPasswordImportIsSingleDispatch() async throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let url = try XCTUnwrap(URL(string: "https://node.example.ts.net/v1/mail"))
        let unavailable = NodeHTTPResponse(statusCode: 503, url: url, headers: [:], body: Data())
        let request = try NodeSyncGmailPasswordImportRequest(
            expectedProviderIdentity: "me@gmail.com", logicalMailboxID: logical, password: "abcd abcd abcd abcd",
            roles: NodeSyncMailboxRolePaths(archive: nil, drafts: "[Gmail]/Drafts", inbox: "INBOX", sent: "[Gmail]/Sent Mail", trash: "[Gmail]/Trash"))
        let failing = RecordingNodeSessionSender(responses: [unavailable, unavailable])
        do {
            _ = try await NodeSyncClient(sender: failing).importGmailAppPassword(request)
            XCTFail("unavailable Gmail password import succeeded")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
        let failingRequests = await failing.requests()
        XCTAssertEqual(failingRequests.map(\.path), ["/v1/mail/providers/gmail/password-import"])

        // The Gmail account is already on the Node with Google sign-in: the app can tell.
        let mismatchBody = Data(#"{"category":"conflict","kind":"node-sync.problem.v1","reason":"provider_sign_in_mismatch"}"#.utf8)
        let mismatch = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 409, url: url, headers: ["Content-Type": "application/problem+json"], body: mismatchBody)])
        do {
            _ = try await NodeSyncClient(sender: mismatch).importGmailAppPassword(request)
            XCTFail("a sign-in mismatch imported")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.conflict, reason: .providerSignInMismatch))
        }

        let imported = try NodeSyncMailModeCodec.encodeProviderImportResult(NodeSyncProviderImportResult(assignments: [], logicalMailboxID: logical, providerIdentity: "me@gmail.com", state: .created))
        let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: imported)])
        let result = try await NodeSyncClient(sender: sender).importGmailAppPassword(request)
        XCTAssertEqual(result.state, .created)
        let requests = await sender.requests()
        XCTAssertEqual(requests.map(\.path), ["/v1/mail/providers/gmail/password-import"])
        XCTAssertEqual(requests.map(\.method), ["POST"])
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeGmailPasswordImportRequest(try XCTUnwrap(requests.first).body), request)
    }

    func testMailDeltaPageReportsWaitingAccountsWithoutTheirChanges() throws {
        let ada = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let grace = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 8, count: 32)))
        let change = try NodeSyncChange(kind: "upsert", logicalMailboxID: ada, messageID: "m1", threadID: "t1")
        let page = try NodeSyncMailDeltaPage(changes: [change], nextCursor: "tail", revision: "5", waitingAccounts: [grace])
        let wire = try NodeSyncMailModeCodec.encodeMailDeltaPage(page)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"changes":[{"kind":"upsert","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","messageID":"m1","threadID":"t1"}],"kind":"node-sync.mail-delta-page.v1","nextCursor":"tail","revision":"5","waitingAccounts":["CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg"]}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailDeltaPage(wire), page)
        XCTAssertThrowsError(try NodeSyncMailDeltaPage(changes: [change], nextCursor: "tail", revision: "5", waitingAccounts: [ada]))
        XCTAssertThrowsError(try NodeSyncMailDeltaPage(changes: [], nextCursor: "tail", revision: "5", waitingAccounts: [grace, ada]))
        XCTAssertThrowsError(try NodeSyncCodec.decodeDeltaPage(wire))
    }

    func testMailDeltaPageCarriesHasCalendarPartOnlyOnItsUpserts() throws {
        let ada = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let invitation = try NodeSyncChange(kind: "upsert", logicalMailboxID: ada, messageID: "m1", threadID: "t1", hasCalendarPart: true)
        let page = try NodeSyncMailDeltaPage(changes: [invitation], nextCursor: "tail", revision: "5", waitingAccounts: [])
        let wire = try NodeSyncMailModeCodec.encodeMailDeltaPage(page)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"changes":[{"hasCalendarPart":true,"kind":"upsert","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","messageID":"m1","threadID":"t1"}],"kind":"node-sync.mail-delta-page.v1","nextCursor":"tail","revision":"5","waitingAccounts":[]}"#)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailDeltaPage(wire).changes.map(\.hasCalendarPart), [true])
        // The legacy page never carries it, and no other kind does.
        XCTAssertThrowsError(try NodeSyncDeltaPage(changes: [invitation], nextCursor: "tail", revision: "5"))
        XCTAssertThrowsError(try NodeSyncChange(kind: "tombstoned", logicalMailboxID: ada, messageID: "m1", threadID: nil, hasCalendarPart: true))
    }

    /// A change of a kind this app does not know is left out, and the rest of the page is what the
    /// Node sent: the cursor moves past it (issue #22).
    func testADeltaPageLeavesOutChangesOfAnUnknownKind() throws {
        let mailbox = Data(repeating: 7, count: 32).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        let known = #"{"kind":"upsert","logicalMailboxID":"\#(mailbox)","messageID":"m1","threadID":"t1"}"#
        func page(_ changes: String) -> Data {
            Data(#"{"changes":[\#(changes)],"kind":"node-sync.mail-delta-page.v1","nextCursor":"cursor-2","revision":"9","waitingAccounts":[]}"#.utf8)
        }
        let read = try NodeSyncMailModeCodec.decodeMailDeltaPage(page(#"{"a":1,"kind":"assignment_changed"},\#(known),{"kind":"comment_added"}"#))
        XCTAssertEqual(read.changes.map(\.kind), ["upsert"])
        XCTAssertEqual(read.nextCursor, "cursor-2")
        XCTAssertEqual(read.revision, "9")
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailDeltaPage(page(known)).changes.count, 1)
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailDeltaPage(page(#"{"kind":"comment_added"}"#)).changes.count, 0)
        // An unknown kind does not excuse a known one out of shape.
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailDeltaPage(page(#"{"kind":"assignment_changed"},{"kind":"upsert"}"#)))
    }

    func testSharedContractVectors() throws {
        let fixture = try MailModeContractFixture.load()
        XCTAssertEqual(fixture.kind, "node-sync-v1.mail-mode-vectors")
        XCTAssertEqual(fixture.schemaVersion, 1)
        XCTAssertFalse(fixture.vectors.isEmpty)
        var families = Set<String>()
        var readerAccepted = 0
        for vector in fixture.vectors {
            let wire = try XCTUnwrap(mailModeVectorBase64URL(vector.wire), vector.name)
            families.insert(vector.family)
            // The app reads the Node's read-only answers forward-compatibly: where the
            // fixture gives the reader's own answer, that is the one this codec gives.
            if vector.reader == "accept" {
                XCTAssertEqual(vector.expect, "reject", vector.name)
                readerAccepted += 1
                XCTAssertNoThrow(try decodeMailModeFamily(vector.family, wire), "\(vector.name): the reader rejected it")
                XCTAssertNotEqual(try? roundTripMailModeFamily(vector.family, wire), wire, "\(vector.name): the strict codec accepted it")
                continue
            }
            XCTAssertNil(vector.reader, "\(vector.name): unknown reader expectation")
            let result = Result { try roundTripMailModeFamily(vector.family, wire) }
            switch vector.expect {
            case "accept":
                switch result {
                case let .success(canonical): XCTAssertEqual(canonical, wire, "\(vector.name): canonical bytes differ")
                case let .failure(error): XCTFail("\(vector.name): accept failed: \(error)")
                }
            case "reject":
                if case .success = result { XCTFail("\(vector.name): rejected vector decoded") }
            default:
                XCTFail("\(vector.name): unknown expectation \(vector.expect)")
            }
        }
        XCTAssertEqual(families, Set(MailModeFamily.allCases.map(\.rawValue)))
        XCTAssertGreaterThan(readerAccepted, 0)
    }
}

/// The redirect the app's Gmail sign-in sends (GmailOAuthAuthorizer.redirectURI).
private enum GmailOAuthAuthorizerRedirect { static let example = "http://127.0.0.1:53682/oauth/mail/google" }

private enum MailModeFamily: String, CaseIterable {
    case mailCapabilities, mailAccountsResult, googleTokenImportRequest, imapProviderImportRequest, providerImportResult
    case providerRemoveRequest, providerRemoveResult, accountSnapshotRequest, mirrorCoordinatesRequest, mirrorCoordinatesResult
    case mailDeltaPage, googleProviderCapabilities, googleAuthorizeRequest, gmailPasswordImportRequest
    case microsoftProviderCapabilities, microsoftAuthorizeRequest
}

private enum MailModeVectorError: Error { case unknownFamily(String) }

private func roundTripMailModeFamily(_ family: String, _ wire: Data) throws -> Data {
    guard let family = MailModeFamily(rawValue: family) else { throw MailModeVectorError.unknownFamily(family) }
    switch family {
    case .mailCapabilities: return try NodeSyncMailModeCodec.encodeMailCapabilities(NodeSyncMailModeCodec.decodeMailCapabilities(wire))
    case .mailAccountsResult: return try NodeSyncMailModeCodec.encodeMailAccountsResult(NodeSyncMailModeCodec.decodeMailAccountsResult(wire))
    case .googleTokenImportRequest: return try NodeSyncMailModeCodec.encodeGoogleTokenImportRequest(NodeSyncMailModeCodec.decodeGoogleTokenImportRequest(wire))
    case .imapProviderImportRequest: return try NodeSyncMailModeCodec.encodeIMAPProviderImportRequest(NodeSyncMailModeCodec.decodeIMAPProviderImportRequest(wire))
    case .providerImportResult: return try NodeSyncMailModeCodec.encodeProviderImportResult(NodeSyncMailModeCodec.decodeProviderImportResult(wire))
    case .providerRemoveRequest: return try NodeSyncMailModeCodec.encodeProviderRemoveRequest(NodeSyncMailModeCodec.decodeProviderRemoveRequest(wire))
    case .providerRemoveResult: return try NodeSyncMailModeCodec.encodeProviderRemoveResult(NodeSyncMailModeCodec.decodeProviderRemoveResult(wire))
    case .accountSnapshotRequest: return try NodeSyncMailModeCodec.encodeAccountSnapshotRequest(NodeSyncMailModeCodec.decodeAccountSnapshotRequest(wire))
    case .mirrorCoordinatesRequest: return try NodeSyncMailModeCodec.encodeMirrorCoordinatesRequest(NodeSyncMailModeCodec.decodeMirrorCoordinatesRequest(wire))
    case .mirrorCoordinatesResult: return try NodeSyncMailModeCodec.encodeMirrorCoordinatesResult(NodeSyncMailModeCodec.decodeMirrorCoordinatesResult(wire))
    case .mailDeltaPage: return try NodeSyncMailModeCodec.encodeMailDeltaPage(NodeSyncMailModeCodec.decodeMailDeltaPage(wire))
    case .googleProviderCapabilities: return try NodeSyncMailModeCodec.encodeGoogleProviderCapabilities(NodeSyncMailModeCodec.decodeGoogleProviderCapabilities(wire))
    case .googleAuthorizeRequest: return try NodeSyncMailModeCodec.encodeGoogleAuthorizeRequest(NodeSyncMailModeCodec.decodeGoogleAuthorizeRequest(wire))
    case .gmailPasswordImportRequest: return try NodeSyncMailModeCodec.encodeGmailPasswordImportRequest(NodeSyncMailModeCodec.decodeGmailPasswordImportRequest(wire))
    case .microsoftProviderCapabilities: return try NodeSyncMailModeCodec.encodeMicrosoftProviderCapabilities(NodeSyncMailModeCodec.decodeMicrosoftProviderCapabilities(wire))
    case .microsoftAuthorizeRequest: return try NodeSyncMailModeCodec.encodeMicrosoftAuthorizeRequest(NodeSyncMailModeCodec.decodeMicrosoftAuthorizeRequest(wire))
    }
}

/// Decodes only: a reader-accepted vector may hold a value the codec never writes.
private func decodeMailModeFamily(_ family: String, _ wire: Data) throws {
    guard let family = MailModeFamily(rawValue: family) else { throw MailModeVectorError.unknownFamily(family) }
    switch family {
    case .mailCapabilities: _ = try NodeSyncMailModeCodec.decodeMailCapabilities(wire)
    case .mailAccountsResult: _ = try NodeSyncMailModeCodec.decodeMailAccountsResult(wire)
    case .providerImportResult: _ = try NodeSyncMailModeCodec.decodeProviderImportResult(wire)
    case .googleProviderCapabilities: _ = try NodeSyncMailModeCodec.decodeGoogleProviderCapabilities(wire)
    default: _ = try roundTripMailModeFamily(family.rawValue, wire)
    }
}

private struct MailModeContractFixture: Decodable {
    struct Vector: Decodable { let name, family, wire, expect: String; let reader: String? }
    let kind: String
    let schemaVersion: Int
    let vectors: [Vector]

    static func load() throws -> Self {
        let path = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/node-sync-v1/fixtures/mail-mode-v1.json")
        return try JSONDecoder().decode(Self.self, from: Data(contentsOf: path))
    }
}

private func mailModeVectorBase64URL(_ value: String) -> Data? {
    guard !value.contains("=") else { return nil }
    let padded = value.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/") + String(repeating: "=", count: (4 - value.count % 4) % 4)
    return Data(base64Encoded: padded)
}
