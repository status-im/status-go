package token

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/services/utils"
	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

// claimState is what is known of a contract's claim that a community minted it.
// Only verified and unknown claims are given out as community tokens. The values
// are stored in community_asset_claims.
type claimState int

const (
	// claimNone: the contract names no community.
	claimNone claimState = iota
	// claimChecking: the community has not been looked up to the end yet.
	claimChecking
	// claimVerified: the community lists the contract in its description.
	claimVerified
	// claimFalse: the community does not list the contract.
	claimFalse
	// claimUnknown: the community was looked up and not found.
	claimUnknown
)

type communityClaim struct {
	communityID string
	state       claimState
	// confirmed tells that the community was read from the contract, and not
	// only from the description of a community that lists it.
	confirmed bool
}

// CommunityClaims are the contracts that claim to be minted by one community.
type CommunityClaims struct {
	CommunityID string
	Contracts   []types.ChainAddress
}

// CommunityIDFromTokenURI returns the community a baseTokenURI names, empty when it names none.
func CommunityIDFromTokenURI(uri string) string {
	uri = strings.TrimSuffix(uri, "/")
	if uri == "" {
		return ""
	}
	communityID, err := utils.DeserializePublicKey(uri)
	if err != nil {
		return ""
	}
	return cryptotypes.EncodeHex(communityID)
}

// RegisterCommunityAssets adds the tokens that communityID lists in its
// signed description. It reads no contract, so it works without RPC providers.
// Tokens of the token lists and of other communities are left as they are.
func (tm *Manager) RegisterCommunityAssets(ctx context.Context, communityID string, listed []tokentypes.CommunityAsset) error {
	var errs []error
	changed := false
	for _, asset := range listed {
		registered, err := tm.registerCommunityAsset(ctx, communityID, asset)
		if err != nil {
			errs = append(errs, fmt.Errorf("token %s: %w", types.TokenKey(asset.ChainID, asset.Address), err))
		}
		changed = changed || registered
	}
	if changed {
		tm.notifyTokenListsUpdated()
	}
	return errors.Join(errs...)
}

func (tm *Manager) registerCommunityAsset(ctx context.Context, communityID string, asset tokentypes.CommunityAsset) (bool, error) {
	if asset.Address == (common.Address{}) {
		return false, nil
	}
	claim, found, err := tm.communityClaim(ctx, asset.ChainID, asset.Address)
	if err != nil {
		return false, err
	}
	if found && claim.communityID == communityID && claim.state == claimVerified {
		return false, nil
	}
	if found && claim.communityID != communityID && (claim.confirmed || claim.communityID != "") {
		return false, nil
	}
	if token, ok := tm.tokensManager.GetTokenByChainAddress(asset.ChainID, asset.Address); ok && !token.CustomToken {
		return false, nil
	}
	return true, tm.saveCommunityToken(ctx, tokentypes.Token{
		Token: &types.Token{
			ChainID:  asset.ChainID,
			Address:  asset.Address,
			Name:     asset.Name,
			Symbol:   asset.Symbol,
			Decimals: asset.Decimals,
		},
		CommunityData: &tokentypes.CommunityData{ID: communityID},
	}, claimVerified, claim.confirmed)
}

// saveCommunityToken stores a community token with the state of its claim, and
// removes the custom token of the same contract.
func (tm *Manager) saveCommunityToken(ctx context.Context, token tokentypes.Token, state claimState, confirmed bool) error {
	return tm.tokensManager.DeleteCustom(ctx, token.Key(), func(ctx context.Context) (err error) {
		tx, err := tm.walletDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() {
			if err != nil {
				_ = tx.Rollback()
				return
			}
			err = tx.Commit()
		}()
		if err = upsertCustomSQL(ctx, tx, token); err != nil {
			return err
		}
		return setClaim(ctx, tx, token.ChainID, token.Address, communityClaim{token.CommunityData.ID, state, confirmed})
	})
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func setClaim(ctx context.Context, db sqlExecer, chainID uint64, address common.Address, claim communityClaim) error {
	_, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO community_asset_claims (chain_id, address, community_id, state, confirmed, checked_at) VALUES (?, ?, ?, ?, ?, ?)`,
		chainID, address, claim.communityID, claim.state, claim.confirmed, time.Now().Unix())
	return err
}

func (tm *Manager) communityClaim(ctx context.Context, chainID uint64, address common.Address) (communityClaim, bool, error) {
	var claim communityClaim
	err := tm.walletDB.QueryRowContext(ctx, `SELECT community_id, state, confirmed FROM community_asset_claims WHERE chain_id = ? AND address = ?`, chainID, address).
		Scan(&claim.communityID, &claim.state, &claim.confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return claim, false, nil
	}
	return claim, err == nil, err
}

// UnclaimedContracts returns, once each, the contracts that are in no token list
// and whose community claim has not been read yet.
func (tm *Manager) UnclaimedContracts(ctx context.Context, contracts []types.ChainAddress) ([]types.ChainAddress, error) {
	var unclaimed []types.ChainAddress
	seen := make(map[types.ChainAddress]struct{}, len(contracts))
	for _, contract := range contracts {
		if _, ok := seen[contract]; ok {
			continue
		}
		seen[contract] = struct{}{}
		if token, ok := tm.tokensManager.GetTokenByChainAddress(contract.ChainID, contract.Address); ok && !token.CustomToken {
			continue
		}
		_, found, err := tm.communityClaim(ctx, contract.ChainID, contract.Address)
		if err != nil {
			return nil, err
		}
		if !found {
			unclaimed = append(unclaimed, contract)
		}
	}
	return unclaimed, nil
}

// SaveCommunityClaims stores the communities that contracts name, to be verified.
// An empty community tells that the contract names none. What the contract names
// replaces what was known from a community that lists it.
func (tm *Manager) SaveCommunityClaims(ctx context.Context, chainID uint64, communityIDs map[common.Address]string) error {
	hidden := false
	for address, communityID := range communityIDs {
		claim, found, err := tm.communityClaim(ctx, chainID, address)
		if err != nil {
			return err
		}
		if found && communityID == claim.communityID {
			if _, err := tm.walletDB.ExecContext(ctx, `UPDATE community_asset_claims SET confirmed = TRUE WHERE chain_id = ? AND address = ?`, chainID, address); err != nil {
				return err
			}
			continue
		}
		if found && communityID == "" {
			// Without its community it would turn into an ordinary token.
			if _, err := tm.walletDB.ExecContext(ctx, `DELETE FROM tokens WHERE network_id = ? AND address = ?`, chainID, address); err != nil {
				return err
			}
		}
		if err := tm.setDiscoveredCommunityID(ctx, &types.Token{ChainID: chainID, Address: address}, communityID); err != nil {
			return err
		}
		hidden = hidden || claim.state == claimVerified || claim.state == claimUnknown
	}
	if hidden {
		tm.notifyTokenListsUpdated()
	}
	return nil
}

// UnconfirmedContracts returns the contracts known only from a community's
// description, whose own community claim has not been read.
func (tm *Manager) UnconfirmedContracts(ctx context.Context) ([]types.ChainAddress, error) {
	rows, err := tm.walletDB.QueryContext(ctx, `SELECT chain_id, address FROM community_asset_claims WHERE NOT confirmed`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var contracts []types.ChainAddress
	for rows.Next() {
		var contract types.ChainAddress
		if err := rows.Scan(&contract.ChainID, &contract.Address); err != nil {
			return nil, err
		}
		contracts = append(contracts, contract)
	}
	return contracts, rows.Err()
}

// CommunitiesToVerify returns the claims never settled, then the false and
// unknown ones last checked before recheckBefore, by community.
func (tm *Manager) CommunitiesToVerify(ctx context.Context, recheckBefore time.Time) ([]CommunityClaims, error) {
	rows, err := tm.walletDB.QueryContext(ctx, `
		SELECT community_id, chain_id, address FROM community_asset_claims
		WHERE state = ? OR (state IN (?, ?) AND checked_at < ?)
		ORDER BY state != ?, checked_at, community_id`,
		claimChecking, claimFalse, claimUnknown, recheckBefore.Unix(), claimChecking)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []CommunityClaims
	index := make(map[string]int)
	for rows.Next() {
		var communityID string
		var contract types.ChainAddress
		if err := rows.Scan(&communityID, &contract.ChainID, &contract.Address); err != nil {
			return nil, err
		}
		i, ok := index[communityID]
		if !ok {
			i = len(result)
			index[communityID] = i
			result = append(result, CommunityClaims{CommunityID: communityID})
		}
		result[i].Contracts = append(result[i].Contracts, contract)
	}
	return result, rows.Err()
}

// SettleListedClaims settles claims against the tokens their community lists:
// the listed ones are verified, the others are false.
func (tm *Manager) SettleListedClaims(ctx context.Context, claims CommunityClaims, listed []tokentypes.CommunityAsset) error {
	isListed := make(map[types.ChainAddress]struct{}, len(listed))
	for _, asset := range listed {
		isListed[types.ChainAddress{ChainID: asset.ChainID, Address: asset.Address}] = struct{}{}
	}
	dropped := false
	for _, contract := range claims.Contracts {
		if _, ok := isListed[contract]; ok {
			continue
		}
		claim, _, err := tm.communityClaim(ctx, contract.ChainID, contract.Address)
		if err != nil {
			return err
		}
		if err := setClaim(ctx, tm.walletDB, contract.ChainID, contract.Address, communityClaim{claims.CommunityID, claimFalse, claim.confirmed}); err != nil {
			return err
		}
		dropped = dropped || claim.state == claimUnknown
	}
	if dropped {
		tm.notifyTokenListsUpdated()
	}
	return tm.RegisterCommunityAssets(ctx, claims.CommunityID, listed)
}

// SettleUnknownClaims settles claims whose community was looked up and not
// found. A token whose contract can't be read stays unsettled.
func (tm *Manager) SettleUnknownClaims(ctx context.Context, claims CommunityClaims) error {
	var errs []error
	changed := false
	for _, contract := range claims.Contracts {
		claim, _, err := tm.communityClaim(ctx, contract.ChainID, contract.Address)
		if err == nil && claim.state == claimUnknown {
			errs = append(errs, setClaim(ctx, tm.walletDB, contract.ChainID, contract.Address, claim))
			continue
		}
		var token *tokentypes.Token
		if err == nil {
			token, err = tm.readContractMetadata(ctx, contract.ChainID, contract.Address)
		}
		if err == nil {
			token.CommunityData = &tokentypes.CommunityData{ID: claims.CommunityID}
			err = tm.saveCommunityToken(ctx, *token, claimUnknown, claim.confirmed)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("token %s: %w", types.TokenKey(contract.ChainID, contract.Address), err))
			continue
		}
		changed = true
	}
	if changed {
		tm.notifyTokenListsUpdated()
	}
	return errors.Join(errs...)
}

// storedToken returns the stored name, symbol and decimals of a contract, nil
// when it was never stored.
func (tm *Manager) storedToken(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
	token := &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address}}
	err := tm.walletDB.QueryRowContext(ctx, `SELECT name, symbol, decimals FROM tokens WHERE network_id = ? AND address = ?`, chainID, address).
		Scan(&token.Name, &token.Symbol, &token.Decimals)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return token, nil
}

// CommunityTokensStored tells that tokens were added to the stored community tokens.
func (tm *Manager) CommunityTokensStored() {
	tm.notifyTokenListsUpdated()
}

// notifyTokenListsUpdated tells the client and the balance controller, which
// reads the balances of the tokens it has not read yet.
func (tm *Manager) notifyTokenListsUpdated() {
	tm.signalSession.SendWalletEvent(signal.TokenListsUpdated, nil)
	tm.sendWalletEvent(walletevent.EventTokenListsUpdated)
}

func (tm *Manager) sendWalletEvent(eventType walletevent.EventType) {
	if tm.walletFeed == nil {
		return
	}
	go func() {
		defer panics.LogOnPanic()
		tm.walletFeed.Send(walletevent.Event{Type: eventType})
	}()
}
