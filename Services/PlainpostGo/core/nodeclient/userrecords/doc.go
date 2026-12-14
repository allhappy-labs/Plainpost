// Package userrecords is the user-record sync in the core (phase 6 plan, decision 14; P6-u1): the port of Swift's
// NodeUserRecordSync, NodeUserRecordSyncState and NodeUserRecordTransport.
//
// One pass, as NodeUserRecordSync's:
//  1. pull everything after the stored cursor and hand each kind its records;
//  2. once per Node and kind, upload every local record the Node lacks;
//  3. push pending local edits and acknowledge what the Node accepted (or refused for good);
//  4. after any push, pull again so the cursor covers this device's own writes.
//
// Per membership (#76): a pass runs against one membership's Node, and its consumers (StoreConsumers) send and apply
// only that membership's records (core/store/sqlite/userrecord_nodes.go). Each Node keeps its own progress: a Node
// seen for the first time, or a stale cursor (a Node restored from an older backup), resets that Node's side of every
// consumer and pulls from 0; another Node's stays. A consumer that becomes active again is reset and pulls from 0 too.
// Forget takes a released membership's Node out of the sync.
//
// The re-pull gap is ported as is (decision 14): resetForNewNode keeps local records, so after a re-pull the initial
// upload pushes every record the pull didn't bring down, a record deleted on a Node that no longer has its tombstone
// included. TestARecordDeletedOnANodeWithoutItsTombstoneIsUploadedAgain pins it; a fix needs Node tombstones.
//
// The consumers are the core's store (StoreConsumer over core/store/sqlite): the mail kinds apply to the definition
// tables, the host's kinds go to an inbox the host reads (UserRecordChanges) and acknowledges (AckUserRecords).
package userrecords
