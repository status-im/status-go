package chain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/vm"
)

type codedError struct {
	code    int
	message string
}

func (e codedError) Error() string  { return e.message }
func (e codedError) ErrorCode() int { return e.code }

func TestVMErrorsStopTheFallback(t *testing.T) {
	for _, err := range []error{
		vm.ErrExecutionReverted,
		errors.New("invalid opcode: INVALID"),
		errors.New("stack underflow (0 <=> 2)"),
		errors.New("stack limit reached 1024 (1023)"),
		codedError{-32015, "VM execution error."},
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
