#include "trampoline.h"

void pp_invoke_event(pp_event_fn fn, void *ctx, uint8_t *ptr, int64_t len) {
    if (fn) { pp_bytes b = { ptr, len }; fn(ctx, b); }
}

void pp_invoke_host(pp_host_fn fn, void *ctx, uint8_t *ptr, int64_t len, uint64_t token) {
    if (fn) { pp_bytes b = { ptr, len }; fn(ctx, b, token); }
}
