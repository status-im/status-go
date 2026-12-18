//go:build ios && cgo

package osdns

/*
#include <dns_sd.h>
#include <poll.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

// Each TXT record's RDATA goes into buf as a 2-byte big-endian length and the bytes.
typedef struct {
	unsigned char* buf;
	int size;
	int used;
	int records;
	int done;
	DNSServiceErrorType err;
} status_txt_result;

static void status_txt_reply(DNSServiceRef ref, DNSServiceFlags flags, uint32_t iface,
		DNSServiceErrorType err, const char* fullname, uint16_t rrtype, uint16_t rrclass,
		uint16_t rdlen, const void* rdata, uint32_t ttl, void* context) {
	status_txt_result* r = context;
	if (err != kDNSServiceErr_NoError) {
		r->err = err;
		r->done = 1;
		return;
	}
	if ((flags & kDNSServiceFlagsAdd) && rrtype == kDNSServiceType_TXT) {
		if (r->used + 2 + rdlen > r->size) {
			r->err = kDNSServiceErr_NoMemory;
			r->done = 1;
			return;
		}
		r->buf[r->used] = rdlen >> 8;
		r->buf[r->used + 1] = rdlen & 0xff;
		memcpy(r->buf + r->used + 2, rdata, rdlen);
		r->used += 2 + rdlen;
		r->records++;
	}
	if (!(flags & kDNSServiceFlagsMoreComing) && r->records > 0) r->done = 1;
}

static int status_query_txt(const char* name, unsigned char* buf, int size, int timeout_ms) {
	status_txt_result r = { buf, size, 0, 0, 0, kDNSServiceErr_NoError };
	DNSServiceRef ref = NULL;
	DNSServiceErrorType err = DNSServiceQueryRecord(&ref, kDNSServiceFlagsReturnIntermediates, 0,
		name, kDNSServiceType_TXT, kDNSServiceClass_IN, status_txt_reply, &r);
	if (err != kDNSServiceErr_NoError) return err < 0 ? err : -1;
	struct pollfd p = { .fd = DNSServiceRefSockFD(ref), .events = POLLIN };
	struct timespec start, now;
	clock_gettime(CLOCK_MONOTONIC, &start);
	while (!r.done) {
		clock_gettime(CLOCK_MONOTONIC, &now);
		int left = timeout_ms - (int)((now.tv_sec - start.tv_sec) * 1000 + (now.tv_nsec - start.tv_nsec) / 1000000);
		if (left <= 0 || poll(&p, 1, left) <= 0) {
			r.err = kDNSServiceErr_Timeout;
			break;
		}
		err = DNSServiceProcessResult(ref);
		if (err != kDNSServiceErr_NoError) {
			r.err = err;
			break;
		}
	}
	DNSServiceRefDeallocate(ref);
	if (r.err != kDNSServiceErr_NoError) return r.err < 0 ? r.err : -1;
	return r.used;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

const supported = true

const queryTimeoutMs = 10000

func lookupTXT(domain string) ([]string, error) {
	name := C.CString(domain)
	defer C.free(unsafe.Pointer(name))
	buf := make([]byte, maxAnswerSize)
	n := int(C.status_query_txt(name, (*C.uchar)(unsafe.Pointer(&buf[0])), C.int(len(buf)), queryTimeoutMs))
	if n < 0 {
		return nil, fmt.Errorf("DNSServiceQueryRecord %s: error %d", domain, n)
	}
	if n > len(buf) {
		return nil, fmt.Errorf("DNSServiceQueryRecord %s: answer of %d bytes does not fit", domain, n)
	}
	return splitTXTRecords(buf[:n])
}
