package chain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/vm"
)

func TestVMErrorsStopTheFallback(t *testing.T) {
	for _, err := range []error{
		vm.ErrExecutionReverted,
		errors.New("invalid opcode: INVALID"),
		errors.New("stack underflow (0 <=> 2)"),
		errors.New("stack limit reached 1024 (1023)"),
	} {
		require.True(t, isVMError(err), err.Error())
	}
	for _, err := range []error{
		errors.New("header not found"),
		errors.New("invalid opcode: PUSH0"),
		errors.New("invalid opcode: opcode 0xc not defined"),
	} {
		require.False(t, isVMError(err), err.Error())
	}
}
