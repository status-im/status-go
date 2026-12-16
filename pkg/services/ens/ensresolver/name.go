package ensresolver

import (
	"fmt"
	"strings"

	"github.com/adraffy/go-ens-normalize/ensip15"
)

// NormalizeName returns the ENSIP-15 normalized form of an ENS name.
func NormalizeName(name string) (string, error) {
	return ensip15.Shared().Normalize(name)
}

// ValidateName accepts a normalized ENS name ending with .eth.
func ValidateName(username string) error {
	if !strings.HasSuffix(username, ".eth") || len(username) == len(".eth") {
		return fmt.Errorf("user name must be a valid ENS name ending with .eth")
	}
	normalized, err := NormalizeName(username)
	if err != nil {
		return fmt.Errorf("user name must be a valid ENS name ending with .eth: %w", err)
	}
	if normalized != username {
		return fmt.Errorf("user name must be normalized: %s", normalized)
	}
	// Make sure the username does not end with .stateofus.eth.stateofus.eth, which happens due to a bug in some older clients
	if strings.HasSuffix(username, ".stateofus.eth.stateofus.eth") {
		return fmt.Errorf("user name must not have a duplicated domain")
	}
	return nil
}
