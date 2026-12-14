// The Plainpost mail core's C ABI (Spec A, A2: docs/plans/2026-11-07-shared-mail-core-spec.md).
// Frozen after phase 2: messages evolve by Protocol/core-api-v1's schema rules, these
// functions don't. Every message is JSON typed by Protocol/core-api-v1/core-api.schema.json.
//
// Bytes the core returns (pp_core_call) are the caller's to release with pp_core_free. Bytes
// the core passes to a callback are valid only during the callback: copy them, and return
// without blocking or calling back into the core.
#ifndef PP_CORE_H
#define PP_CORE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct { uint8_t *ptr; int64_t len; } pp_bytes;
typedef void (*pp_event_fn)(void *ctx, pp_bytes event);                 // Go-owned thread
typedef void (*pp_host_fn)(void *ctx, pp_bytes request, uint64_t reply_token);

// pp_core_open answers a handle (> 0) or a code < 0. After -1…-4 no callback reaches ctx; after -99 (a panic the
// open recovered, its partial start torn down) keep ctx alive: a teardown step that failed may leave a caller.
int64_t  pp_core_open(pp_bytes config, pp_event_fn on_event, pp_host_fn on_host, void *ctx); // handle or <0
// pp_core_call answers at once on the caller's thread: bounded reads and writes, never the network, the host or a
// stop of the sync. A request that may wait (the network kinds, ResetStore, CarryOverHeld, the Node client's kinds
// that wait on its loops) answers unsupported_request there: submit it. A response over Config.maxReplyBytes (default
// 256 MiB), here or in a submit's CallResult, answers reply_too_large instead.
pp_bytes pp_core_call(int64_t h, pp_bytes request);                  // bounded; never waits (see above)
void     pp_core_submit(int64_t h, uint64_t call_id, pp_bytes request); // async; CallResult event
void     pp_core_host_reply(int64_t h, uint64_t reply_token, pp_bytes response);
void     pp_core_lifecycle(int64_t h, int32_t state);                // foreground/background/suspending/terminating
void     pp_core_free(pp_bytes b);
void     pp_core_close(int64_t h);

#ifdef __cplusplus
}
#endif

#endif
