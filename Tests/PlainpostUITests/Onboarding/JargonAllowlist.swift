// The lines `OnboardingJargonTests.testNoJargonOutsideTheAllowlist` lets say Sync Node, IMAP,
// SMTP or Plainpost Account (any case), one per row: tag, path, the trimmed source line, why
// (tab-separated). Tags are explained on that test.
enum JargonAllowlist {
    static let rows = #"""
server-settings	Sources/PlainpostCore/SMTPDeliveryAmbiguity.swift	"SMTP accepted the message, but its local Sent copy could not be persisted. Review delivery before retrying."	a delivery diagnostic shown in Agent Approvals / Advanced
server-settings	Sources/PlainpostCore/SMTPClientTypes.swift	throw PlainpostError.validationFailed("Secure SMTP transport is not implemented for this port.")	a transport diagnostic shown in Advanced › Activity
server-settings	Sources/PlainpostCore/CoreSMTPClient.swift	throw PlainpostError.validationFailed("Secure SMTP transport is not implemented for this port.")	a transport diagnostic shown in Advanced › Activity
server-settings	Sources/PlainpostDB/SQLiteMailStore.swift	"Delivery may have crossed the SMTP acceptance boundary before restart. Review before any new send.",	a delivery diagnostic shown in Agent Approvals / Advanced
server-settings	Sources/PlainpostOperationRuntime/LocalOperationRuntime.swift	message: "SMTP delivery may have crossed the server acceptance boundary. Review before retrying."	a delivery diagnostic shown in Agent Approvals / Advanced
server-settings	Sources/PlainpostUI/AccountSetup/EmailFirstSetupCopy.swift	public static let incoming = "Incoming mail (IMAP)"	inside Server settings
server-settings	Sources/PlainpostUI/AccountSetup/EmailFirstSetupCopy.swift	public static let outgoing = "Outgoing mail (SMTP)"	inside Server settings
server-settings	Sources/PlainpostUI/AccountSetup/EmailFirstSetupCopy.swift	public static let otherProviders = "iCloud, Yahoo or any IMAP / SMTP account"	the Other mail row, the door to Server settings: the owner wants the protocols named there
server-settings	Sources/PlainpostUI/AccountSetupViewModel.swift	status = .failed(message: "Enter valid IMAP and SMTP ports.")	inside Server settings
server-settings	Sources/PlainpostUI/AuditLogViewModel.swift	return "SMTP delivery may have crossed the server acceptance boundary. Review before retrying."	a delivery diagnostic shown in Agent Approvals / Advanced
server-settings	Sources/PlainpostUI/Settings/AccountSettingsPage.swift	FormSection("Incoming mail (IMAP)") {	inside Server settings
server-settings	Sources/PlainpostUI/Settings/AccountSettingsPage.swift	FormSection("Outgoing mail (SMTP)") {	inside Server settings
provider-term	Sources/PlainpostAccounts/AccountSetupService.swift	"Exchange refused \(service) sign-in. Check that IMAP is turned on for this mailbox, then try again."	names Microsoft's own mailbox setting an admin must turn on
provider-term	Sources/PlainpostCore/TrashDelete.swift	"Your Microsoft account doesn't allow sending from mail apps over SMTP, and this message is too large to send another way. Remove an attachment and try again."	names the Microsoft setting (SMTP AUTH) that blocks the only other way to send
internal	Sources/PlainpostCore/AccountVerificationMessage.swift	public static let subject = "Plainpost account verification"	recognises old verification mails; never sent or shown
internal	Sources/PlainpostCore/AccountVerificationMessage.swift	public static let body = "Testing local SMTP credentials."	recognises old verification mails; never sent or shown
internal	Sources/PlainpostTestSupport/LocalSMTPServer.swift	try connection.writeLine("220 Plainpost test SMTP ready")	test server banner
internal	Sources/PlainpostTestSupport/ScriptedProviderTransport.swift	guard let smtp else { throw ProviderFailure(kind: .unavailable, phase: .connect, message: "no SMTP in this test") }	a test double's failure message, test support only
internal	Sources/PlainpostUI/PlainpostAppRuntime.swift	throw PlainpostError.permissionDenied("Node-backed mail does not use local IMAP credentials.")	invariant error in an approval/Node path no screen shows as such
internal	Sources/PlainpostUI/PlainpostAppRuntime.swift	throw PlainpostError.validationFailed("SMTP delivery is not configured for this approval session.")	invariant error in an approval/Node path no screen shows as such
protocol	Sources/PlainpostNodeMailMode/NodeAccountTrustActions.swift	public static let eraseConfirmation = "ERASE SYNC NODE"	the value the Node checks before an erase
protocol	Sources/PlainpostUI/Settings/NodeAccountCopy.swift	static let eraseConfirmation = "ERASE SYNC NODE"	the value the Node checks before an erase
protocol	Sources/PlainpostUI/PlainpostSync/HostedSignInFlow.swift	public static let noAccount = "No Plainpost account uses this address."	copy pinned by Protocol/hosted-session-v1 next-step.json, the table every client and Go read
protocol	Sources/PlainpostUI/PlainpostSync/HostedSignInFlow.swift	public static let identityInUse = "This sign-in method already belongs to another Plainpost account."	copy pinned by Protocol/hosted-session-v1 next-step.json, the table every client and Go read
"""#
}
