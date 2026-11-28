package requests

import "errors"

var ErrExportZeroOnboardedSessionDEKInvalidKeyUID = errors.New("export-zero-onboarded-session-dek: no keyUID provided")

type ExportZeroOnboardedSessionDEK struct {
	KeyUID string `json:"keyUID"`
}

func (r *ExportZeroOnboardedSessionDEK) Validate() error {
	if len(r.KeyUID) == 0 {
		return ErrExportZeroOnboardedSessionDEKInvalidKeyUID
	}
	return nil
}
