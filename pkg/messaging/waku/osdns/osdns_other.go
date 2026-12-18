//go:build !((android || ios) && cgo)

package osdns

import "errors"

const supported = false

func lookupTXT(string) ([]string, error) {
	return nil, errors.New("osdns: not supported on this platform")
}
