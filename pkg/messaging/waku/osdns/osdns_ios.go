//go:build ios && cgo

package osdns

/*
#cgo LDFLAGS: -lresolv
#include <resolv.h>
#include <stdlib.h>
#include <string.h>

static int status_query_txt(const char* name, unsigned char* answer, int size) {
	struct __res_state state;
	memset(&state, 0, sizeof(state));
	if (res_ninit(&state) != 0) return -1;
	int n = res_nquery(&state, name, ns_c_in, ns_t_txt, answer, size);
	res_ndestroy(&state);
	return n;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

const supported = true

func queryTXT(domain string) ([]byte, error) {
	name := C.CString(domain)
	defer C.free(unsafe.Pointer(name))
	answer := make([]byte, maxAnswerSize)
	n := C.status_query_txt(name, (*C.uchar)(unsafe.Pointer(&answer[0])), C.int(len(answer)))
	if n < 0 {
		return nil, fmt.Errorf("res_nquery %s failed", domain)
	}
	return answer[:n], nil
}
