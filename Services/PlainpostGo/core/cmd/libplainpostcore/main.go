// Command libplainpostcore is the mail core's C archive (Spec A, A2/A8): the pp_core_* exports
// declared in pp_core.h, each a thin wrapper over core/ffi. It is the only package main and the
// only cgo in the core; the Sync Node never imports it (it builds with CGO_ENABLED=0, and
// internal/boundary pins that it doesn't). Scripts/build-core.sh builds it with
// -buildmode=c-archive -trimpath and the tags "libsqlite3 sqlite_omit_load_extension".
package main

/*
#include <stdlib.h>
#include <string.h>
#include "trampoline.h"

// pp_copy_bytes is a malloc'd copy of n bytes, or NULL when malloc refuses. Unlike C.CBytes, whose failed malloc
// is a runtime.throw (the process aborts, no recover), a NULL here is the caller's to answer.
static uint8_t *pp_copy_bytes(const void *src, size_t n) {
	uint8_t *p = malloc(n);
	if (p != NULL) {
		memcpy(p, src, n);
	}
	return p;
}
*/
import "C"

import (
	// The zone rules, for the grammars' explicit IANA zones (core/policy/searchquery, core/policy/reminderdate):
	// only a fallback. core/ffi's loadZone reads the platform's zoneinfo first (Go itself has no platform source on
	// iOS and would read only this copy, whose rules are as old as the Go release), so a zone lookup still works
	// where the platform's files aren't readable.
	_ "time/tzdata"
	"unsafe"

	"github.com/allhappy-labs/plainpost/services/core/ffi"
)

func main() {}

// goBytes copies the host's bytes: they're the host's, and valid only during the call. The
// length is an int64 and Go's int is 64-bit on every platform the core ships on, so a buffer
// over 2 GiB is copied whole (C.GoBytes would truncate its length to a C int).
func goBytes(b C.pp_bytes) []byte {
	if b.ptr == nil || b.len <= 0 {
		return nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(b.ptr)), int(b.len))...)
}

// cBytes returns malloc'd bytes the host releases with pp_core_free. ffi bounds every reply (reply_too_large), but
// a malloc can still refuse one under the bound on a device short of memory: that answers reply_too_large as well,
// and only if even that small reply can't be allocated does the host get no bytes (an undecodable reply), never an
// abort of the process.
func cBytes(value []byte) C.pp_bytes {
	if len(value) == 0 {
		return C.pp_bytes{}
	}
	if out, ok := tryCBytes(value); ok {
		return out
	}
	out, _ := tryCBytes(ffi.AllocationFailedReply(len(value)))
	return out
}

func tryCBytes(value []byte) (C.pp_bytes, bool) {
	ptr := C.pp_copy_bytes(unsafe.Pointer(&value[0]), C.size_t(len(value)))
	if ptr == nil {
		return C.pp_bytes{}, false
	}
	return C.pp_bytes{ptr: ptr, len: C.int64_t(len(value))}, true
}

//export pp_core_open
func pp_core_open(config C.pp_bytes, onEvent C.pp_event_fn, onHost C.pp_host_fn, ctx unsafe.Pointer) (handle C.int64_t) {
	defer func() {
		if recover() != nil {
			handle = C.int64_t(ffi.OpenPanic)
		}
	}()
	host := ffi.Host{
		Event: func(event []byte) {
			if len(event) == 0 {
				return
			}
			// Valid for the callback only; the host copies it. A submit's CallResult is as large as its reply, so a
			// refused malloc delivers the call answered reply_too_large instead (as cBytes does for pp_core_call),
			// never C.CBytes's abort of the process; another event it can't copy is dropped.
			buffer, ok := tryCBytes(event)
			if !ok {
				stand := ffi.AllocationFailedEvent(event)
				if len(stand) == 0 {
					return
				}
				if buffer, ok = tryCBytes(stand); !ok {
					return
				}
			}
			C.pp_invoke_event(onEvent, ctx, buffer.ptr, buffer.len)
			C.free(unsafe.Pointer(buffer.ptr))
		},
	}
	if onHost != nil {
		host.Request = func(request []byte, token uint64) {
			buffer := C.CBytes(request)
			C.pp_invoke_host(onHost, ctx, (*C.uint8_t)(buffer), C.int64_t(len(request)), C.uint64_t(token))
			C.free(buffer)
		}
	}
	if onEvent == nil {
		host.Event = nil
	}
	return C.int64_t(ffi.Open(goBytes(config), host))
}

//export pp_core_call
func pp_core_call(h C.int64_t, request C.pp_bytes) (out C.pp_bytes) {
	defer func() {
		if recover() != nil {
			out = cBytes([]byte(`{"ok":false,"error":{"code":"panic","message":"panic at the pp_core_call export"}}`))
		}
	}()
	return cBytes(ffi.Call(int64(h), goBytes(request)))
}

//export pp_core_submit
func pp_core_submit(h C.int64_t, callID C.uint64_t, request C.pp_bytes) {
	// A panic here still answers the call: the host's submit waits for its CallResult.
	defer func() {
		if r := recover(); r != nil {
			ffi.SubmitPanicked(int64(h), uint64(callID), "pp_core_submit", r)
		}
	}()
	ffi.Submit(int64(h), uint64(callID), goBytes(request))
}

//export pp_core_host_reply
func pp_core_host_reply(h C.int64_t, replyToken C.uint64_t, response C.pp_bytes) {
	defer func() { _ = recover() }()
	ffi.HostReply(int64(h), uint64(replyToken), goBytes(response))
}

//export pp_core_lifecycle
func pp_core_lifecycle(h C.int64_t, state C.int32_t) {
	defer func() { _ = recover() }()
	ffi.Lifecycle(int64(h), int32(state))
}

//export pp_core_free
func pp_core_free(b C.pp_bytes) {
	if b.ptr != nil {
		C.free(unsafe.Pointer(b.ptr))
	}
}

//export pp_core_close
func pp_core_close(h C.int64_t) {
	defer func() { _ = recover() }()
	ffi.Close(int64(h))
}
