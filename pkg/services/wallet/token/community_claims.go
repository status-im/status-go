package token

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/healthmanager/provider_errors"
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

const (
	minReadDelay = 5 * time.Minute
	maxReadDelay = 24 * time.Hour
	// maxMetadataLength bounds the names that contracts and descriptions give.
	maxMetadataLength = 100
	// maxUnfollowedAssets limits the tokens registered for a community that the
	// user neither joined nor spectates. Received ones are registered beyond it.
	maxUnfollowedAssets = 200
)

type communityClaim struct {
	communityID string
	state       claimState
	// confirmed tells that the contract was read, so communityID is not only
	// what the description of a community that lists it says.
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
// Received tokens that name communityID are verified if it lists them. The
// others stay to be looked up, as the description can be older than them.
// Unless the community is followed, it lists at most maxUnfollowedAssets others.
func (tm *Manager) RegisterCommunityAssets(ctx context.Context, communityID string, listed []tokentypes.CommunityAsset, followed bool) error {
	open, err := tm.openClaims(ctx, communityID)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		var received []tokentypes.CommunityAsset
		for _, asset := range listed {
			contract := types.ChainAddress{ChainID: asset.ChainID, Address: asset.Address}
			if _, ok := open[contract]; ok {
				received = append(received, asset)
				delete(open, contract)
			}
		}
		if err := tm.registerCommunityAssets(ctx, communityID, received, len(received)); err != nil {
			return err
		}
		for _, state := range open {
			if state == claimUnknown {
				if err := tm.HideUnknownCommunityAssets(ctx, communityID); err != nil {
					return err
				}
				break
			}
		}
	}
	limit := len(listed)
	if !followed {
		var registered int
		err := tm.walletDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM community_asset_claims WHERE community_id = ? AND state = ?`, communityID, claimVerified).Scan(&registered)
		if err != nil {
			return err
		}
		limit = maxUnfollowedAssets - registered
	}
	return tm.registerCommunityAssets(ctx, communityID, listed, limit)
}

// openClaims returns the contracts that name communityID and are not verified.
func (tm *Manager) openClaims(ctx context.Context, communityID string) (map[types.ChainAddress]claimState, error) {
	rows, err := tm.walletDB.QueryContext(ctx, `SELECT chain_id, address, state FROM community_asset_claims WHERE community_id = ? AND confirmed AND state IN (?, ?, ?)`,
		communityID, claimChecking, claimFalse, claimUnknown)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := make(map[types.ChainAddress]claimState)
	for rows.Next() {
		var contract types.ChainAddress
		var state claimState
		if err := rows.Scan(&contract.ChainID, &contract.Address, &state); err != nil {
			return nil, err
		}
		open[contract] = state
	}
	return open, rows.Err()
}

// HideUnknownCommunityAssets hides the tokens of a community that was not found
// before, until they are verified.
func (tm *Manager) HideUnknownCommunityAssets(ctx context.Context, communityID string) error {
	result, err := tm.walletDB.ExecContext(ctx, `UPDATE community_asset_claims SET state = ? WHERE community_id = ? AND state = ?`, claimChecking, communityID, claimUnknown)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count > 0 {
		tm.notifyTokenListsUpdated()
		tm.sendWalletEvent(walletevent.EventCommunityAssetClaimed)
	}
	return err
}

func (tm *Manager) registerCommunityAssets(ctx context.Context, communityID string, listed []tokentypes.CommunityAsset, limit int) error {
	var errs []error
	added := 0
	for _, asset := range listed {
		if added >= limit {
			break
		}
		registered, err := tm.registerCommunityAsset(ctx, communityID, asset)
		if err != nil {
			errs = append(errs, fmt.Errorf("token %s: %w", types.TokenKey(asset.ChainID, asset.Address), err))
		}
		if registered {
			added++
		}
	}
	if added > 0 {
		tm.notifyTokenListsUpdated()
	}
	return errors.Join(errs...)
}

func (tm *Manager) registerCommunityAsset(ctx context.Context, communityID string, asset tokentypes.CommunityAsset) (bool, error) {
	if asset.Address == (common.Address{}) || asset.Decimals > math.MaxUint8 {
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
	if !claim.confirmed {
		ordinary, err := tm.isOrdinaryCustom(ctx, asset.ChainID, asset.Address)
		if err != nil {
			return false, err
		}
		if ordinary {
			// Only its contract can turn it into a community token.
			if claim.communityID == communityID {
				return false, nil
			}
			if err := setClaim(ctx, tm.walletDB, asset.ChainID, asset.Address, communityClaim{communityID, claimChecking, false}); err != nil {
				return false, err
			}
			tm.sendWalletEvent(walletevent.EventCommunityAssetClaimed)
			return false, nil
		}
	}
	return tm.saveCommunityToken(ctx, tokentypes.Token{
		Token: &types.Token{
			ChainID:  asset.ChainID,
			Address:  asset.Address,
			Name:     asset.Name,
			Symbol:   asset.Symbol,
			Decimals: asset.Decimals,
		},
		CommunityData: &tokentypes.CommunityData{ID: communityID},
	}, func(ctx context.Context, db sqlExecer) (bool, error) {
		return true, setClaim(ctx, db, asset.ChainID, asset.Address, communityClaim{communityID, claimVerified, claim.confirmed})
	})
}

// isOrdinaryCustom tells whether a contract is stored as a token of no community.
func (tm *Manager) isOrdinaryCustom(ctx context.Context, chainID uint64, address common.Address) (bool, error) {
	var count int
	err := tm.walletDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM tokens WHERE network_id = ? AND address = ? AND (community_id IS NULL OR community_id = '')`, chainID, address).Scan(&count)
	return count > 0, err
}

func boundedMetadata(text string) string {
	runes := []rune(text)
	return string(runes[:min(len(runes), maxMetadataLength)])
}

// saveCommunityToken stores a community token if saveClaim stores its claim, and
// removes the custom token of the same contract. It returns whether it stored them.
func (tm *Manager) saveCommunityToken(ctx context.Context, token tokentypes.Token, saveClaim func(context.Context, sqlExecer) (bool, error)) (saved bool, err error) {
	row := *token.Token
	row.Name, row.Symbol = boundedMetadata(row.Name), boundedMetadata(row.Symbol)
	token.Token = &row
	err = tm.tokensManager.DeleteCustom(ctx, token.Key(), func(ctx context.Context) (err error) {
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
		if saved, err = saveClaim(ctx, tx); err != nil || !saved {
			return err
		}
		return upsertCustomSQL(ctx, tx, token)
	})
	return saved && err == nil, err
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func setClaim(ctx context.Context, db sqlExecer, chainID uint64, address common.Address, claim communityClaim) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO community_asset_claims (chain_id, address, community_id, state, confirmed, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (chain_id, address) DO UPDATE SET community_id = excluded.community_id, state = excluded.state, confirmed = excluded.confirmed, checked_at = excluded.checked_at, checks = 0`,
		chainID, address, claim.communityID, claim.state, claim.confirmed, time.Now().Unix())
	return err
}

// settleClaim sets the state of a claim that was not verified meanwhile. It
// returns whether it did.
func settleClaim(ctx context.Context, db sqlExecer, communityID string, contract types.ChainAddress, state claimState) (bool, error) {
	result, err := db.ExecContext(ctx, `UPDATE community_asset_claims SET state = ?, checked_at = ?, checks = checks + 1 WHERE chain_id = ? AND address = ? AND community_id = ? AND state != ?`,
		state, time.Now().Unix(), contract.ChainID, contract.Address, communityID, claimVerified)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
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
		// A custom token listed by the community it names becomes a community token.
		becomesCommunityToken := !claim.confirmed && claim.state == claimChecking
		if found && communityID == claim.communityID && !becomesCommunityToken {
			if _, err := tm.walletDB.ExecContext(ctx, `UPDATE community_asset_claims SET confirmed = TRUE WHERE chain_id = ? AND address = ?`, chainID, address); err != nil {
				return err
			}
			continue
		}
		if found && communityID == "" {
			// Without its community it would turn into an ordinary token.
			if _, err := tm.walletDB.ExecContext(ctx, `DELETE FROM tokens WHERE network_id = ? AND address = ? AND community_id != ''`, chainID, address); err != nil {
				return err
			}
		}
		if err := tm.setDiscoveredCommunityID(ctx, &types.Token{ChainID: chainID, Address: address}, communityID); err != nil {
			return err
		}
		hidden = hidden || claim.state == claimVerified || claim.state == claimUnknown || (becomesCommunityToken && communityID != "")
	}
	if hidden {
		tm.notifyTokenListsUpdated()
	}
	return nil
}

// UnconfirmedContract is a contract whose own community claim has not been read.
type UnconfirmedContract struct {
	types.ChainAddress
	// ReadAfter is in the future when reading it failed lately.
	ReadAfter time.Time
}

// UnconfirmedContracts returns the contracts whose own community claim has not
// been read: those known from a community's description, or that gave no answer.
// Their order is random, so that a few that always fail don't hold up the others.
func (tm *Manager) UnconfirmedContracts(ctx context.Context) ([]UnconfirmedContract, error) {
	rows, err := tm.walletDB.QueryContext(ctx, `SELECT chain_id, address, failed_reads, read_at FROM community_asset_claims WHERE NOT confirmed ORDER BY RANDOM()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var contracts []UnconfirmedContract
	for rows.Next() {
		var contract UnconfirmedContract
		var failedReads int
		var readAt int64
		if err := rows.Scan(&contract.ChainID, &contract.Address, &failedReads, &readAt); err != nil {
			return nil, err
		}
		contract.ReadAfter = time.Unix(readAt, 0)
		if failedReads > 0 {
			contract.ReadAfter = contract.ReadAfter.Add(min(minReadDelay<<min(failedReads-1, 10), maxReadDelay))
		}
		contracts = append(contracts, contract)
	}
	return contracts, rows.Err()
}

// SaveUnreadContracts stores contracts whose claim could not be read. The ones
// marked true could be reached, so reading them too soon would fail again.
func (tm *Manager) SaveUnreadContracts(ctx context.Context, chainID uint64, contracts map[common.Address]bool) error {
	for address, reached := range contracts {
		var readAt int64
		if reached {
			readAt = time.Now().Unix()
		}
		_, err := tm.walletDB.ExecContext(ctx, `
			INSERT INTO community_asset_claims (chain_id, address, community_id, state, confirmed, failed_reads, read_at) VALUES (?, ?, '', ?, FALSE, ?, ?)
			ON CONFLICT (chain_id, address) DO UPDATE SET failed_reads = failed_reads + 1, read_at = excluded.read_at WHERE NOT confirmed AND excluded.read_at > 0`,
			chainID, address, claimNone, reached, readAt)
		if err != nil {
			return err
		}
	}
	return nil
}

// CommunitiesToVerify returns the claims never settled, then the false and
// unknown ones last checked before recheckBefore, by community. Each check that
// changes nothing puts off the next one by a day more, up to a week.
func (tm *Manager) CommunitiesToVerify(ctx context.Context, recheckBefore time.Time) ([]CommunityClaims, error) {
	rows, err := tm.walletDB.QueryContext(ctx, `
		SELECT community_id, chain_id, address FROM community_asset_claims
		WHERE state = ? OR (state IN (?, ?) AND checked_at < ? - ? * MAX(MIN(checks, 7) - 1, 0))
		ORDER BY state != ?, checked_at, community_id`,
		claimChecking, claimFalse, claimUnknown, recheckBefore.Unix(), int64((24 * time.Hour).Seconds()), claimChecking)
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
	byContract := make(map[types.ChainAddress]tokentypes.CommunityAsset, len(listed))
	for _, asset := range listed {
		byContract[types.ChainAddress{ChainID: asset.ChainID, Address: asset.Address}] = asset
	}
	var verified []tokentypes.CommunityAsset
	dropped := false
	for _, contract := range claims.Contracts {
		if asset, ok := byContract[contract]; ok {
			verified = append(verified, asset)
			continue
		}
		claim, _, err := tm.communityClaim(ctx, contract.ChainID, contract.Address)
		if err != nil {
			return err
		}
		settled, err := settleClaim(ctx, tm.walletDB, claims.CommunityID, contract, claimFalse)
		if err != nil {
			return err
		}
		dropped = dropped || (settled && claim.state == claimUnknown)
	}
	if dropped {
		tm.notifyTokenListsUpdated()
	}
	return tm.registerCommunityAssets(ctx, claims.CommunityID, verified, len(verified))
}

// isUnusableAnswer tells that a contract exists and was reached, but rejected
// the call or returned something else than asked for.
func isUnusableAnswer(err error) bool {
	if err == nil || errors.Is(err, bind.ErrNoCode) {
		return false
	}
	// The errors of the abi package have no type. An opcode that one provider
	// doesn't know was tried on the others too.
	return provider_errors.IsRevertError(err) || strings.HasPrefix(err.Error(), "abi") || strings.Contains(err.Error(), "invalid opcode")
}

// SettleUnknownClaims settles claims whose community was looked up and not
// found. A contract that answers without a name is no token, so its claim is
// false. A token whose contract can't be reached stays unsettled.
func (tm *Manager) SettleUnknownClaims(ctx context.Context, claims CommunityClaims) error {
	var errs []error
	changed := false
	for _, contract := range claims.Contracts {
		settled, err := tm.settleUnknownClaim(ctx, claims.CommunityID, contract)
		if err != nil {
			errs = append(errs, fmt.Errorf("token %s: %w", types.TokenKey(contract.ChainID, contract.Address), err))
		}
		changed = changed || settled
	}
	if changed {
		tm.notifyTokenListsUpdated()
	}
	return errors.Join(errs...)
}

// settleUnknownClaim returns whether the token has become visible.
func (tm *Manager) settleUnknownClaim(ctx context.Context, communityID string, contract types.ChainAddress) (bool, error) {
	claim, _, err := tm.communityClaim(ctx, contract.ChainID, contract.Address)
	if err != nil {
		return false, err
	}
	if claim.state == claimUnknown {
		_, err := settleClaim(ctx, tm.walletDB, communityID, contract, claimUnknown)
		return false, err
	}
	token, err := tm.readContractMetadata(ctx, contract.ChainID, contract.Address)
	if isUnusableAnswer(err) {
		_, err := settleClaim(ctx, tm.walletDB, communityID, contract, claimFalse)
		return false, err
	}
	if err != nil {
		return false, err
	}
	token.CommunityData = &tokentypes.CommunityData{ID: communityID}
	return tm.saveCommunityToken(ctx, *token, func(ctx context.Context, db sqlExecer) (bool, error) {
		return settleClaim(ctx, db, communityID, contract, claimUnknown)
	})
}

// claimedCommunities returns the communities that contracts name, and an empty
// one for the contracts of the user's own custom tokens.
func (tm *Manager) claimedCommunities() (map[types.ChainAddress]string, error) {
	rows, err := tm.walletDB.Query(`
		SELECT chain_id, address, community_id FROM community_asset_claims WHERE community_id != '' AND confirmed
		UNION ALL
		SELECT network_id, address, '' FROM tokens WHERE community_id IS NULL OR community_id = ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	communityIDs := make(map[types.ChainAddress]string)
	for rows.Next() {
		var contract types.ChainAddress
		var communityID string
		if err := rows.Scan(&contract.ChainID, &contract.Address, &communityID); err != nil {
			return nil, err
		}
		communityIDs[contract] = communityID
	}
	return communityIDs, rows.Err()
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
