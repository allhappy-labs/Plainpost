//go:build darwin && cgo

package main

// The Apple platforms' resolver for provider detection's MX and SRV lookups (core/provider/systemdns): DNS-SD to
// mDNSResponder. It lives here because this is the core's one cgo package (internal/boundary); init sets it as
// systemdns's Platform, so the archive both apps link resolves through the system and the Sync Node never builds it.

/*
#include <dns_sd.h>
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/select.h>
#include <sys/time.h>

// One query's answers: each record's data as a 2-byte big-endian length and the bytes.
typedef struct {
	unsigned char *buf;
	size_t len, cap;
	int err;  // a DNSServiceErrorType, or -1 when the buffer couldn't grow
	int done;
	uint16_t rrtype;
} pp_answers;

static void pp_append(pp_answers *a, const void *rdata, uint16_t rdlen) {
	size_t need = a->len + 2 + (size_t)rdlen;
	if (need > a->cap) {
		size_t cap = a->cap ? a->cap * 2 : 512;
		while (cap < need) cap *= 2;
		unsigned char *buf = realloc(a->buf, cap);
		if (buf == NULL) { a->err = -1; a->done = 1; return; }
		a->buf = buf;
		a->cap = cap;
	}
	a->buf[a->len] = (unsigned char)(rdlen >> 8);
	a->buf[a->len + 1] = (unsigned char)(rdlen & 0xff);
	memcpy(a->buf + a->len + 2, rdata, rdlen);
	a->len = need;
}

static void DNSSD_API pp_reply(DNSServiceRef ref, DNSServiceFlags flags, uint32_t iface,
	DNSServiceErrorType err, const char *fullname, uint16_t rrtype, uint16_t rrclass,
	uint16_t rdlen, const void *rdata, uint32_t ttl, void *context) {
	pp_answers *a = context;
	if (a->done) return;
	if (err != kDNSServiceErr_NoError) {
		// kDNSServiceErr_NoSuchRecord: the negative answer ReturnIntermediates asks for.
		a->err = err;
		a->done = 1;
		return;
	}
	// ReturnIntermediates also hands over the CNAMEs on the way: keep waiting for the type asked.
	if (rrtype != a->rrtype) return;
	if (flags & kDNSServiceFlagsAdd) pp_append(a, rdata, rdlen);
	if (!(flags & kDNSServiceFlagsMoreComing)) a->done = 1;
}

// Asks mDNSResponder for name's records of rrtype, waiting at most timeout_ms. Returns 0 with the
// answers in *a, ETIMEDOUT, or another errno; a DNS-SD error is in a->err.
static int pp_query(const char *name, uint16_t rrtype, int timeout_ms, pp_answers *a) {
	DNSServiceRef ref = NULL;
	a->rrtype = rrtype;
	DNSServiceErrorType err = DNSServiceQueryRecord(&ref, kDNSServiceFlagsReturnIntermediates, 0,
		name, rrtype, kDNSServiceClass_IN, pp_reply, a);
	if (err != kDNSServiceErr_NoError) {
		a->err = err;
		return 0;
	}
	int fd = DNSServiceRefSockFD(ref);
	struct timeval start, now;
	gettimeofday(&start, NULL);
	int result = 0;
	while (!a->done) {
		gettimeofday(&now, NULL);
		long elapsed = (now.tv_sec - start.tv_sec) * 1000L + (now.tv_usec - start.tv_usec) / 1000L;
		long left = timeout_ms - elapsed;
		if (left <= 0) { result = ETIMEDOUT; break; }
		fd_set read;
		FD_ZERO(&read);
		FD_SET(fd, &read);
		struct timeval wait = { left / 1000, (left % 1000) * 1000 };
		int ready = select(fd + 1, &read, NULL, NULL, &wait);
		if (ready < 0) {
			if (errno == EINTR) continue;
			result = errno;
			break;
		}
		if (ready == 0) { result = ETIMEDOUT; break; }
		err = DNSServiceProcessResult(ref);
		if (err != kDNSServiceErr_NoError) {
			a->err = err;
			break;
		}
	}
	DNSServiceRefDeallocate(ref);
	return result;
}
*/
import "C"

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/provider/systemdns"
)

func init() { systemdns.SetPlatform(dnssd{}) }

// dnssd is systemdns.Platform over DNS-SD.
type dnssd struct{}

// defaultTimeout bounds a lookup whose context has no deadline.
const defaultTimeout = 5 * time.Second

func (dnssd) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	rdata, err := query(ctx, name, systemdns.TypeMX)
	if err != nil {
		return nil, err
	}
	return systemdns.MXRecords(rdata), nil
}

func (dnssd) LookupSRV(ctx context.Context, name string) (string, []*net.SRV, error) {
	rdata, err := query(ctx, name, systemdns.TypeSRV)
	if err != nil {
		return "", nil, err
	}
	name, records := systemdns.SRVRecords(name, rdata)
	return name, records, nil
}

// query runs the blocking DNS-SD query off the caller, so a context that ends
// first returns at once; the query itself still stops at the deadline.
func query(ctx context.Context, name string, rrtype uint16) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, dnsError(name, err.Error(), false, errors.Is(err, context.DeadlineExceeded))
	}
	timeout := defaultTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	type answer struct {
		rdata [][]byte
		err   error
	}
	done := make(chan answer, 1)
	safego.Go("systemdns: query", safego.FaultFrom(ctx), func() {
		rdata, err := blockingQuery(name, rrtype, timeout)
		done <- answer{rdata, err}
	})
	select {
	case a := <-done:
		return a.rdata, a.err
	case <-ctx.Done():
		err := ctx.Err()
		return nil, dnsError(name, err.Error(), false, errors.Is(err, context.DeadlineExceeded))
	}
}

func blockingQuery(name string, rrtype uint16, timeout time.Duration) ([][]byte, error) {
	milliseconds := timeout.Milliseconds()
	if milliseconds < 1 {
		milliseconds = 1
	}
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var a C.pp_answers
	defer C.free(unsafe.Pointer(a.buf))
	code := C.pp_query(cName, C.uint16_t(rrtype), C.int(milliseconds), &a)
	switch {
	case code == C.ETIMEDOUT:
		return nil, dnsError(name, "i/o timeout", false, true)
	case code != 0:
		return nil, dnsError(name, syscall.Errno(code).Error(), false, false)
	case a.err == C.kDNSServiceErr_NoSuchRecord:
		return nil, dnsError(name, "no such host", true, false)
	case a.err != C.kDNSServiceErr_NoError:
		return nil, dnsError(name, "DNS-SD error "+strconv.Itoa(int(a.err)), false, false)
	}
	return split(C.GoBytes(unsafe.Pointer(a.buf), C.int(a.len))), nil
}

// split undoes pp_append's framing.
func split(buf []byte) [][]byte {
	var out [][]byte
	for len(buf) >= 2 {
		n := int(binary.BigEndian.Uint16(buf))
		if len(buf) < 2+n {
			break
		}
		out = append(out, buf[2:2+n])
		buf = buf[2+n:]
	}
	return out
}

func dnsError(name, message string, notFound, timeout bool) error {
	return &net.DNSError{Err: message, Name: name, IsNotFound: notFound, IsTimeout: timeout}
}
