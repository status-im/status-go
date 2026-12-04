package requests

import (
	"github.com/status-im/status-go/pkg/services/pairing"
)

type InputConnectionStringForResyncing struct {
	ConnectionString string `json:"connectionString" validate:"required"`
}

func (r *InputConnectionStringForResyncing) Validate() error {
	return pairing.ValidateStruct(r)
}
