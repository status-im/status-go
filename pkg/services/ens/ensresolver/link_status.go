package ensresolver

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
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
)

type LinkStatus struct {
	State LinkState `json:"state"`
	// Owner is the name's current owner, zero when unknown or when the name is linked.
	Owner common.Address `json:"ownerAddress"`
	// Writer is the account to link the name from: the owner when it can, else
	// the first account that can.
	Writer *common.Address `json:"writerAddress,omitempty"`
}

// LinkStatus tells how the name relates to chatKey (uncompressed hex) and which of
// accounts can link it.
func (e *EnsResolver) LinkStatus(ctx context.Context, chainID uint64, username, chatKey string, accounts []common.Address) (*LinkStatus, error) {
	currentKey, err := e.PublicKeyOf(ctx, chainID, username)
	if err != nil {
		return nil, err
	}
	status := &LinkStatus{}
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
