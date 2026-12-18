//go:build android && cgo

package osdns

/*
#cgo LDFLAGS: -landroid
#include <android/multinetwork.h>
#include <arpa/nameser.h>
#include <poll.h>
#include <stdlib.h>

static int status_query_txt(const char* name, uint8_t* answer, size_t size, int timeout_ms) {
	int fd = android_res_nquery(NETWORK_UNSPECIFIED, name, ns_c_in, ns_t_txt, 0);
	if (fd < 0) return fd;
	struct pollfd p = { .fd = fd, .events = POLLIN };
	if (poll(&p, 1, timeout_ms) <= 0) {
		android_res_cancel(fd);
		return -110; // ETIMEDOUT
	}
	int rcode = 0;
	return android_res_nresult(fd, &rcode, answer, size);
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
	answer := make([]byte, maxAnswerSize)
	n := int(C.status_query_txt(name, (*C.uint8_t)(unsafe.Pointer(&answer[0])), C.size_t(len(answer)), queryTimeoutMs))
	if n < 0 {
		return nil, fmt.Errorf("android_res_nquery %s: errno %d", domain, -n)
	}
	if n > len(answer) {
		return nil, fmt.Errorf("android_res_nquery %s: answer of %d bytes does not fit", domain, n)
	}
	return parseTXT(answer[:n])
}
