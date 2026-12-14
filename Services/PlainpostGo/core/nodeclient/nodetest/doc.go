// Package nodetest is a scripted fake Sync Node and the fakes around it, for core/nodeclient's packages
// and their vector readers (node-client-v1; plan P6-v2). It is the Go port of the Swift
// FakeNodeMailServer, served over real HTTPS: httptest's TLS server with HTTP/2, a certificate for the
// vectors' node.example.ts.net, and a Dialer that reaches it whatever address is dialled.
//
//   - Node: the routes (/v1/status, /v1/capabilities, /v1/mail/*, /v1/mutations, /v1/drafts/*,
//     /v1/search, /v1/user-records/*, /v1/scheduled-jobs/read, /v1/bulk-mail-jobs/read) over in-memory mail, mutation, job and
//     record state, with the Swift fake's knobs; Script answers requests in order first (lane-v1's wire
//     vocabulary, ParseAnswer); WrapTransport refuses requests before dispatch; Verify checks the signed
//     request as the Node's middleware does. The Node has no /v1/snooze route: a snooze is a
//     schedule_job mutation read back through /v1/scheduled-jobs/read, and so it is here.
//   - Custody over a Keychain: the host's NodeSession port with a software P-256 key; a new Custody
//     over the same Keychain is a restart.
//   - HostFacts, Clock and Lane: fake host facts, a manual clock, and a minimal lane over Custody.
//
// The wire is copied from internal/node/clientapi, which the core may not import (wire.go says how and
// when that ends).
package nodetest
