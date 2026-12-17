package ensresolver

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/registrar"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

// LinkState tells whether a name is a linked ENS name for a chat key, and whether
// one of the user's accounts can make it one.
type LinkState string

const (
	// LinkStateAvailable is a Status username nobody has registered.
	LinkStateAvailable LinkState = "available"
	// LinkStateNotFound is a name that does not exist.
	LinkStateNotFound LinkState = "notFound"
	// LinkStateLinked is a name already linked to the chat key.
	LinkStateLinked LinkState = "linked"
	// LinkStateLinkable is a name without a chat key that one of the accounts can link.
	LinkStateLinkable LinkState = "linkable"
	// LinkStateLinkedOtherKey is a name linked to another chat key that one of the accounts can relink.
	LinkStateLinkedOtherKey LinkState = "linkedOtherKey"
	// LinkStateNotWritable is a name none of the accounts can write records for.
	LinkStateNotWritable LinkState = "notWritable"
	// LinkStateNoResolver is a name without a resolver of its own.
	LinkStateNoResolver LinkState = "noResolver"
	// LinkStateUnsupportedResolver is a name whose resolver cannot hold a chat key record.
	LinkStateUnsupportedResolver LinkState = "unsupportedResolver"
	// LinkStateInvalidName is a name ENSIP-15 rejects.
	LinkStateInvalidName LinkState = "invalidName"
	// LinkStateNotRegistrable is a free Status username the registrar would let anyone slash.
	LinkStateNotRegistrable LinkState = "notRegistrable"
)

// NotRegistrableReason tells which Status registrar rule a username breaks.
type NotRegistrableReason string

const (
	NotRegistrableTooShort          NotRegistrableReason = "tooShort"
	NotRegistrableInvalidCharacters NotRegistrableReason = "invalidCharacters"
	NotRegistrableAddressLike       NotRegistrableReason = "addressLike"
)

type LinkStatus struct {
	State LinkState `json:"state"`
	// Name is the ENSIP-15 normalized name the status is for.
	Name string `json:"name"`
	// Reason and MinLength explain LinkStateNotRegistrable.
	Reason    NotRegistrableReason `json:"reason,omitempty"`
	MinLength uint64               `json:"minLength,omitempty"`
	// Owner is the name's current owner, zero when unknown or when the name is linked.
	Owner common.Address `json:"ownerAddress"`
	// Writer is the account to link the name from: the owner when it can, else
	// the first account that can.
	Writer *common.Address `json:"writerAddress,omitempty"`
}

// LinkStatus tells how the name relates to chatKey (uncompressed hex) and which of
// accounts can link it. The name is normalized first; names ENSIP-15 rejects get
// LinkStateInvalidName.
func (e *EnsResolver) LinkStatus(ctx context.Context, chainID uint64, username, chatKey string, accounts []common.Address) (*LinkStatus, error) {
	normalized, err := NormalizeName(username)
	if err != nil || ValidateName(normalized) != nil {
		return &LinkStatus{State: LinkStateInvalidName, Name: username}, nil
	}
	username = normalized

	currentKey, err := e.PublicKeyOf(ctx, chainID, username)
	if err != nil {
		return nil, err
	}
	status := &LinkStatus{Name: username}
	if currentKey != "" && strings.EqualFold(currentKey, chatKey) {
		status.State = LinkStateLinked
		return status, nil
	}

	ownerAddress, err := e.OwnerOf(ctx, chainID, username)
	if err != nil {
		return nil, err
	}
	if ownerAddress != nil {
		status.Owner = *ownerAddress
	}
	if isStatusUsername(username) && status.Owner == (common.Address{}) {
		status.State = LinkStateAvailable
		status.Reason, status.MinLength, err = e.statusUsernameSlashReason(ctx, chainID, username)
		if err != nil {
			return nil, err
		}
		if status.Reason != "" {
			status.State = LinkStateNotRegistrable
		}
		return status, nil
	}

	target, err := e.LinkTarget(ctx, chainID, username)
	if errors.Is(err, ErrNoOwnResolver) {
		status.State = LinkStateNoResolver
		if status.Owner == (common.Address{}) {
			status.State = LinkStateNotFound
		}
		return status, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := LinkCalldata(target, username, chatKey)
	if errors.Is(err, ErrUnsupportedResolver) {
		status.State = LinkStateUnsupportedResolver
		return status, nil
	}
	if err != nil {
		return nil, err
	}

	status.Writer, err = e.writer(ctx, chainID, target.Resolver, data, status.Owner, accounts)
	if err != nil {
		return nil, err
	}
	switch {
	case status.Writer == nil:
		status.State = LinkStateNotWritable
	case currentKey == "":
		status.State = LinkStateLinkable
	default:
		status.State = LinkStateLinkedOtherKey
	}
	return status, nil
}

func (e *EnsResolver) writer(ctx context.Context, chainID uint64, resolverAddress common.Address, data []byte, owner common.Address, accounts []common.Address) (*common.Address, error) {
	ordered := make([]common.Address, 0, len(accounts))
	seen := map[common.Address]bool{}
	for _, account := range accounts {
		if seen[account] {
			continue
		}
		seen[account] = true
		if account == owner {
			ordered = append([]common.Address{account}, ordered...)
		} else {
			ordered = append(ordered, account)
		}
	}
	for _, account := range ordered {
		ok, err := e.CanWrite(ctx, chainID, account, resolverAddress, data)
		if err != nil {
			return nil, err
		}
		if ok {
			return &account, nil
		}
	}
	return nil, nil
}

// statusUsernameSlashReason returns the Status registrar rule a new username would break,
// with the registrar's minimum length, or "" when it can be registered safely.
func (e *EnsResolver) statusUsernameSlashReason(ctx context.Context, chainID uint64, username string) (NotRegistrableReason, uint64, error) {
	label := strings.TrimSuffix(username, "."+walletCommon.StatusDomain)
	for i := 0; i < len(label); i++ {
		if !isLowerAlphanumeric(label[i]) {
			return NotRegistrableInvalidCharacters, 0, nil
		}
	}
	if looksLikeAddress(label) {
		return NotRegistrableAddressLike, 0, nil
	}

	registrarAddr, err := registrar.ContractAddress(chainID)
	if err != nil {
		return "", 0, err
	}
	usernameRegistrar, err := e.contractMaker.NewUsernameRegistrar(chainID, registrarAddr)
	if err != nil {
		return "", 0, err
	}
	minLength, err := usernameRegistrar.UsernameMinLength(&bind.CallOpts{Context: ctx})
	if err != nil {
		return "", 0, err
	}
	if !minLength.IsUint64() {
		return "", 0, errors.New("invalid username minimum length")
	}
	if uint64(len(label)) < minLength.Uint64() {
		return NotRegistrableTooShort, minLength.Uint64(), nil
	}
	return "", 0, nil
}

func isLowerAlphanumeric(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z')
}

// looksLikeAddress matches the registrar's slashAddressLikeUsername rule.
func looksLikeAddress(label string) bool {
	if len(label) <= 12 || !strings.HasPrefix(label, "0x") {
		return false
	}
	for i := 2; i < 7; i++ {
		b := label[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}
