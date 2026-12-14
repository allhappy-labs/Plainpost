// C trampolines for libplainpostcore: Go can't call a C function pointer itself.
#ifndef PP_TRAMPOLINE_H
#define PP_TRAMPOLINE_H

#include "pp_core.h"

void pp_invoke_event(pp_event_fn fn, void *ctx, uint8_t *ptr, int64_t len);
void pp_invoke_host(pp_host_fn fn, void *ctx, uint8_t *ptr, int64_t len, uint64_t token);

#endif
