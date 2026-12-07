package statusgo

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"time"
	"unsafe"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	"github.com/status-im/zxcvbn-go"
	"github.com/status-im/zxcvbn-go/scoring"

	"github.com/status-im/extkeys"

	abi_spec "github.com/status-im/status-go/internal/abi-spec"
	accscommon "github.com/status-im/status-go/internal/accounts-management/common"
	"github.com/status-im/status-go/internal/accounts-management/keystore"
	"github.com/status-im/status-go/internal/crypto"
	types "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/images"
	logutils "github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/logutils/callog"
	"github.com/status-im/status-go/internal/logutils/requestlog"
	"github.com/status-im/status-go/internal/protocol"
	identityUtils "github.com/status-im/status-go/internal/protocol/identity"
	"github.com/status-im/status-go/internal/protocol/identity/alias"
	"github.com/status-im/status-go/internal/protocol/identity/colorhash"
	"github.com/status-im/status-go/internal/protocol/identity/emojihash"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/signal"
	m_requests "github.com/status-im/status-go/mobile/requests"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/backend"
	"github.com/status-im/status-go/pkg/messaging"
	"github.com/status-im/status-go/pkg/multiformat"
	"github.com/status-im/status-go/pkg/services/media"
	"github.com/status-im/status-go/pkg/services/pairing"
	"github.com/status-im/status-go/pkg/services/personal"
	"github.com/status-im/status-go/pkg/services/typeddata"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

func call(fn any, params ...any) any {
	return callog.Call(logutils.ZapLogger(), requestlog.GetRequestLogger(), fn, params...)
}

func callWithResponse(fn any, params ...any) string {
	return callog.CallWithResponse(logutils.ZapLogger(), requestlog.GetRequestLogger(), fn, params...)
}

type InitializeApplicationResponse struct {
	Accounts []multiaccounts.Account `json:"accounts"`
}

func InitializeApplication(requestJSON string) string {
	// NOTE: InitializeApplication is logs the call on its own rather than using `callWithResponse`,
	//       because the API logging is enabled during this exact call.
	defer callog.Recover(logutils.ZapLogger())

	startTime := time.Now()
	response := initializeApplication(requestJSON)
	callog.LogCall(
		requestlog.GetRequestLogger(),
		"InitializeApplication",
		requestJSON,
		response,
		startTime,
	)

	return response
}

func initializeApplication(requestJSON string) string {
	var request requests.InitializeApplication
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	err = initializeLogging(&request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = os.MkdirAll(request.DataDir, 0700)
	if err != nil {
		return makeJSONResponse(err)
	}

	statusBackend.SetMediaServerOptions(
		request.MediaServerAddress,
		request.MediaServerEnableTLS,
		request.MediaServerAdvertizeHost,
		request.MediaServerAdvertizePort,
	)
	statusBackend.UpdateRootDataDir(request.DataDir)

	err = statusBackend.OpenAccounts()
	if err != nil {
		return makeJSONResponse(err)
	}
	accs, err := statusBackend.GetAccounts()
	if err != nil {
		return makeJSONResponse(err)
	}

	statusBackend.SetSentryDSN(request.SentryDSN)

	if request.WakuFleetsConfigFilePath != "" {
		err = params.LoadWakuFleetsFromFile(request.WakuFleetsConfigFilePath)
		if err != nil {
			return makeJSONResponse(err)
		}
	}

	if envFleetConfig := os.Getenv("STATUS_FLEET_CONFIG_FILE"); envFleetConfig != "" && request.WakuFleetsConfigFilePath == "" {
		err = params.LoadWakuFleetsFromFile(envFleetConfig)
		if err != nil {
			return makeJSONResponse(err)
		}
	}

	messagingBackend := request.MessagingBackend
	if messagingBackend == "" {
		messagingBackend = os.Getenv("STATUS_MESSAGING_BACKEND")
	}
	if _, err := messaging.ParseBackend(messagingBackend); err != nil {
		return makeJSONResponse(err)
	}
	statusBackend.SetMessagingBackend(messagingBackend)

	if request.PushFleetsConfigFilePath != "" {
		err = params.LoadPushFleetsFromFile(request.PushFleetsConfigFilePath)
		if err != nil {
			return makeJSONResponse(err)
		}
	}

	for i, acc := range accs {
		for j, images := range acc.Images {
			accs[i].Images[j].LocalURL = statusBackend.StatusNode().MediaServer().MakeAccountImageURL(acc.KeyUID, images.Name, images.Clock)
		}
	}

	response := &InitializeApplicationResponse{
		Accounts: accs,
	}
	data, err := json.Marshal(response)
	if err != nil {
		return makeJSONResponse(err)
	}
	return string(data)
}

func initializeLogging(request *requests.InitializeApplication) error {
	if request.LogDir == "" {
		request.LogDir = request.DataDir
	}

	preLoginLog := statusBackend.PreLoginLog()
	preLoginLog.SetEnabled(request.LogEnabled)
	if request.LogLevel != "" {
		// ignore the error since it's already validated
		_ = preLoginLog.SetLevel(request.LogLevel)
	}

	err := os.MkdirAll(request.LogDir, 0700)
	if err != nil {
		return err
	}

	preLoginLog.SetLogDir(request.LogDir)

	logSettings := preLoginLog.ConvertToLogSettings()
	err = logutils.OverrideRootLoggerWithConfig(logSettings)
	if err != nil {
		return err
	}

	logutils.ZapLogger().Info("logging initialised",
		zap.Any("logSettings", logSettings),
		zap.Bool("APILoggingEnabled", request.APILoggingEnabled),
	)

	if request.APILoggingEnabled {
		logRequestsFile := path.Join(request.LogDir, backend.DefaultAPILogFile)
		err = requestlog.ConfigureAndEnableRequestLogging(logRequestsFile)
		if err != nil {
			return err
		}
	}

	if request.MetricsEnabled {
		// Start metrics server
		err := statusBackend.StartPrometheusMetricsServer(request.MetricsAddress)
		if err != nil {
			return err
		}
		logutils.ZapLogger().Info("metrics prometheus server started", zap.String("address", request.MetricsAddress))
	}

	return nil
}

// Deprecated: Use InitializeApplication instead.
func OpenAccounts(datadir string) string {
	return callWithResponse(openAccounts, datadir)
}

// CloseAccounts closes the multiaccounts database.
//
// The next InitializeApplication or OpenAccounts opens the directory it is given, which
// is what a host that changes its data directory without restarting the process needs.
// Without it a new directory keeps returning the accounts of the first one, because
// OpenAccounts opens the database only once. See StatusBackend.CloseAccounts.
func CloseAccounts() string {
	return callWithResponse(closeAccounts)
}

func closeAccounts() string {
	if err := statusBackend.CloseAccounts(); err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(nil)
}

// DEPRECATED: use InitializeApplication
// openAccounts opens database and returns accounts list.
func openAccounts(datadir string) string {
	statusBackend.UpdateRootDataDir(datadir)
	err := statusBackend.OpenAccounts()
	if err != nil {
		return makeJSONResponse(err)
	}
	accs, err := statusBackend.GetAccounts()
	if err != nil {
		return makeJSONResponse(err)
	}
	data, err := json.Marshal(accs)
	if err != nil {
		return makeJSONResponse(err)
	}
	return string(data)
}

func ExtractGroupMembershipSignatures(signaturePairsStr string) string {
	return callWithResponse(extractGroupMembershipSignatures, signaturePairsStr)
}

// ExtractGroupMembershipSignatures extract public keys from tuples of content/signature.
func extractGroupMembershipSignatures(signaturePairsStr string) string {
	var signaturePairs [][2]string

	if err := json.Unmarshal([]byte(signaturePairsStr), &signaturePairs); err != nil {
		return makeJSONResponse(err)
	}

	identities, err := statusBackend.ExtractGroupMembershipSignatures(signaturePairs)
	if err != nil {
		return makeJSONResponse(err)
	}

	data, err := json.Marshal(struct {
		Identities []string `json:"identities"`
	}{Identities: identities})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(data)
}

func SignGroupMembership(content string) string {
	return callWithResponse(signGroupMembership, content)
}

// signGroupMembership signs a string containing group membership information.
func signGroupMembership(content string) string {
	signature, err := statusBackend.SignGroupMembership(content)
	if err != nil {
		return makeJSONResponse(err)
	}

	data, err := json.Marshal(struct {
		Signature string `json:"signature"`
	}{Signature: signature})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(data)
}

func GetNodeConfig() string {
	return callWithResponse(getNodeConfig)
}

// getNodeConfig returns the current config of the Status node
func getNodeConfig() string {
	conf, err := statusBackend.GetNodeConfig()
	if err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(conf)
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

func GetActiveAccount() string {
	return callWithResponse(getActiveAccount)
}

func getActiveAccount() string {
	acc, err := statusBackend.GetActiveAccount()
	if err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(acc)
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

// GetLoginState returns {"state":"none"|"inProgress"|"loggedIn","seq":N}, with "account"
// (shaped as GetActiveAccount) when logged in, and "endingLoggedOut":true while a login
// logged out as it ran still tears down. Logins are refused until that teardown ends,
// which sends node.stopped only if its node ran: otherwise poll until the field clears.
func GetLoginState() string {
	return callWithResponse(getLoginState)
}

func getLoginState() string {
	respJSON, err := json.Marshal(statusBackend.LoginState())
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

func KeyUID() string {
	return callWithResponse(keyUID)
}

func keyUID() string {
	respJSON, err := json.Marshal(&APIKeyUIDResponse{KeyUID: statusBackend.KeyUID()})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

func CallRPC(inputJSON string) string {
	return callRPC(inputJSON)
}

// callRPC calls public APIs via RPC.
func callRPC(inputJSON string) string {
	return callWithResponse(statusBackend.StatusNode().CallInProcessRPC, inputJSON)
}

// Deprecated: Use CallRPC instead, the behaviour is the same.
func CallPrivateRPC(inputJSON string) string {
	return callRPC(inputJSON)
}

func MigrateKeyStoreDirV2(requestJSON string) string {
	return callWithResponse(migrateKeyStoreDirV2, requestJSON)
}

func migrateKeyStoreDirV2(requestJSON string) string {
	var request requests.MigrateKeystoreDir
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	err = statusBackend.AccountsManager().MigrateKeyStoreDir(request.NewDir)
	return makeJSONResponse(err)
}

// Deprecated: Use MigrateKeyStoreDirV2 instead
func MigrateKeyStoreDir(accountData, password, oldDir, newDir string) string {
	return migrateKeyStoreDir(newDir)
}

// migrateKeyStoreDir migrates key files to a new directory
func migrateKeyStoreDir(newDir string) string {
	err := statusBackend.AccountsManager().MigrateKeyStoreDir(newDir)
	return makeJSONResponse(err)
}

// login deprecated as Login and LoginWithConfig are deprecated
func login(accountData, password, configJSON string) (uint64, error) {
	var account multiaccounts.Account
	err := json.Unmarshal([]byte(accountData), &account)
	if err != nil {
		return 0, err
	}

	var conf params.NodeConfig
	if configJSON != "" {
		err = json.Unmarshal([]byte(configJSON), &conf)
		if err != nil {
			return 0, err
		}
	}

	seq, err := statusBackend.AcceptLoginRequest()
	if err != nil {
		return 0, err
	}
	runAsync(func() error {
		logutils.ZapLogger().Debug("start a node with account", zap.String("key-uid", account.KeyUID))
		if err := statusBackend.CheckLoginRequest(seq); err != nil {
			return err
		}
		err := statusBackend.UpdateNodeConfigFleet(account, password, &conf)
		if err != nil {
			logutils.ZapLogger().Error("failed to update node config fleet", zap.String("key-uid", logutils.TruncateWithDot(account.KeyUID)), zap.Error(err))
			return statusBackend.LoginFailed(seq, err)
		}

		err = statusBackend.StartNodeWithAccount(seq, account, password, &conf, nil)
		if err != nil {
			logutils.ZapLogger().Error("failed to start a node", zap.String("key-uid", logutils.TruncateWithDot(account.KeyUID)), zap.Error(err))
			return err
		}
		logutils.ZapLogger().Debug("started a node with", zap.String("key-uid", account.KeyUID))
		return nil
	})

	return seq, nil
}

// Login loads a key file (for a given address), tries to decrypt it using the password,
// to verify ownership if verified, purges all the previous identities from Whisper,
// and injects verified key as shh identity.
//
// Deprecated: Use LoginAccount instead.
func Login(accountData, password string) string {
	seq, err := login(accountData, password, "")
	if err != nil {
		return makeJSONResponse(err)
	}
	return makeLoginResponse(seq)
}

// LoginWithConfig loads a key file (for a given address), tries to decrypt it using the password,
// to verify ownership if verified, purges all the previous identities from Whisper,
// and injects verified key as shh identity. It then updates the accounts node db configuration
// mergin the values received in the configJSON parameter
//
// Deprecated: Use LoginAccount instead.
func LoginWithConfig(accountData, password, configJSON string) string {
	seq, err := login(accountData, password, configJSON)
	if err != nil {
		return makeJSONResponse(err)
	}
	return makeLoginResponse(seq)
}

func CreateAccountAndLogin(requestJSON string) string {
	return callWithResponse(createAccountAndLogin, requestJSON)
}

func createAccountAndLogin(requestJSON string) string {
	var request requests.CreateAccount
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate(&requests.CreateAccountValidation{
		AllowEmptyDisplayName: true,
	})
	if err != nil {
		return makeJSONResponse(err)
	}

	seq, err := statusBackend.AcceptLoginRequest()
	if err != nil {
		return makeJSONResponse(err)
	}
	runAsync(func() error {
		logutils.ZapLogger().Debug("starting a node and creating config")
		_, err := statusBackend.CreateAccountAndLogin(seq, &request)
		if err != nil {
			logutils.ZapLogger().Error("failed to create account", zap.Error(err))
			return statusBackend.LoginFailed(seq, err)
		}
		logutils.ZapLogger().Debug("started a node, and created account")
		return statusBackend.SetupLogSettings()
	})
	return makeLoginResponse(seq)
}

func AcceptTerms() string {
	return callWithResponse(acceptTerms)
}

func acceptTerms() string {
	err := statusBackend.AcceptTerms()
	return makeJSONResponse(err)
}

func LoginAccount(requestJSON string) string {
	return callWithResponse(loginAccount, requestJSON)
}

func loginAccount(requestJSON string) string {
	var request requests.Login
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	seq, err := statusBackend.AcceptLoginRequest()
	if err != nil {
		return makeJSONResponse(err)
	}
	runAsync(func() error {
		err := statusBackend.LoginAccount(seq, &request)
		if err != nil {
			logutils.ZapLogger().Error("loginAccount failed", zap.Error(err))
			return err
		}
		logutils.ZapLogger().Debug("loginAccount started node")
		return statusBackend.SetupLogSettings()
	})
	return makeLoginResponse(seq)
}

func RestoreAccountAndLogin(requestJSON string) string {
	return callWithResponse(restoreAccountAndLogin, requestJSON)
}

func restoreAccountAndLogin(requestJSON string) string {
	var request requests.RestoreAccount
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate(request.Keycard != nil)
	if err != nil {
		return makeJSONResponse(err)
	}

	seq, err := statusBackend.AcceptLoginRequest()
	if err != nil {
		return makeJSONResponse(err)
	}
	runAsync(func() error {
		logutils.ZapLogger().Debug("starting a node and restoring account")

		if request.Keycard != nil {
			_, err = statusBackend.RestoreKeycardAccountAndLogin(seq, &request)
		} else {
			_, err = statusBackend.RestoreAccountAndLogin(seq, &request)
		}

		if err != nil {
			logutils.ZapLogger().Error("failed to restore account", zap.Error(err))
			return statusBackend.LoginFailed(seq, err)
		}
		logutils.ZapLogger().Debug("started a node, and restored account")
		return statusBackend.SetupLogSettings()
	})

	return makeLoginResponse(seq)
}

// LoginWithKeycard initializes an account with a chat key and encryption key used for PFS.
// It purges all the previous identities from Whisper, and injects the key as shh identity.
// Deprecated: Use LoginAccount instead.
func LoginWithKeycard(accountData, password, keyHex string, configJSON string) string {
	var account multiaccounts.Account
	err := json.Unmarshal([]byte(accountData), &account)
	if err != nil {
		return makeJSONResponse(err)
	}
	var conf params.NodeConfig
	err = json.Unmarshal([]byte(configJSON), &conf)
	if err != nil {
		return makeJSONResponse(err)
	}
	seq, err := statusBackend.AcceptLoginRequest()
	if err != nil {
		return makeJSONResponse(err)
	}
	runAsync(func() error {
		logutils.ZapLogger().Debug("start a node with account", zap.String("key-uid", account.KeyUID))
		err := statusBackend.StartNodeWithKey(seq, account, password, keyHex, &conf)
		if err != nil {
			logutils.ZapLogger().Error("failed to start a node", zap.String("key-uid", logutils.TruncateWithDot(account.KeyUID)), zap.Error(err))
			return err
		}
		logutils.ZapLogger().Debug("started a node with", zap.String("key-uid", account.KeyUID))
		return nil
	})
	return makeLoginResponse(seq)
}

func Logout() string {
	return callWithResponse(logout)
}

// logout is equivalent to clearing whisper identities. The response carries the
// signal epoch of the backend session that starts with the logout.
func logout() string {
	signalEpoch, err := statusBackend.LogoutAndAdvanceSignalEpoch()
	errString := ""
	if err != nil {
		logutils.ZapLogger().Error("logout failed", zap.Error(err))
		errString = err.Error()
	}
	outBytes, _ := json.Marshal(LogoutResponse{Error: errString, SignalEpoch: signalEpoch})
	return string(outBytes)
}

// SignalEpoch returns the epoch stamped on signals the backend sends from now on.
func SignalEpoch() string {
	return callWithResponse(signalEpoch)
}

func signalEpoch() string {
	outBytes, _ := json.Marshal(SignalEpochResponse{SignalEpoch: signal.Epoch()})
	return string(outBytes)
}

func DeleteMultiaccount(requestJSON string) string {
	return callWithResponse(deleteMultiaccount, requestJSON)
}

func deleteMultiaccount(requestJSON string) string {
	var request requests.DeleteMultiaccount
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	err = statusBackend.DeleteMultiaccount(request.KeyUID, request.KeyStoreDir)
	return makeJSONResponse(err)
}

func SignMessage(rpcParams string) string {
	return callWithResponse(signMessage, rpcParams)
}

// signMessage unmarshals rpc params {data, address, password} and
// passes them onto backend.SignMessage.
func signMessage(rpcParams string) string {
	var params personal.SignParams
	err := json.Unmarshal([]byte(rpcParams), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	result, err := statusBackend.SignMessage(params)
	return prepareJSONResponse(result.String(), err)
}

// SignTypedData unmarshall data into TypedData, validate it and signs with selected account,
// if password matches selected account.
func SignTypedData(data, address, password string) string {
	return signTypedData(data, address, password)
}

func signTypedData(data, address, password string) string {
	var typed typeddata.TypedData
	err := json.Unmarshal([]byte(data), &typed)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	if err := typed.Validate(); err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	result, err := statusBackend.SignTypedData(typed, address, password)
	return prepareJSONResponse(result.String(), err)
}

// HashTypedData unmarshalls data into TypedData, validates it and hashes it.
//
//export HashTypedData
func HashTypedData(data string) string {
	return callWithResponse(hashTypedData, data)
}

func hashTypedData(data string) string {
	var typed typeddata.TypedData
	err := json.Unmarshal([]byte(data), &typed)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	if err := typed.Validate(); err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	result, err := statusBackend.HashTypedData(typed)
	return prepareJSONResponse(result.String(), err)
}

// SignTypedDataV4 unmarshall data into TypedData, validate it and signs with selected account,
// if password matches selected account.
//
//export SignTypedDataV4
func SignTypedDataV4(data, address, password string) string {
	return signTypedDataV4(data, address, password)
}

func signTypedDataV4(data, address, password string) string {
	var typed apitypes.TypedData
	err := json.Unmarshal([]byte(data), &typed)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	result, err := statusBackend.SignTypedDataV4(typed, address, password)
	return prepareJSONResponse(result.String(), err)
}

// HashTypedDataV4 unmarshalls data into TypedData, validates it and hashes it.
//
//export HashTypedDataV4
func HashTypedDataV4(data string) string {
	return callWithResponse(hashTypedDataV4, data)
}

func hashTypedDataV4(data string) string {
	var typed apitypes.TypedData
	err := json.Unmarshal([]byte(data), &typed)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	result, err := statusBackend.HashTypedDataV4(typed)
	return prepareJSONResponse(result.String(), err)
}

func Recover(rpcParams string) string {
	return callWithResponse(recoverWithRPCParams, rpcParams)
}

// recoverWithRPCParams unmarshals rpc params {signDataString, signedData} and passes
// them onto backend.
func recoverWithRPCParams(rpcParams string) string {
	var params personal.RecoverParams
	err := json.Unmarshal([]byte(rpcParams), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	addr, err := statusBackend.Recover(params)
	return prepareJSONResponse(addr.String(), err)
}

// SendTransactionWithChainID converts RPC args and calls backend.SendTransactionWithChainID.
func SendTransactionWithChainID(chainID int, txArgsJSON, password string) string {
	return sendTransactionWithChainID(chainID, txArgsJSON, password)
}

// sendTransactionWithChainID converts RPC args and calls backend.SendTransactionWithChainID.
func sendTransactionWithChainID(chainID int, txArgsJSON, password string) string {
	var params wallettypes.SendTxArgs
	err := json.Unmarshal([]byte(txArgsJSON), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	hash, err := statusBackend.SendTransactionWithChainID(uint64(chainID), params, password)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}
	return prepareJSONResponseWithCode(hash.String(), err, code)
}

// Deprecated: Use SendTransactionV2 instead.
func SendTransaction(txArgsJSON, password string) string {
	return sendTransaction(txArgsJSON, password)
}

// sendTransaction converts RPC args and calls backend.SendTransaction.
// Deprecated: Use sendTransactionV2 instead.
func sendTransaction(txArgsJSON, password string) string {
	var params wallettypes.SendTxArgs
	err := json.Unmarshal([]byte(txArgsJSON), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	hash, err := statusBackend.SendTransaction(params, password)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}
	return prepareJSONResponseWithCode(hash.String(), err, code)
}

func SendTransactionV2(requestJSON string) string {
	return callWithResponse(sendTransactionV2, requestJSON)
}

func sendTransactionV2(requestJSON string) string {
	var request requests.SendTransaction
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}

	err = request.Validate()
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}
	hash, err := statusBackend.SendTransactionWithChainID(request.TxArgs.FromChainID, request.TxArgs, request.Password)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}
	return prepareJSONResponseWithCode(hash.String(), err, code)
}

func SendTransactionWithSignature(txArgsJSON, sigString string) string {
	return callWithResponse(sendTransactionWithSignature, txArgsJSON, sigString)
}

// sendTransactionWithSignature converts RPC args and calls backend.SendTransactionWithSignature
func sendTransactionWithSignature(txArgsJSON, sigString string) string {
	var params wallettypes.SendTxArgs
	err := json.Unmarshal([]byte(txArgsJSON), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}

	sig, err := hex.DecodeString(sigString)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}

	hash, err := statusBackend.SendTransactionWithSignature(params, sig)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}
	return prepareJSONResponseWithCode(hash.String(), err, code)
}

func HashTransaction(txArgsJSON string) string {
	return callWithResponse(hashTransaction, txArgsJSON)
}

// hashTransaction validate the transaction and returns new txArgs and the transaction hash.
func hashTransaction(txArgsJSON string) string {
	var params wallettypes.SendTxArgs
	err := json.Unmarshal([]byte(txArgsJSON), &params)
	if err != nil {
		return prepareJSONResponseWithCode(nil, err, codeFailedParseParams)
	}

	newTxArgs, hash, err := statusBackend.HashTransaction(params)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}

	result := struct {
		Transaction wallettypes.SendTxArgs `json:"transaction"`
		Hash        types.Hash             `json:"hash"`
	}{
		Transaction: newTxArgs,
		Hash:        hash,
	}

	return prepareJSONResponseWithCode(result, err, code)
}

func HashMessage(message string) string {
	return callWithResponse(hashMessage, message)
}

// hashMessage calculates the hash of a message to be safely signed by the keycard
// The hash is calulcated as
//
//	keccak256("\x19Ethereum Signed Message:\n"${message length}${message}).
//
// This gives context to the signed message and prevents signing of transactions.
func hashMessage(message string) string {
	hash, err := backend.HashMessage(message)
	code := codeUnknown
	if c, ok := errToCodeMap[err]; ok {
		code = c
	}
	return prepareJSONResponseWithCode(fmt.Sprintf("0x%x", hash), err, code)
}

func makeLoginResponse(seq uint64) string {
	outBytes, _ := json.Marshal(LoginResponse{Seq: seq})
	return string(outBytes)
}

func makeJSONResponse(err error) string {
	errString := ""
	if err != nil {
		logutils.ZapLogger().Error("error in makeJSONResponse", zap.Error(err))
		errString = err.Error()
	}

	out := APIResponse{
		Error: errString,
	}
	outBytes, _ := json.Marshal(out)

	return string(outBytes)
}

// PausableServices returns a JSON array of {name, state} for all pausable services.
func PausableServices() string {
	return callWithResponse(pausableServices)
}

func pausableServices() string {
	list := statusBackend.PausableServices()
	data, err := json.Marshal(list)
	if err != nil {
		return makeJSONResponse(err)
	}
	return string(data)
}

// PauseService pauses a single named service.
func PauseService(name string) string {
	return callWithResponse(pauseService, name)
}

func pauseService(name string) string {
	return makeJSONResponse(statusBackend.PauseService(name))
}

// ResumeService resumes a single named service.
func ResumeService(name string) string {
	return callWithResponse(resumeService, name)
}

func resumeService(name string) string {
	return makeJSONResponse(statusBackend.ResumeService(name))
}

// PauseServices pauses a JSON-encoded list of service names.
func PauseServices(namesJSON string) string {
	return callWithResponse(pauseServices, namesJSON)
}

func pauseServices(namesJSON string) string {
	var names []string
	if err := json.Unmarshal([]byte(namesJSON), &names); err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(statusBackend.PauseServices(names))
}

// ResumeServices resumes a JSON-encoded list of service names.
func ResumeServices(namesJSON string) string {
	return callWithResponse(resumeServices, namesJSON)
}

func resumeServices(namesJSON string) string {
	var names []string
	if err := json.Unmarshal([]byte(namesJSON), &names); err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(statusBackend.ResumeServices(names))
}

// StartPprof starts a pprof HTTP server on addr (e.g. "127.0.0.1:6060").
func StartPprof(addr string) string {
	return callWithResponse(startPprof, addr)
}

func startPprof(addr string) string {
	return makeJSONResponse(statusBackend.StartPprof(addr))
}

// StopPprof shuts down the pprof server started by StartPprof.
func StopPprof() string {
	return callWithResponse(stopPprof)
}

func stopPprof() string {
	return makeJSONResponse(statusBackend.StopPprof())
}

func StartLocalNotifications() string {
	return callWithResponse(startLocalNotifications)
}

// startLocalNotifications
func startLocalNotifications() string {
	err := statusBackend.StartLocalNotifications()
	return makeJSONResponse(err)
}

func StopLocalNotifications() string {
	return callWithResponse(stopLocalNotifications)
}

// stopLocalNotifications
func stopLocalNotifications() string {
	err := statusBackend.StopLocalNotifications()
	return makeJSONResponse(err)
}

func SetSignalEventCallback(cb unsafe.Pointer) {
	call(setSignalEventCallback, cb)
}

// setSignalEventCallback setup geth callback to notify about new signal
func setSignalEventCallback(cb unsafe.Pointer) {
	signal.SetSignalEventCallback(cb)
}

func SignHash(hexEncodedHash string) string {
	return callWithResponse(signHash, hexEncodedHash)
}

// signHash exposes vanilla ECDSA signing required for Swarm messages
func signHash(hexEncodedHash string) string {
	hexEncodedSignature, err := statusBackend.SignHash(hexEncodedHash)
	if err != nil {
		return makeJSONResponse(err)
	}
	return hexEncodedSignature
}

func GenerateAlias(pk string) string {
	return callWithResponse(generateAlias, pk)
}

func generateAlias(pk string) string {
	// We ignore any error, empty string is considered an error
	name, _ := protocol.GenerateAlias(pk)
	return name
}

func IsAlias(value string) string {
	return callWithResponse(isAlias, value)
}

func isAlias(value string) string {
	return prepareJSONResponse(alias.IsAlias(value), nil)
}

func Identicon(pk string) string {
	return callWithResponse(identicon, pk)
}

func identicon(pk string) string {
	// We ignore any error, empty string is considered an error
	identicon, _ := protocol.Identicon(pk)
	return identicon
}

func EmojiHash(pk string) string {
	return callWithResponse(emojiHash, pk)
}

func emojiHash(pk string) string {
	return prepareJSONResponse(emojihash.GenerateFor(pk))
}

func ColorHash(pk string) string {
	return callWithResponse(colorHash, pk)
}

func colorHash(pk string) string {
	return prepareJSONResponse(colorhash.GenerateFor(pk))
}

func ColorID(pk string) string {
	return callWithResponse(colorID, pk)
}

func colorID(pk string) string {
	return prepareJSONResponse(identityUtils.ToColorID(pk))
}

// Deprecated: Use ValidateMnemonicV2 instead.
func ValidateMnemonic(mnemonic string) string {
	return validateMnemonic(mnemonic)
}

func validateMnemonic(mnemonic string) string {
	m := extkeys.NewMnemonic()
	err := m.ValidateMnemonic(mnemonic, extkeys.Language(0))
	if err != nil {
		return makeJSONResponse(err)
	}

	keyUID, err := statusBackend.GetKeyUIDByMnemonic(mnemonic)
	if err != nil {
		return makeJSONResponse(err)
	}

	response := &APIKeyUIDResponse{KeyUID: keyUID}
	data, err := json.Marshal(response)
	if err != nil {
		return makeJSONResponse(err)
	}
	return string(data)
}

func ValidateMnemonicV2(requestJSON string) string {
	return callWithResponse(validateMnemonicV2, requestJSON)
}

func validateMnemonicV2(requestJSON string) string {
	var request requests.ValidateMnemonic
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return validateMnemonic(request.Mnemonic)
}

func DecompressPublicKey(key string) string {
	return callWithResponse(decompressPublicKey, key)
}

// decompressPublicKey decompresses 33-byte compressed format to uncompressed 65-byte format.
func decompressPublicKey(key string) string {
	decoded, err := types.DecodeHex(key)
	if err != nil {
		return makeJSONResponse(err)
	}
	const compressionBytesNumber = 33
	if len(decoded) != compressionBytesNumber {
		return makeJSONResponse(errors.New("key is not 33 bytes long"))
	}
	pubKey, err := crypto.DecompressPubkey(decoded)
	if err != nil {
		return makeJSONResponse(err)
	}
	return types.EncodeHex(crypto.FromECDSAPub(pubKey))
}

func CompressPublicKey(key string) string {
	return callWithResponse(compressPublicKey, key)
}

// compressPublicKey compresses uncompressed 65-byte format to 33-byte compressed format.
func compressPublicKey(key string) string {
	pubKey, err := crypto.HexToPubkey(key)
	if err != nil {
		return makeJSONResponse(err)
	}
	return types.EncodeHex(crypto.CompressPubkey(pubKey))
}

func SerializeLegacyKey(key string) string {
	return callWithResponse(serializeLegacyKey, key)
}

// serializeLegacyKey compresses an old format public key (0x04...) to the new one zQ...
func serializeLegacyKey(key string) string {
	cpk, err := multiformat.SerializeLegacyKey(key)
	if err != nil {
		return makeJSONResponse(err)
	}
	return cpk
}

func MultiformatSerializePublicKey(key, outBase string) string {
	return callWithResponse(multiformatSerializePublicKey, key, outBase)
}

// SerializePublicKey compresses an uncompressed multibase encoded multicodec identified EC public key
// For details on usage see specs https://specs.status.im/spec/2#public-key-serialization
func multiformatSerializePublicKey(key, outBase string) string {
	cpk, err := multiformat.SerializePublicKey(key, outBase)
	if err != nil {
		return makeJSONResponse(err)
	}
	return cpk
}

// Deprecated: Use MultiformatDeserializePublicKeyV2 instead.
func MultiformatDeserializePublicKey(key, outBase string) string {
	return callWithResponse(multiformatDeserializePublicKey, key, outBase)
}

// DeserializePublicKey decompresses a compressed multibase encoded multicodec identified EC public key
// For details on usage see specs https://specs.status.im/spec/2#public-key-serialization
func multiformatDeserializePublicKey(key, outBase string) string {
	pk, err := multiformat.DeserializePublicKey(key, outBase)
	if err != nil {
		return makeJSONResponse(err)
	}
	return pk
}

func MultiformatDeserializePublicKeyV2(requestJSON string) string {
	return callWithResponse(multiformatDeserializePublicKeyV2, requestJSON)
}

func multiformatDeserializePublicKeyV2(requestJSON string) string {
	var request requests.MultiformatDeserializePublicKey
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return multiformatDeserializePublicKey(request.Key, request.OutBase)
}

// Deprecated: Use ExportUnencryptedDatabaseV2 instead.
func ExportUnencryptedDatabase(accountData, password, databasePath string) string {
	return exportUnencryptedDatabase(accountData, password, databasePath)
}

// exportUnencryptedDatabase exports the database unencrypted to the given path
func exportUnencryptedDatabase(accountData, password, databasePath string) string {
	var account multiaccounts.Account
	err := json.Unmarshal([]byte(accountData), &account)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.ExportUnencryptedDatabase(account, password, databasePath)
	return makeJSONResponse(err)
}

func ExportUnencryptedDatabaseV2(requestJSON string) string {
	return callWithResponse(exportUnencryptedDatabaseV2, requestJSON)
}

func exportUnencryptedDatabaseV2(requestJSON string) string {
	var request requests.ExportUnencryptedDatabase
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.ExportUnencryptedDatabase(request.Account, request.Password, request.DatabasePath)
	return makeJSONResponse(err)
}

// Deprecated: Use ImportUnencryptedDatabaseV2 instead.
func ImportUnencryptedDatabase(accountData, password, databasePath string) string {
	return importUnencryptedDatabase(accountData, password, databasePath)
}

// importUnencryptedDatabase imports the database unencrypted to the given directory
func importUnencryptedDatabase(accountData, password, databasePath string) string {
	var account multiaccounts.Account
	err := json.Unmarshal([]byte(accountData), &account)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.ImportUnencryptedDatabase(account, password, databasePath)
	return makeJSONResponse(err)
}

func ImportUnencryptedDatabaseV2(requestJSON string) string {
	return callWithResponse(importUnencryptedDatabaseV2, requestJSON)
}

func importUnencryptedDatabaseV2(requestJSON string) string {
	var request requests.ImportUnencryptedDatabase
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.ImportUnencryptedDatabase(request.Account, request.Password, request.DatabasePath)
	return makeJSONResponse(err)
}

func ChangeDatabasePasswordV2(requestJSON string) string {
	return callWithResponse(changeDatabasePasswordV2, requestJSON)
}

func changeDatabasePasswordV2(requestJSON string) string {
	var request requests.ChangeDatabasePassword
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	ok, err := statusBackend.VerifyProfilePassword(request.OldPassword)
	if err != nil && !errors.Is(err, keystore.ErrIncorrectPasswordProvided) {
		return makeJSONResponse(err)
	}
	if !ok {
		return makeJSONResponse(errors.New("incorrect current password"))
	}

	err = statusBackend.ChangeDatabasePassword(request.KeyUID, request.OldPassword, request.NewPassword, request.Rekey)
	return makeJSONResponse(err)
}

// GetProfileEncryptionInfo reports whether the profile uses the DEK encryption
func GetProfileEncryptionInfo(requestJSON string) string {
	return callWithResponse(getProfileEncryptionInfo, requestJSON)
}

func getProfileEncryptionInfo(requestJSON string) string {
	var request requests.GetProfileEncryptionInfo
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(struct {
		Migrated bool `json:"migrated"`
	}{Migrated: statusBackend.ProfileEncryptionInfo(request.KeyUID)})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

// ExportProfileDEK returns the profile's data-encryption key given a valid credential
// (the client-hashed password). Only valid for profiles on the DEK encryption scheme.
func ExportProfileDEK(requestJSON string) string {
	return callWithResponse(exportProfileDEK, requestJSON)
}

func exportProfileDEK(requestJSON string) string {
	var request requests.ExportProfileDEK
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}

	dek, err := statusBackend.ExportProfileDEK(request.KeyUID, request.Password)
	if err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(struct {
		DEK string `json:"dek"`
	}{DEK: dek})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

// SetZeroOnboardedProfilePassword sets the logged-in zero-onboarded profile's password (client-hashed) without the
// current one, by re-wrapping the session's DEK, and clears the mark.
func SetZeroOnboardedProfilePassword(requestJSON string) string {
	return callWithResponse(setZeroOnboardedProfilePassword, requestJSON)
}

func setZeroOnboardedProfilePassword(requestJSON string) string {
	var request requests.SetZeroOnboardedProfilePassword
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}

	err = statusBackend.SetZeroOnboardedProfilePassword(request.KeyUID, request.NewPassword)
	return makeJSONResponse(err)
}

// ExportZeroOnboardedSessionDEK returns the logged-in zero-onboarded profile's DEK; refused for every other profile.
func ExportZeroOnboardedSessionDEK(requestJSON string) string {
	return callWithResponse(exportZeroOnboardedSessionDEK, requestJSON)
}

func exportZeroOnboardedSessionDEK(requestJSON string) string {
	var request requests.ExportZeroOnboardedSessionDEK
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}

	dek, err := statusBackend.ExportZeroOnboardedSessionDEK(request.KeyUID)
	if err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(struct {
		DEK string `json:"dek"`
	}{DEK: dek})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

// Deprecated: Use ConvertToKeycardAccountV2 instead.
func ConvertToKeycardAccount(accountData, settingsJSON, keycardUID, password, newPassword string) string {
	return convertToKeycardAccount(accountData, settingsJSON, keycardUID, password, newPassword)
}

// convertToKeycardAccount converts the account to a keycard account
func convertToKeycardAccount(accountData, settingsJSON, keycardUID, password, newPassword string) string {
	var account multiaccounts.Account
	err := json.Unmarshal([]byte(accountData), &account)
	if err != nil {
		return makeJSONResponse(err)
	}
	var settings settings.Settings
	err = json.Unmarshal([]byte(settingsJSON), &settings)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = statusBackend.ConvertToKeycardAccount(&requests.ConvertToKeycardAccount{
		Account:     account,
		Settings:    settings,
		KeycardUID:  keycardUID,
		OldPassword: password,
		NewPassword: newPassword,
	})
	return makeJSONResponse(err)
}

func ConvertToKeycardAccountV2(requestJSON string) string {
	return callWithResponse(convertToKeycardAccountV2, requestJSON)
}

func convertToKeycardAccountV2(requestJSON string) string {
	var request requests.ConvertToKeycardAccount
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.ConvertToKeycardAccount(&request)
	return makeJSONResponse(err)
}

// Deprecated: Use ConvertToRegularAccountV2 instead.
func ConvertToRegularAccount(mnemonic, currPassword, newPassword string) string {
	return convertToRegularAccount(mnemonic, currPassword, newPassword)
}

// convertToRegularAccount converts the account to a regular account
func convertToRegularAccount(mnemonic, currPassword, newPassword string) string {
	err := statusBackend.ConvertToRegularAccount(mnemonic, currPassword, newPassword)
	return makeJSONResponse(err)
}

func ConvertToRegularAccountV2(requestJSON string) string {
	return callWithResponse(convertToRegularAccountV2, requestJSON)
}

func convertToRegularAccountV2(requestJSON string) string {
	var request requests.ConvertToRegularAccount
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return convertToRegularAccount(request.Mnemonic, request.CurrPassword, request.NewPassword)
}

func ImageServerTLSCert() string {
	cert, err := media.PublicMediaTLSCert()
	if err != nil {
		return makeJSONResponse(err)
	}
	return cert
}

type GetPasswordStrengthRequest struct {
	Password   string   `json:"password"`
	UserInputs []string `json:"userInputs"`
}

type PasswordScoreResponse struct {
	Score int `json:"score"`
}

// GetPasswordStrength uses zxcvbn module and generates a JSON containing information about the quality of the given password
// (Entropy, CrackTime, CrackTimeDisplay, Score, MatchSequence and CalcTime).
// userInputs argument can be whatever list of strings like user's personal info or site-specific vocabulary that zxcvbn will
// make use to determine the result.
// For more details on usage see https://github.com/status-im/zxcvbn-go
func GetPasswordStrength(paramsJSON string) string {
	var requestParams GetPasswordStrengthRequest

	err := json.Unmarshal([]byte(paramsJSON), &requestParams)
	if err != nil {
		return makeJSONResponse(err)
	}

	data, err := json.Marshal(zxcvbn.PasswordStrength(requestParams.Password, requestParams.UserInputs))
	if err != nil {
		return makeJSONResponse(fmt.Errorf("Error marshalling to json: %v", err))
	}
	return string(data)
}

// GetPasswordStrengthScore uses zxcvbn module and gets the score information about the given password.
// userInputs argument can be whatever list of strings like user's personal info or site-specific vocabulary that zxcvbn will
// make use to determine the result.
// For more details on usage see https://github.com/status-im/zxcvbn-go
func GetPasswordStrengthScore(paramsJSON string) string {
	var requestParams GetPasswordStrengthRequest
	var quality scoring.MinEntropyMatch

	err := json.Unmarshal([]byte(paramsJSON), &requestParams)
	if err != nil {
		return makeJSONResponse(err)
	}

	quality = zxcvbn.PasswordStrength(requestParams.Password, requestParams.UserInputs)

	data, err := json.Marshal(PasswordScoreResponse{
		Score: quality.Score,
	})
	if err != nil {
		return makeJSONResponse(fmt.Errorf("Error marshalling to json: %v", err))
	}
	return string(data)
}

type FleetDescription struct {
	DefaultFleet string                         `json:"defaultFleet"`
	Fleets       map[string]map[string][]string `json:"fleets"`
}

func Fleets() string {
	return callWithResponse(fleets)
}

// convertFleets transforms a FleetsMap into a nested map structure.
// This is done to keep the old API response format.
func convertFleets(fleetsMap params.FleetsMap) map[string]map[string][]string {
	var oldFleetMap = make(map[string]map[string][]string)
	for fleet, nodes := range fleetsMap {
		oldFleetMap[fleet] = map[string][]string{
			"WakuNodes":            nodes.WakuNodes,
			"DiscV5BootstrapNodes": nodes.DiscV5BootstrapNodes,
		}
	}
	return oldFleetMap
}

func fleets() string {
	fleets := FleetDescription{
		DefaultFleet: backend.ResolveDefaultFleet(),
		Fleets:       convertFleets(params.GetSupportedFleets()),
	}

	data, err := json.Marshal(fleets)
	if err != nil {
		return makeJSONResponse(fmt.Errorf("Error marshalling to json: %v", err))
	}
	return string(data)
}

// Deprecated: Use SwitchFleetV2 instead.
func SwitchFleet(fleet string, configJSON string) string {
	return callWithResponse(switchFleet, fleet, configJSON)
}

func switchFleet(fleet string, configJSON string) string {
	var conf params.NodeConfig
	if configJSON != "" {
		err := json.Unmarshal([]byte(configJSON), &conf)
		if err != nil {
			return makeJSONResponse(err)
		}
	}

	conf.ClusterConfig.Fleet = fleet
	err := statusBackend.SwitchFleet(fleet, &conf)

	return makeJSONResponse(err)
}

func SwitchFleetV2(requestJSON string) string {
	return callWithResponse(switchFleetV2, requestJSON)
}

func switchFleetV2(requestJSON string) string {
	var request requests.SwitchFleet
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return switchFleet(request.Fleet, request.ConfigJSON)
}

// Deprecated: Use GenerateImagesV2 instead.
func GenerateImages(filepath string, aX, aY, bX, bY int) string {
	return generateImages(filepath, aX, aY, bX, bY)
}

func GenerateImagesV2(requestJSON string) string {
	return callWithResponse(generateImagesV2, requestJSON)
}

func generateImagesV2(requestJSON string) string {
	var request requests.GenerateImages
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return generateImages(request.Filepath, request.AX, request.AY, request.BX, request.BY)
}

func generateImages(filepath string, aX, aY, bX, bY int) string {
	iis, err := images.GenerateIdentityImages(filepath, aX, aY, bX, bY)
	if err != nil {
		return makeJSONResponse(err)
	}

	data, err := json.Marshal(iis)
	if err != nil {
		return makeJSONResponse(fmt.Errorf("Error marshalling to json: %v", err))
	}
	return string(data)
}

func StartSearchForLocalPairingPeers() string {
	return callWithResponse(startSearchForLocalPairingPeers)
}

// startSearchForLocalPairingPeers starts a UDP multicast beacon that both listens for and broadcasts to LAN peers
// on discovery the beacon will emit a signal with the details of the discovered peer.
//
// Currently, beacons are configured to search for 2 minutes pinging the network every 500 ms;
//   - If no peer discovery is made before this time elapses the operation will terminate.
//   - If a peer is discovered the pairing.PeerNotifier will terminate operation after 5 seconds, giving the peer
//     reasonable time to discover this device.
//
// Peer details are represented by a json.Marshal peers.LocalPairingPeerHello
func startSearchForLocalPairingPeers() string {
	pn := pairing.NewPeerNotifier()
	err := pn.Search()
	return makeJSONResponse(err)
}

func GetConnectionStringForBeingBootstrapped(configJSON string) string {
	return callWithResponse(getConnectionStringForBeingBootstrapped, configJSON)
}

// getConnectionStringForBeingBootstrapped starts a pairing.ReceiverServer
// then generates a pairing.ConnectionParams. Used when the device is Logged out or has no Account keys
// and the device has no camera to read a QR code with
//
// Example: A desktop device (device without camera) receiving account data from mobile (device with camera)
// Note: Once the bootstrapping is complete, the device will be in a logged-in state.
func getConnectionStringForBeingBootstrapped(configJSON string) string {
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, PayloadSourceConfig is expected"))
	}
	if err := statusBackend.CheckPairingReceive(); err != nil {
		return makeJSONResponse(err)
	}

	statusBackend.LocalPairingStateManager.SetPairing(true)
	defer func() {
		statusBackend.LocalPairingStateManager.SetPairing(false)
	}()

	cs, err := pairing.StartUpReceiverServer(statusBackend, configJSON)
	if err != nil {
		return makeJSONResponse(err)
	}

	return cs
}

func GetConnectionStringForBootstrappingAnotherDevice(configJSON string) string {
	return callWithResponse(getConnectionStringForBootstrappingAnotherDevice, configJSON)
}

// getConnectionStringForBootstrappingAnotherDevice starts a pairing.SenderServer
// then generates a pairing.ConnectionParams. Used when the device is Logged in and therefore has Account keys
// and the device might not have a camera
//
// Example: A mobile or desktop device (devices that MAY have a camera but MUST have a screen)
// sending account data to a mobile (device with camera)
func getConnectionStringForBootstrappingAnotherDevice(configJSON string) string {
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, SendingServerConfig is expected"))
	}

	statusBackend.LocalPairingStateManager.SetPairing(true)
	defer func() {
		statusBackend.LocalPairingStateManager.SetPairing(false)
	}()

	cs, err := pairing.StartUpSenderServer(statusBackend, configJSON)
	if err != nil {
		return makeJSONResponse(err)
	}
	return cs
}

type inputConnectionStringForBootstrappingResponse struct {
	InstallationID string `json:"installationId"`
	KeyUID         string `json:"keyUID"`
	Error          error  `json:"error"`
}

func (i *inputConnectionStringForBootstrappingResponse) toJSON(err error) string {
	i.Error = err
	j, _ := json.Marshal(i)
	return string(j)
}

// Deprecated: Use InputConnectionStringForBootstrappingV2 instead.
func InputConnectionStringForBootstrapping(cs, configJSON string) string {
	return callWithResponse(inputConnectionStringForBootstrapping, cs, configJSON)
}

// inputConnectionStringForBootstrapping starts a pairing.ReceiverClient
// The given pairing.ConnectionParams string will determine the pairing.Mode
//
// pairing.Mode = pairing.Sending
// Used when the device is Logged out or has no Account keys and has a camera to read a QR code
//
// Example: A mobile device (device with a camera) receiving account data from
// a device with a screen (mobile or desktop devices)
func inputConnectionStringForBootstrapping(cs, configJSON string) string {
	var err error
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, ReceiverClientConfig is expected"))
	}
	if err = statusBackend.CheckPairingReceive(); err != nil {
		return makeJSONResponse(err)
	}

	params := &pairing.ConnectionParams{}
	err = params.FromString(cs)
	if err != nil {
		response := &inputConnectionStringForBootstrappingResponse{}
		return response.toJSON(fmt.Errorf("could not parse connection string"))
	}
	response := &inputConnectionStringForBootstrappingResponse{
		InstallationID: params.InstallationID(),
		KeyUID:         params.KeyUID(),
	}

	err = statusBackend.LocalPairingStateManager.StartPairing(cs)
	defer func() { statusBackend.LocalPairingStateManager.StopPairing(cs, err) }()
	if err != nil {
		return response.toJSON(err)
	}

	var conf pairing.ReceiverClientConfig
	err = json.Unmarshal([]byte(configJSON), &conf)
	if err != nil {
		return response.toJSON(err)
	}

	seqBefore := statusBackend.LoginState().Seq
	err = startUpReceivingClient(statusBackend, cs, &conf)
	if err != nil {
		if logoutErr := statusBackend.EndPairingLogin(seqBefore); logoutErr != nil {
			logutils.ZapLogger().Error("failed to log out after a failed pairing receive", zap.Error(logoutErr))
		}
		return response.toJSON(err)
	}

	return response.toJSON(statusBackend.Logout())
}

// startUpReceivingClient runs a local pairing receive (a seam for tests).
var startUpReceivingClient = pairing.StartUpReceivingClient

func InputConnectionStringForBootstrappingV2(requestJSON string) string {
	return callWithResponse(inputConnectionStringForBootstrappingV2, requestJSON)
}

func inputConnectionStringForBootstrappingV2(requestJSON string) string {
	var request m_requests.InputConnectionStringForBootstrapping
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}
	if err = statusBackend.CheckPairingReceive(); err != nil {
		return makeJSONResponse(err)
	}

	params := &pairing.ConnectionParams{}
	err = params.FromString(request.ConnectionString)
	if err != nil {
		response := &inputConnectionStringForBootstrappingResponse{}
		return response.toJSON(fmt.Errorf("could not parse connection string"))
	}
	response := &inputConnectionStringForBootstrappingResponse{
		InstallationID: params.InstallationID(),
		KeyUID:         params.KeyUID(),
	}

	err = statusBackend.LocalPairingStateManager.StartPairing(request.ConnectionString)
	defer func() { statusBackend.LocalPairingStateManager.StopPairing(request.ConnectionString, err) }()
	if err != nil {
		return response.toJSON(err)
	}

	seqBefore := statusBackend.LoginState().Seq
	err = startUpReceivingClient(statusBackend, request.ConnectionString, request.ReceiverClientConfig)
	if err != nil {
		if logoutErr := statusBackend.EndPairingLogin(seqBefore); logoutErr != nil {
			logutils.ZapLogger().Error("failed to log out after a failed pairing receive", zap.Error(logoutErr))
		}
		return response.toJSON(err)
	}

	return response.toJSON(statusBackend.Logout())
}

// Deprecated: Use InputConnectionStringForBootstrappingAnotherDeviceV2 instead.
func InputConnectionStringForBootstrappingAnotherDevice(cs, configJSON string) string {
	return callWithResponse(inputConnectionStringForBootstrappingAnotherDevice, cs, configJSON)
}

// inputConnectionStringForBootstrappingAnotherDevice starts a pairing.SendingClient
// The given pairing.ConnectionParams string will determine the pairing.Mode
//
// pairing.Mode = pairing.Receiving
// Used when the device is Logged in and therefore has Account keys and the has a camera to read a QR code
//
// Example: A mobile (device with camera) sending account data to a desktop device (device without camera)
func inputConnectionStringForBootstrappingAnotherDevice(cs, configJSON string) string {
	var err error
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, SenderClientConfig is expected"))
	}

	err = statusBackend.LocalPairingStateManager.StartPairing(cs)
	defer func() { statusBackend.LocalPairingStateManager.StopPairing(cs, err) }()
	if err != nil {
		return makeJSONResponse(err)
	}
	var conf pairing.SenderClientConfig
	err = json.Unmarshal([]byte(configJSON), &conf)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = pairing.StartUpSendingClient(statusBackend, cs, &conf)
	return makeJSONResponse(err)
}

func InputConnectionStringForBootstrappingAnotherDeviceV2(requestJSON string) string {
	return callWithResponse(inputConnectionStringForBootstrappingAnotherDeviceV2, requestJSON)
}

func inputConnectionStringForBootstrappingAnotherDeviceV2(requestJSON string) string {
	var request m_requests.InputConnectionStringForBootstrappingAnotherDevice
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}

	err = statusBackend.LocalPairingStateManager.StartPairing(request.ConnectionString)
	defer func() { statusBackend.LocalPairingStateManager.StopPairing(request.ConnectionString, err) }()
	if err != nil {
		return makeJSONResponse(err)
	}

	err = pairing.StartUpSendingClient(statusBackend, request.ConnectionString, request.SenderClientConfig)
	return makeJSONResponse(err)
}

func GetConnectionStringForExportingKeypairsKeystores(configJSON string) string {
	return callWithResponse(getConnectionStringForExportingKeypairsKeystores, configJSON)
}

// getConnectionStringForExportingKeypairsKeystores starts a pairing.SenderServer
// then generates a pairing.ConnectionParams. Used when the device is Logged in and therefore has Account keys
// and the device might not have a camera, to transfer kestore files of provided key uids.
func getConnectionStringForExportingKeypairsKeystores(configJSON string) string {
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, SendingServerConfig is expected"))
	}

	cs, err := pairing.StartUpKeystoreFilesSenderServer(statusBackend, configJSON)
	if err != nil {
		return makeJSONResponse(err)
	}
	return cs
}

// Deprecated: Use InputConnectionStringForImportingKeypairsKeystoresV2 instead.
func InputConnectionStringForImportingKeypairsKeystores(cs, configJSON string) string {
	return callWithResponse(inputConnectionStringForImportingKeypairsKeystores, cs, configJSON)
}

// inputConnectionStringForImportingKeypairsKeystores starts a pairing.ReceiverClient
// The given pairing.ConnectionParams string will determine the pairing.Mode
// Used when the device is Logged in and has Account keys and has a camera to read a QR code
//
// Example: A mobile device (device with a camera) receiving account data from
// a device with a screen (mobile or desktop devices)
func inputConnectionStringForImportingKeypairsKeystores(cs, configJSON string) string {
	if configJSON == "" {
		return makeJSONResponse(fmt.Errorf("no config given, ReceiverClientConfig is expected"))
	}

	var conf pairing.KeystoreFilesReceiverClientConfig
	err := json.Unmarshal([]byte(configJSON), &conf)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = pairing.StartUpKeystoreFilesReceivingClient(statusBackend, cs, &conf)
	return makeJSONResponse(err)
}

func InputConnectionStringForImportingKeypairsKeystoresV2(requestJSON string) string {
	return callWithResponse(inputConnectionStringForImportingKeypairsKeystoresV2, requestJSON)
}

func inputConnectionStringForImportingKeypairsKeystoresV2(requestJSON string) string {
	var request m_requests.InputConnectionStringForImportingKeypairsKeystores
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	if err := request.Validate(); err != nil {
		return makeJSONResponse(err)
	}
	err = pairing.StartUpKeystoreFilesReceivingClient(statusBackend, request.ConnectionString, request.KeystoreFilesReceiverClientConfig)
	return makeJSONResponse(err)
}

func ValidateConnectionString(cs string) string {
	return callWithResponse(validateConnectionString, cs)
}

func validateConnectionString(cs string) string {
	err := pairing.ValidateConnectionString(cs)
	if err == nil {
		return ""
	}
	return err.Error()
}

func Sha3(str string) string {
	return "0x" + abi_spec.Sha3(str)
}

func IsAddress(address string) string {
	return callWithResponse(isAddress, address)
}

func isAddress(address string) string {
	valid, err := abi_spec.IsAddress(address)
	if err != nil {
		logutils.ZapLogger().Error("failed to invoke IsAddress", zap.String("address", logutils.TruncateWithDot(address)), zap.Error(err))
	}
	result, _ := json.Marshal(valid)
	return string(result)
}

func DeserializeAndCompressKey(DesktopKey string) string {
	return callWithResponse(deserializeAndCompressKey, DesktopKey)
}

func deserializeAndCompressKey(DesktopKey string) string {
	deserialisedKey := MultiformatDeserializePublicKey(DesktopKey, "f")
	sanitisedKey := "0x" + deserialisedKey[5:]
	return CompressPublicKey(sanitisedKey)
}

func GetRandomMnemonic() string {
	mnemonic, err := accscommon.CreateRandomMnemonicWithDefaultLength()
	if err != nil {
		return makeJSONResponse(err)
	}
	return mnemonic
}

// Deprecated: Use SetProfileLogLevel instead.
func SetLogLevel(requestJSON string) string {
	return callWithResponse(setProfileLogLevel, requestJSON)
}

func SetProfileLogLevel(requestJSON string) string {
	return callWithResponse(setProfileLogLevel, requestJSON)
}

func setProfileLogLevel(requestJSON string) string {
	var request requests.SetLogLevel
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	return makeJSONResponse(statusBackend.SetProfileLogLevel(request.LogLevel))
}

func SetLogNamespaces(requestJSON string) string {
	return callWithResponse(setLogNamespaces, requestJSON)
}

func setLogNamespaces(requestJSON string) string {
	var request requests.SetLogNamespaces
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	return makeJSONResponse(statusBackend.SetLogNamespaces(request.LogNamespaces))
}

// Deprecated: Use SetProfileLogEnabled instead.
func SetLogEnabled(requestJSON string) string {
	return callWithResponse(setProfileLogEnabled, requestJSON)
}

func SetProfileLogEnabled(requestJSON string) string {
	return callWithResponse(setProfileLogEnabled, requestJSON)
}

func setProfileLogEnabled(requestJSON string) string {
	var request requests.SetLogEnabled
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(statusBackend.SetProfileLogEnabled(request.Enabled))
}

func SetProfileLogMaxBackups(requestJSON string) string {
	return callWithResponse(setProfileLogMaxBackups, requestJSON)
}

func setProfileLogMaxBackups(requestJSON string) string {
	var request requests.SetMaxLogBackups
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(statusBackend.SetProfileLogMaxBackups(request.MaxLogBackups))
}

func SetPreLoginLogEnabled(requestJSON string) string {
	return callWithResponse(setPreLoginLogEnabled, requestJSON)
}

func setPreLoginLogEnabled(requestJSON string) string {
	var request requests.SetLogEnabled
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	return makeJSONResponse(statusBackend.SetPreLoginLogEnabled(request.Enabled))
}

func SetPreLoginLogLevel(requestJSON string) string {
	return callWithResponse(setPreLoginLogLevel, requestJSON)
}

func setPreLoginLogLevel(requestJSON string) string {
	var request requests.SetLogLevel
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}

	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}

	return makeJSONResponse(statusBackend.SetPreLoginLogLevel(request.LogLevel))
}

func IntendedPanic(message string) string {
	type intendedPanic struct {
		error
	}
	return callWithResponse(func() {
		err := intendedPanic{error: errors.New(message)}
		panic(err)
	})
}

func performLocalBackup() string {
	filePath, err := statusBackend.StatusNode().PerformLocalBackup()
	if err != nil {
		return makeJSONResponse(err)
	}

	respJSON, err := json.Marshal(map[string]interface{}{
		"filePath": filePath,
	})
	if err != nil {
		return makeJSONResponse(err)
	}

	return string(respJSON)
}

func PerformLocalBackup() string {
	return callWithResponse(performLocalBackup)
}

func LoadLocalBackup(requestJSON string) string {
	var request requests.LoadLocalBackup
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	err = request.Validate()
	if err != nil {
		return makeJSONResponse(err)
	}
	err = statusBackend.StatusNode().LoadLocalBackup(request.FilePath)
	return makeJSONResponse(err)
}

func ConnectionChange(requestJSON string) string {
	return callWithResponse(connectionChange, requestJSON)
}

func connectionChange(requestJSON string) string {
	var request requests.ConnectionChange
	err := json.Unmarshal([]byte(requestJSON), &request)
	if err != nil {
		return makeJSONResponse(err)
	}
	statusBackend.ConnectionChange(request.Type, request.Expensive)
	return makeJSONResponse(nil)
}
