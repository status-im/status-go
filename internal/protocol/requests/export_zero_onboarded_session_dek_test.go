package requests

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExportZeroOnboardedSessionDEKValidate(t *testing.T) {
	require.ErrorIs(t, (&ExportZeroOnboardedSessionDEK{}).Validate(), ErrExportZeroOnboardedSessionDEKInvalidKeyUID)
	require.NoError(t, (&ExportZeroOnboardedSessionDEK{KeyUID: "0xkey"}).Validate())
}
