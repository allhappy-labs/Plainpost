import Foundation

/// The production Swift reads of core tables that keep the read-only attach, by file and function (phase 5 plan,
/// decision 7; `CoreReadBoundarySourceTests`, enforcing since P5-f). One read a line: `<reason> <file> <function>`.
///
/// Every other read goes through the core (`coreReads()`, decision 5); the batches r1–r6, T2a, S2a/S2b and P5-f moved
/// them and deleted their lines. What remains is allowed, each for its reason: `allow-node` (the Node mirror and
/// intent journal, phase 6), `allow-fence` (gone with P6-e: the source fences read the core's `MailSources` through
/// `CoreSourceFence`; only the DEBUG seeding writers' `requireSeedingSource` reads the attach, `allow-debug`),
/// `allow-migration` (the app DB's migrations and the steps only they reach), `allow-import` (ImportPending's copy)
/// and `allow-debug` (DEBUG-only code: the seeding writers and debug tools; the test checks each such read is
/// compiled only in DEBUG, so a release build can't reach it). `SQLiteMailStore+SeedingReads.swift`'s lines are the
/// DEBUG seeding writers' reads inside their own transactions (P5-r1), and P5-r4's `SeedingTransactionReader`
/// (`callRaw`, `init`, `messageOwners`): a seeding transaction that wrote the core resolves what it wrote's owners.
/// A new read is a core request, not a line here; a line whose read is gone is deleted: the list only shrinks.
/// P6-s moved the Node reads the UI, service and operation runtime make to `SQLiteMailStore+NodeClientReads.swift`
/// (P6-q's) and put the release-dead ones (every caller DEBUG or a test) under `#if DEBUG` (`allow-debug`); the
/// `allow-node` lines left in the router and mirror files go with that Swift logic. P6-q switched
/// `+NodeClientReads` to core reads (`NodeClientStatus`, `NodeMessageLinks`, `MailIntents`, `NodeBulkJobs`,
/// `NodeSendIntents`, `SendRequestIDs`): its 15 `allow-node` lines went, but for `rowsStillInMailbox`, now DEBUG-only
/// (`allow-debug`; the seeding writer `releaseNodeBulkJob` reads in its own transaction).
/// P6-f (phase 6 plan, decision 8): release app-DB connections no longer attach the core's file. An `allow-migration`
/// read runs inside `migrate()` before ImportPending, with nothing attached, so it reads the app DB's own tables (an
/// unsplit store's; a split store has none, and the read finds nothing); `allow-import` reads run on ImportPending's
/// scoped attach (`withImportAttach`); `allow-debug` reads on a DEBUG seeding store's attach. With the Swift Node
/// client deleted (P6-f) no `allow-node` read is left and the reason is gone (decision 6): the Node tables are read
/// only by the core. The old Swift seeding writers' reads moved with them to the DEBUG-only `PlainpostNodeSeeding`
/// (`allow-debug`). The release reads left: 20 `allow-migration` and 6 `allow-import`.
enum CoreReadBoundaryList {
    /// The list's length after R5 (340 at P5-r0b, 149 at P5-f): it may only shrink. R5's stricter scanner found ten
    /// reads the first one missed (five DEBUG-only `tableExists` checks; five of ImportPending's copy and its
    /// checks, which read `core.\(table)` over the moved tables), which were always there; nothing new reads the
    /// attach.
    /// P6-q: 145 (its 14 reads gone). P6-f: 142 (`addMailIntentSendLaterColumns` and `migrateMailIntentSendLater`
    /// are migration steps, `allow-migration`, not `allow-node`; the deleted Swift Node reads are gone and the
    /// seeding writers' moved to `PlainpostNodeSeeding`, `allow-debug`): 116 `allow-debug`, 20 `allow-migration`,
    /// 6 `allow-import`. 141: `uiAcceptanceRowCounts` counts messages through the core (`MessageCounts`), leaving 115
    /// `allow-debug`. 144, the one time it grew: core schema 25 took a message's bodies out of its row, and the
    /// DEBUG seeding store reads them where they are (`SQLiteMailStore+MessageBodies.swift`: three `allow-debug`
    /// helpers, 118 in all). No release read was added.
    static let ceiling = 144

    /// The reasons a read may keep the attach (decision 7). No batch owner is left; `allow-node` and `allow-fence`
    /// went with phase 6 (P6-e, P6-f).
    static let owners: Set<String> = [
        "allow-migration", "allow-import", "allow-debug",
    ]

    static func parsed() throws -> [CoreReadBoundarySourceTests.Read: String] {
        var parsed: [CoreReadBoundarySourceTests.Read: String] = [:]
        for line in reads.split(separator: "\n") where !line.isEmpty {
            let fields = line.split(separator: " ").map(String.init)
            guard fields.count == 3 else { throw CocoaError(.formatting, userInfo: [NSDebugDescriptionErrorKey: String(line)]) }
            let read = CoreReadBoundarySourceTests.Read(file: fields[1], function: fields[2])
            guard parsed.updateValue(fields[0], forKey: read) == nil else {
                throw CocoaError(.formatting, userInfo: [NSDebugDescriptionErrorKey: "listed twice: \(line)"])
            }
        }
        return parsed
    }

    static let reads = """
allow-debug Sources/PlainpostDB/CoreStoreSchema.swift sql
allow-debug Sources/PlainpostDB/LocalAccountDeletion.swift applyMessageSurgery
allow-debug Sources/PlainpostDB/LocalAccountDeletion.swift purgeRuleRunItems
allow-debug Sources/PlainpostDB/LocalAccountDeletion.swift refreshSearchProjection
allow-debug Sources/PlainpostDB/LocalAccountDeletion.swift removeSearchProjection
allow-migration Sources/PlainpostDB/SQLiteMailSearchProjectionWriter.swift upsert
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift addBodySourceFingerprint
allow-debug Sources/PlainpostDB/SQLiteMailSearchSchema.swift affectedAccountIDs
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift backfillLegacyStructures
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift backfillProjectionV22Migration
allow-debug Sources/PlainpostDB/SQLiteMailSearchSchema.swift markRebuilding
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift migrateV22
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift migrateV23
allow-debug Sources/PlainpostDB/SQLiteMailSearchSchema.swift refreshProjectionForRebuild
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift upgradeLegacySenderProjection
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift validate
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift validateProjectionRows
allow-migration Sources/PlainpostDB/SQLiteMailSearchSchema.swift validateV22
allow-migration Sources/PlainpostDB/SQLiteMailStore+AutoDrafts.swift registerMigration
allow-migration Sources/PlainpostDB/SQLiteMailStore+AutoLabels.swift seedBuiltInLabels
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift confirmedChange
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift confirmedDestination
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift forgetConfirmedChange
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift holdingConfirmedChanges
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift holdsExpire
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift junkFolder
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift keepConfirmedChangeExpiryAudit
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift mailboxKeys
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift moveLocally
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift recordConfirmedChange
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingConfirmedMailChanges.swift setFlagged
allow-debug Sources/PlainpostDB/SQLiteMailStore+DirectSendIntent.swift markDirectSendSent
allow-debug Sources/PlainpostDB/SQLiteMailStore+DirectSendIntent.swift markDirectSendSubmitting
allow-migration Sources/PlainpostDB/SQLiteMailStore+DirectSendIntent.swift registerMigration
allow-debug Sources/PlainpostDB/SQLiteMailStore+DirectSendIntent.swift reserveDirectSend
allow-debug Sources/PlainpostDB/SQLiteMailStore+MessageBodies.swift appMailScript
allow-debug Sources/PlainpostDB/SQLiteMailStore+MessageBodies.swift messageBodyColumnsSQL
allow-debug Sources/PlainpostDB/SQLiteMailStore+MessageBodies.swift messagesHoldBodies
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeBulkHidden.swift nodeBulkHiddenExclusion
allow-debug Sources/PlainpostDB/SQLiteMailStore+NodeClientReads.swift rowsStillInMailbox
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift applyMemberships
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift commitMirroredMessage
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift currentGenerationSQL
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift dueMirrorAuditRetries
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift ensureMirroredMailboxes
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift failMirrorHydration
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift fetchNodeMirrorCursor
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift hasUnlinkedMessage
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift linkedMessageID
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift markDeletedWithoutMemberships
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift nodeMirrorAccountBootstrap
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift nodeMirrorListedCount
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift nodeMirrorShowsArchived
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift nodeMirrorWindow
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift pendingMirrorHydration
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift removeLegacyNodeHandleMailboxes
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift removeLinked
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift removeUnownedMemberships
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift requireBootstrapScope
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift requireLinked
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift requireMirrorScope
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift requireOwnedKeys
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift seedNodeMirrorAccount
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift sweepUnlistedMirroredMessages
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMirror.swift withdrawSeenIntent
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift createNodeBackedAccount
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift fetchMailIntent
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift fetchOlderPendingIntent
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift mailIntent
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift mailIntentCanonicalOperation
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift mailIntentSendInFlight
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift mailIntents
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift pruneMailIntentBatchOperation
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift releaseNodeBackedAccountToDirect
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift replaceMailSource
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift rerouteUnstartedDirectIntents
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift stableMessageKeyRow
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMailMode.swift storeMailIntentBatchOperation
allow-migration Sources/PlainpostDB/SQLiteMailStore+NodeMailModeMigrations.swift registerMigration
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMirrorUnreadCounts.swift applicableNodeMirrorUnreadRows
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMirrorUnreadCounts.swift clearNodeMirrorUnreadCounts
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMirrorUnreadCounts.swift requireMirrorScopeForUnreadCounts
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeSendIntent.swift reserveNodeSend
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeSendIntent.swift settleNodeSend
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift handOver
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift hasNewerChange
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift isQueuedMailChangeShown
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift queuedMembershipRows
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift reconcileQueuedMailChanges
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift showQueuedMailChange
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingQueuedMailChanges.swift takeQueuedChange
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift accountMailboxes
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift allocateLocalMailboxUID
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift callRaw
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMirrorUnreadCounts.swift condition
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift desiredSeenState
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift inboxMembership
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift init
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift isInboxPath
allow-debug Sources/PlainpostNodeSeeding/SQLiteMailStore+SeedingNodeMirrorUnreadCounts.swift localFolderUnreadCounts
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift messageAccountID
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift messageOwners
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingReads.swift smartInboxMessageAccountExpression
allow-debug Sources/PlainpostDB/SQLiteMailStore+SeedingSourceFence.swift requireSeedingSource
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift coreHoldsMovedRows
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift coreLivenessEvidence
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift importPending
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift mainHoldsUserRows
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift runStoreSplit
allow-import Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift settleInFlightSends
allow-migration Sources/PlainpostDB/SQLiteMailStore+SyncStateReads.swift makeSyncJobScope
allow-debug Sources/PlainpostDB/SQLiteMailStore+UserRecordSync.swift mergeMailLabel
allow-migration Sources/PlainpostDB/SQLiteMailStore.swift addMailIntentSendLaterColumns
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift alreadyReflectedConfirmedAction
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift applyConfirmedMailboxAction
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift authorizeAndEnqueueApprovedDelivery
allow-migration Sources/PlainpostDB/SQLiteMailStore.swift backfillLegacyMailLabels
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift cacheMailboxes
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift cacheMessageReliably
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift cacheThreads
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift claimSendRequestForDelivery
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift createSourceFencedDraft
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift deleteAccountData
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift deleteDraft
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift insertReflectedMoveCopy
allow-migration Sources/PlainpostDB/SQLiteMailStore.swift migrateMailIntentSendLater
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift moveCanonicalMailboxMembership
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift moveConfirmedMembership
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift persistHumanDesiredSeen
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift rebuildEffectiveLabelProjection
allow-migration Sources/PlainpostDB/SQLiteMailStore.swift reconcileOwnershipV46
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift recordCachedUID
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift recordConfirmedMove
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift recordSentMessage
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift refreshSearchProjectionIfIndexable
allow-migration Sources/PlainpostDB/SQLiteMailStore.swift registerMigration
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift releaseRuleHoldsIfMovedToInbox
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift removeLabel
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift removeUserOrSmartInboxLabelOwnership
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift replaceSmartInboxLabels
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift requestSend
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift resolveOrCreateLegacyMailLabel
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift updateDraft
allow-debug Sources/PlainpostDB/SQLiteMailStore.swift writeIncomingMessage
"""
}
