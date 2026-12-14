import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest

/// Pins the codecs' typed wire enums and the bounds one hand constant stands for against the constants
/// Scripts/protocol-codegen generates from Protocol/node-sync-v1 (and the calendar UI's against core-api-v1). The Go twin is
/// Services/PlainpostGo/internal/node/clientapi/generated_constants_test.go.
final class GeneratedSchemaConstantsTests: XCTestCase {
    /// `readerOnly` names a case a tolerant reader maps unknown wire values to; it is never on the wire.
    private func assertSameValues<T: CaseIterable & RawRepresentable>(
        _ type: T.Type, _ schema: [String], readerOnly: Set<String> = [], file: StaticString = #filePath, line: UInt = #line
    ) where T.RawValue == String {
        let wire = T.allCases.map(\.rawValue).filter { !readerOnly.contains($0) }
        XCTAssertEqual(Set(wire), Set(schema), "\(T.self)", file: file, line: line)
        XCTAssertEqual(wire.count, schema.count, "\(T.self) lists a value twice", file: file, line: line)
    }

    func testNodeSyncEnumsMatchTheSchema() {
        assertSameValues(NodeSyncProblem.self, NodeSyncV1Schema.problemCategoryValues, readerOnly: ["unknown"])
        assertSameValues(NodeSyncProblemReason.self, NodeSyncV1Schema.problemReasonValues, readerOnly: ["unknown"])
        assertSameValues(NodeSyncBodyState.self, ["complete"] + NodeSyncV1Schema.bodyOption1StateValues)
        assertSameValues(NodeSyncMailAccountState.self, NodeSyncV1MailModeSchema.mailAccountStateValues, readerOnly: ["unknown"])
        assertSameValues(NodeSyncMailPrimaryState.self, NodeSyncV1MailModeSchema.mailPrimaryStateValues)
        assertSameValues(NodeSyncProviderImportState.self, NodeSyncV1MailModeSchema.providerImportResultStateValues)
        assertSameValues(NodeSyncSearchOverride.self, NodeSyncV1PlatformSchema.searchOverrideValues)
    }

    /// The calendar UI's value types (`NodeCalendarModels`) against core-api-v1's calendarWire enums, which the core
    /// answers them from (P7-d deleted the Swift node-calendar-v1 codec and its generated constants).
    func testNodeCalendarEnumsMatchTheCoreAPI() {
        assertSameValues(NodeCalendarStepState.self, CoreAPIV1.calendarWireStepStateValues)
        assertSameValues(NodeCalendarDeliveryOwner.self, CoreAPIV1.calendarWireDeliveryValues)
        // "" is the reader's no-response / no-code case; the core never sends it.
        assertSameValues(NodeCalendarParticipation.self, CoreAPIV1.calendarWireResponseValues, readerOnly: [""])
        assertSameValues(NodeCalendarScope.self, CoreAPIV1.calendarWireCommandScopeValues)
        assertSameValues(NodeCalendarProviderKind.self, CoreAPIV1.calendarWireProviderValues)
        assertSameValues(NodeCalendarTimeKind.self, CoreAPIV1.calendarWireTimeKindValues)
        assertSameValues(NodeCalendarInvitationState.self, CoreAPIV1.calendarWireInvitationStateValues)
        assertSameValues(NodeCalendarRepeat.self, CoreAPIV1.calendarWireRepeatValues)
        assertSameValues(NodeCalendarConference.self, CoreAPIV1.calendarWireConferenceValues)
        assertSameValues(NodeCalendarConnectionCode.self, CoreAPIV1.calendarConnectionCodeValueValues, readerOnly: [""])
    }

    func testSharedBoundsAgree() {
        // NodeSyncValidation checks every message-ID operation the same way.
        for bound in [NodeSyncV1Schema.setLabelsOperationMessageIDsMaxItems, NodeSyncV1Schema.messageIDsOperationMessageIDsMaxItems,
                      NodeSyncV1Schema.setFlaggedOperationMessageIDsMaxItems, NodeSyncV1Schema.moveOperationMessageIDsMaxItems] {
            XCTAssertEqual(bound, NodeSyncV1Schema.setReadOperationMessageIDsMaxItems)
        }
        // A held draft reads back what a save_draft carried.
        XCTAssertEqual(NodeSyncV1PlatformSchema.heldDraftBccMaxItems, NodeSyncV1Schema.saveDraftOperationBccMaxItems)
        XCTAssertEqual(NodeSyncV1PlatformSchema.heldDraftOption0Rfc5322BytesMaximum, NodeSyncLimits.maximumRFC5322Bytes)
        XCTAssertEqual(NodeSyncV1PlatformSchema.draftBytesMaximum, NodeSyncLimits.maximumUploadedDraftBytes)
        XCTAssertEqual(NodeSyncV1PlatformSchema.draftOffsetMultipleOf, NodeSyncLimits.draftUploadChunkBytes)
        // NodeSyncSearchSettings bounds the settings and the update alike.
        XCTAssertEqual(NodeSyncV1PlatformSchema.searchSettingsUpdateAccountsMaxItems, NodeSyncSearchSettings.maximumAccounts)
        // The mail-mode schema repeats node-sync's shared definitions.
        XCTAssertEqual(NodeSyncV1MailModeSchema.discoveredMailboxRoleValues, NodeSyncV1Schema.discoveredMailboxRoleValues)
        XCTAssertEqual(NodeSyncV1MailModeSchema.pageLimitMaximum, Int(NodeSyncLimits.maximumPageSize))
        XCTAssertEqual(NodeSyncV1MailModeSchema.identifierMaxUTF8Bytes, NodeSyncLimits.maximumIdentifierBytes)
    }
}
