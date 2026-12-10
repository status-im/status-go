package connector

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gethrpc "github.com/ethereum/go-ethereum/rpc"

	noderpc "github.com/status-im/status-go/pkg/backend/node/rpc"
	persistence "github.com/status-im/status-go/pkg/services/connector/database"
)

// The API methods a caller outside the process may reach.
var methodsOpenToUntrustedCallers = map[string]bool{
	"CallRPC": true,
}

func TestAPIRejectsUntrustedCallers(t *testing.T) {
	state := setupTests(t)
	contextType := reflect.TypeOf((*context.Context)(nil)).Elem()

	api := reflect.ValueOf(state.api)
	for i := 0; i < api.NumMethod(); i++ {
		name := api.Type().Method(i).Name
		if methodsOpenToUntrustedCallers[name] {
			continue
		}
		method := api.Method(i)

		t.Run(name, func(t *testing.T) {
			signature := method.Type()
			require.True(t, signature.NumIn() > 0 && signature.In(0) == contextType,
				"the method takes no context, so it cannot tell who calls it")

			args := make([]reflect.Value, signature.NumIn())
			args[0] = reflect.ValueOf(state.ctx)
			for j := 1; j < signature.NumIn(); j++ {
				args[j] = reflect.Zero(signature.In(j))
			}

			var results []reflect.Value
			require.NotPanics(t, func() { results = method.Call(args) })
			require.NotEmpty(t, results)

			err, _ := results[len(results)-1].Interface().(error)
			require.ErrorIs(t, err, ErrNotAllowedForUntrustedConnection)
		})
	}
}

func TestGetWCActiveSessionsOmitsSessionKey(t *testing.T) {
	state := setupTests(t)

	const symKey = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"
	now := time.Now().Unix()
	err := persistence.UpsertDApp(state.walletDb, &persistence.DApp{
		URL:      "https://dapp.test",
		Name:     "dapp",
		ClientID: persistence.WCClientID,
	})
	require.NoError(t, err)
	err = persistence.UpsertWCSession(state.walletDb, "topic", "{}", now+3600, "pairing-topic", "https://dapp.test", symKey, now)
	require.NoError(t, err)

	sessions, err := state.api.GetWCActiveSessions(state.trustedCtx, now)
	require.NoError(t, err)
	require.Len(t, sessions, 1)

	response, err := json.Marshal(sessions)
	require.NoError(t, err)
	require.NotContains(t, string(response), symKey)
}

// The app reaches the API through the node's in-process RPC call.
func TestInProcessRPCCallIsTrusted(t *testing.T) {
	state := setupTests(t)

	server := gethrpc.NewServer()
	t.Cleanup(server.Stop)
	for _, api := range state.service.APIs() {
		require.NoError(t, server.RegisterName(api.Namespace, api.Service))
	}

	codec := noderpc.NewSingleRequestCodec(`{"jsonrpc":"2.0","id":1,"method":"connector_getPermittedDAppsList","params":[]}`)
	server.ServeCodec(codec.GethCodec(), 0)

	var response struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(codec.Output()), &response))
	require.Empty(t, response.Error, codec.Output())
	require.NotEmpty(t, response.Result, codec.Output())
}
