//go:build !((android || ios) && cgo)

package osdns

import "errors"

const supported = false

func queryTXT(string) ([]byte, error) {
	return nil, errors.New("osdns: not supported on this platform")
}
