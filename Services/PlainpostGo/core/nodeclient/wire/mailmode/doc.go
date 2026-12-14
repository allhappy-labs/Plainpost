// Package mailmode is the device-side codec of the Sync Node's mail-mode wire
// (node-sync-v1 mail-mode families) and of the base node-sync wire types the
// Node mail mirror reads: addresses, messages, snapshot and delta pages,
// problems, node capabilities and the mail unread counts.
//
// It is the client's own copy of the Node's internal/node/clientapi codec
// (plan decision 2, P6-w): the core may not import internal/..., so the logic
// is copied with the same strictness and the same canonical JSON bytes, and the
// exported names match clientapi's. The two copies cannot drift silently: both
// are pinned by the same mail-mode contract vectors
// (Protocol/node-sync-v1/fixtures/mail-mode-v1.json) and the base node-sync
// vectors, which TestVectorMailModeContract and TestVectorNodeSyncBase* read.
// A change to either side's behaviour lands in one commit with the vectors, the
// Node code and this package.
//
// Only the codec lives here: no service interfaces, HTTP handlers or transport.
package mailmode
