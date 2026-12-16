package ens

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/adraffy/go-ens-normalize/ensip15"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multibase"
	"github.com/multiformats/go-multihash"
	"github.com/pkg/errors"
	"github.com/wealdtech/go-multicodec"

	"github.com/ethereum/go-ethereum/common"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/ipfs"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/ens/ensresolver"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	"github.com/status-im/status-go/pkg/services/wallet/router/sendtype"
)

func NewAPI(rpcClient *rpc.Client, accountsManager *accsmanagement.AccountsManager, pendingTracker *pendingtxtracker.PendingTxTracker,
	config *params.NodeConfig, appDb *sql.DB, timeSource func() time.Time, syncUserDetailFunc *syncUsernameDetail) *API {
	return &API{
		ensResolver: ensresolver.NewEnsResolver(rpcClient),

		accountsManager: accountsManager,
		pendingTracker:  pendingTracker,
		config:          config,
		db:              NewEnsDatabase(appDb),

		timeSource:         timeSource,
		syncUserDetailFunc: syncUserDetailFunc,
	}
}

func ValidateUsername(username string) error {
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

// NormalizeName returns the ENSIP-15 normalized form of an ENS name.
func NormalizeName(name string) (string, error) {
	return ensip15.Shared().Normalize(name)
}

type URI struct {
	Scheme string
	Host   string
	Path   string
}

// use this to avoid using messenger directly to avoid circular dependency (protocol->ens->protocol)
type syncUsernameDetail func(context.Context, *UsernameDetail) error

type API struct {
	ensResolver     *ensresolver.EnsResolver
	accountsManager *accsmanagement.AccountsManager
	pendingTracker  *pendingtxtracker.PendingTxTracker
	config          *params.NodeConfig

	db                 *Database
	syncUserDetailFunc *syncUsernameDetail

	timeSource func() time.Time

	isOwnPublicKey func(publicKey string) bool
}

func (api *API) Stop() {
	api.ensResolver.Stop()
}

func (api *API) EnsResolver() *ensresolver.EnsResolver {
	return api.ensResolver
}

func (api *API) unixTime() uint64 {
	return uint64(api.timeSource().Unix())
}

func (api *API) GetEnsUsernames(ctx context.Context) ([]*UsernameDetail, error) {
	removed := false
	return api.db.GetEnsUsernames(&removed)
}

func (api *API) Add(ctx context.Context, chainID uint64, username string) error {
	ud, err := api.saveUsername(chainID, username)
	if err != nil {
		return err
	}
	return (*api.syncUserDetailFunc)(ctx, ud)
}

func (api *API) Remove(ctx context.Context, chainID uint64, username string) error {
	ud, err := api.removeUsername(chainID, username)
	if err != nil || ud == nil {
		return err
	}
	return (*api.syncUserDetailFunc)(ctx, ud)
}

func (api *API) saveUsername(chainID uint64, username string) (*UsernameDetail, error) {
	if err := ValidateUsername(username); err != nil {
		return nil, err
	}
	ud := &UsernameDetail{Username: username, ChainID: chainID, Clock: api.unixTime()}
	if err := api.db.AddEnsUsername(ud); err != nil {
		return nil, err
	}
	return ud, nil
}

// removeUsername returns nil when the username was not saved.
func (api *API) removeUsername(chainID uint64, username string) (*UsernameDetail, error) {
	ud := &UsernameDetail{Username: username, ChainID: chainID, Clock: api.unixTime(), Removed: true}
	affected, err := api.db.RemoveEnsUsername(ud)
	if err != nil || !affected {
		return nil, err
	}
	return ud, nil
}

func (api *API) GetRegistrarAddress(ctx context.Context, chainID uint64) (common.Address, error) {
	return api.ensResolver.GetRegistrarAddress(ctx, chainID)
}

func (api *API) Resolver(ctx context.Context, chainID uint64, username string) (*common.Address, error) {
	return api.ensResolver.Resolver(ctx, chainID, username)
}

func (api *API) GetName(ctx context.Context, chainID uint64, address common.Address) (string, error) {
	return api.ensResolver.GetName(ctx, chainID, address)
}

func (api *API) OwnerOf(ctx context.Context, chainID uint64, username string) (*common.Address, error) {
	return api.ensResolver.OwnerOf(ctx, chainID, username)
}

// LinkStatus tells whether the name is linked to chatKey and which of accounts can link it.
// The name is normalized first; names ENSIP-15 rejects get LinkStateInvalidName.
func (api *API) LinkStatus(ctx context.Context, chainID uint64, username, chatKey string, accounts []common.Address) (*ensresolver.LinkStatus, error) {
	key := ensresolver.ParseChatKey(chatKey)
	if key == "" {
		return nil, errors.New("invalid chat key")
	}
	normalized, err := NormalizeName(username)
	if err != nil || ValidateUsername(normalized) != nil {
		return &ensresolver.LinkStatus{State: ensresolver.LinkStateInvalidName, Name: username}, nil
	}
	status, err := api.ensResolver.LinkStatus(ctx, chainID, normalized, key, accounts)
	if err != nil {
		return nil, err
	}
	status.Name = normalized
	return status, nil
}

func (api *API) ContentHash(ctx context.Context, chainID uint64, username string) ([]byte, error) {
	return api.ensResolver.ContentHash(ctx, chainID, username)
}

func (api *API) PublicKeyOf(ctx context.Context, chainID uint64, username string) (string, error) {
	return api.ensResolver.PublicKeyOf(ctx, chainID, username)
}

func (api *API) AddressOf(ctx context.Context, chainID uint64, username string) (*common.Address, error) {
	return api.ensResolver.AddressOf(ctx, chainID, username)
}

func (api *API) ExpireAt(ctx context.Context, chainID uint64, username string) (string, error) {
	return api.ensResolver.ExpireAt(ctx, chainID, username)
}

func (api *API) Price(ctx context.Context, chainID uint64) (string, error) {
	return api.ensResolver.Price(ctx, chainID)
}

func (api *API) ResourceURL(ctx context.Context, chainID uint64, username string) (*URI, error) {
	scheme := "https"
	contentHash, err := api.ContentHash(ctx, chainID, username)
	if err != nil {
		return nil, err
	}

	if len(contentHash) == 0 {
		return &URI{}, nil
	}

	data, codec, err := multicodec.RemoveCodec(contentHash)
	if err != nil {
		return nil, err
	}
	codecName, err := multicodec.Name(codec)
	if err != nil {
		return nil, err
	}

	switch codecName {
	case "ipfs-ns":
		thisCID, err := cid.Parse(data)
		if err != nil {
			return nil, errors.Wrap(err, "failed to parse CID")
		}
		str, err := thisCID.StringOfBase(multibase.Base32)
		if err != nil {
			return nil, errors.Wrap(err, "failed to obtain base36 representation")
		}

		parsedURL, _ := url.Parse(ipfs.GatewayURL)
		// Remove scheme from the url
		host := parsedURL.Hostname() + parsedURL.Path + str
		return &URI{scheme, host, ""}, nil
	case "ipns-ns":
		id, offset := binary.Uvarint(data)
		if id == 0 {
			return nil, fmt.Errorf("unknown CID")
		}

		data, _, err := multicodec.RemoveCodec(data[offset:])
		if err != nil {
			return nil, err
		}
		decodedMHash, err := multihash.Decode(data)
		if err != nil {
			return nil, err
		}

		return &URI{scheme, string(decodedMHash.Digest), ""}, nil
	case "swarm-ns":
		id, offset := binary.Uvarint(data)
		if id == 0 {
			return nil, fmt.Errorf("unknown CID")
		}
		data, _, err := multicodec.RemoveCodec(data[offset:])
		if err != nil {
			return nil, err
		}
		decodedMHash, err := multihash.Decode(data)
		if err != nil {
			return nil, err
		}
		path := "/bzz:/" + hex.EncodeToString(decodedMHash.Digest) + "/"
		return &URI{scheme, "swarm-gateways.net", path}, nil
	default:
		return nil, fmt.Errorf("unknown codec name %s", codecName)
	}
}

// PendingUsername is a username whose ENS transaction has not confirmed yet.
type PendingUsername struct {
	ChainID  uint64 `json:"chainId"`
	Username string `json:"username"`
	TxHash   string `json:"txHash"`
	SendType int    `json:"sendType"`
}

// GetPendingUsernames returns the usernames of the user's ENS transactions that
// have not confirmed yet.
func (api *API) GetPendingUsernames(ctx context.Context) ([]PendingUsername, error) {
	if api.pendingTracker == nil {
		return []PendingUsername{}, nil
	}
	txs, err := api.pendingTracker.PendingTxDetails()
	if err != nil {
		return nil, err
	}
	isOwn := api.isOwnPublicKey
	if isOwn == nil {
		isOwn = func(string) bool { return false }
	}
	return pendingUsernames(txs, isOwn), nil
}

func pendingUsernames(txs []pendingtxtracker.StatusChangedPayload, isOwnPublicKey func(string) bool) []PendingUsername {
	pending := []PendingUsername{}
	for _, tx := range txs {
		details := tx.SendDetails
		if details == nil || details.Username == "" {
			continue
		}
		switch sendtype.SendType(details.SendType) {
		case sendtype.ENSRegister, sendtype.ENSSetPubKey:
			if !isOwnPublicKey(details.PublicKey) {
				continue
			}
			fallthrough
		case sendtype.ENSRelease:
			pending = append(pending, PendingUsername{
				ChainID:  uint64(tx.ChainID),
				Username: withStatusDomain(details.Username),
				TxHash:   tx.Hash.Hex(),
				SendType: details.SendType,
			})
		}
	}
	return pending
}
