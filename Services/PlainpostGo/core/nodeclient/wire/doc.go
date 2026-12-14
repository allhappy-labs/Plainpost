// Package wire is the device side of the Sync Node's wire in the core (phase 6 plan, decision 2): the
// codecs the core's Node client reads and writes, written fresh here (clientapi keeps the Node's own
// copies) and pinned by node-sync-v1's fixtures. This batch (P6-t) holds the status result, the
// capability list and the proxy relay; later batches add mutations, search v2 and user records.
//
// Read-only answers a newer Node grows on purpose (a status, a capability list) are read
// forward-compatibly, as Swift's NodeSyncReaderDecoding does: canonical JSON still, every known member
// present and well formed, members this reader doesn't know set aside.
//
// P6-r1 adds the mutation wire (the Go port of Swift's NodeMailMutationEncoder and the parts of NodeSyncClient
// and NodeSyncCodec it and the intent router use):
//
//   - mutation.go: the signed node-sync.operation.v2 as the encoder hands it over (DecodeOperation), the
//     node-sync.mutation-request.v1 body around it (MutationRequestBody), and how a POST /v1/mutations
//     answer reads (ClassifyMutationResponse). ResponseError is any other non-2xx answer, classified as
//     NodeSyncClient maps it (notFound, conflict, problem, invalidResponse).
//   - encoder.go: Encoder turns one mail intent into signed canonical operation bytes for an explicit
//     logical mailbox. Before signing it proves, from an authenticated read (GET /v1/mail/accounts, or the
//     legacy GET /v1/mailboxes/assignments when the Node answers 404), that the mailbox is an account of
//     the session, which also installs the account's authority epoch on the session. It keeps the
//     draft-local CAS revisions (the ledger) as Swift's NodeDraftRevisionLedger does.
//
// The vectors are Protocol/node-client-v1/fixtures/encoder-v1.json (TestVectorEncoder). The Node's wire
// shapes are copied, field for field, from internal/node/clientapi as core/nodeclient/nodetest does; the
// core may not import the Node's internal tree.
package wire
