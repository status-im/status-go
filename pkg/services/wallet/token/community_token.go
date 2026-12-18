package token

import (
	"context"
	"database/sql"
	"fmt"

	"go.uber.org/zap"

	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/community-tokens/assets"
	"github.com/status-im/status-go/internal/logutils"
	communitytoken "github.com/status-im/status-go/internal/protocol/communities/token"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

func (tm *Manager) discoverTokenCommunityID(ctx context.Context, token *tokentypes.Token, address common.Address) {
	if token == nil || token.CommunityData != nil {
		// Token is invalid or is alrady discovered. Nothing to do here.
		return
	}
	if claim, found, err := tm.communityClaim(ctx, token.ChainID, address); err != nil || (found && claim.confirmed) {
		return
	}
	if communityID, ok := tm.readContractCommunity(ctx, token.ChainID, address); ok {
		tm.saveContractCommunity(ctx, token.ChainID, address, communityID)
	}
}

// readContractCommunity returns the community that a contract names, and
// whether its answer can be used.
func (tm *Manager) readContractCommunity(ctx context.Context, chainID uint64, address common.Address) (string, bool) {
	backend, err := tm.ethClientGetter.EthClient(chainID)
	if err != nil {
		return "", false
	}
	caller, err := assets.NewAssetsCaller(address, backend)
	if err != nil {
		return "", false
	}
	uri, err := caller.BaseTokenURI(&bind.CallOpts{
		Context: ctx,
	})
	if err != nil {
		// A contract without baseTokenURI names no community.
		return "", isUnusableAnswer(err)
	}
	communityID := CommunityIDFromTokenURI(uri)
	return communityID, communityID != "" || uri == ""
}

func (tm *Manager) saveContractCommunity(ctx context.Context, chainID uint64, address common.Address, communityID string) {
	// An empty community ID prevents further checks.
	if err := tm.SaveCommunityClaims(ctx, chainID, map[common.Address]string{address: communityID}); err != nil {
		logutils.ZapLogger().Error("Cannot update community id", zap.Error(err))
		return
	}
	if communityID != "" {
		tm.sendWalletEvent(walletevent.EventCommunityAssetClaimed)
	}
}

// setDiscoveredCommunityID stores the community that the contract of token
// names. The token is no community token until that claim is settled.
func (tm *Manager) setDiscoveredCommunityID(ctx context.Context, token *types.Token, communityID string) error {
	claim := communityClaim{communityID, claimNone, true}
	if communityID != "" {
		claim.state = claimChecking
	}
	persist := func(ctx context.Context) error {
		if err := setClaim(ctx, tm.walletDB, token.ChainID, token.Address, claim); err != nil {
			return err
		}
		_, err := tm.walletDB.ExecContext(ctx, "UPDATE tokens SET community_id=? WHERE network_id=? AND address=?", communityID, token.ChainID, token.Address)
		return err
	}
	if communityID != "" {
		return tm.tokensManager.DeleteCustom(ctx, token.Key(), persist)
	}
	return persist(ctx)
}

func (tm *Manager) GetCommunityTokenType(chainID uint64, tokenContractAddress string) (protobuf.CommunityTokenType, error) {
	if tm.communityTokensDB != nil {
		return tm.communityTokensDB.GetTokenType(chainID, tokenContractAddress)
	}
	return protobuf.CommunityTokenType_UNKNOWN_TOKEN_TYPE, nil
}

func (tm *Manager) GetCommunityTokenPrivilegesLevel(chainID uint64, tokenContractAddress string) (communitytoken.PrivilegesLevel, error) {
	if tm.communityTokensDB != nil {
		return tm.communityTokensDB.GetTokenPrivilegesLevel(chainID, tokenContractAddress)
	}
	return communitytoken.CommunityLevel, nil
}

func (tm *Manager) getDiscoveredTokens(onlyCommunityCustoms bool) ([]*tokentypes.Token, error) {
	query := `SELECT t.address, t.name, t.symbol, t.decimals, t.network_id, t.community_id
		FROM tokens t JOIN community_asset_claims c ON c.chain_id = t.network_id AND c.address = t.address
		WHERE t.community_id IS NOT NULL AND t.community_id != '' AND c.state = ?`
	args := []any{claimVerified}
	if !onlyCommunityCustoms {
		query = "SELECT address, name, symbol, decimals, network_id, community_id FROM tokens WHERE community_id IS NULL OR community_id = ''"
		args = nil
	}

	rows, err := tm.walletDB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*tokentypes.Token
	for rows.Next() {
		token := &tokentypes.Token{
			Token: &types.Token{},
		}
		var communityIDDB sql.NullString
		err := rows.Scan(&token.Address, &token.Name, &token.Symbol, &token.Decimals, &token.ChainID, &communityIDDB)
		if err != nil {
			return nil, err
		}

		if communityIDDB.Valid {
			token.CommunityData = &tokentypes.CommunityData{
				ID: communityIDDB.String,
			}

			if lvl, err := tm.GetCommunityTokenPrivilegesLevel(token.ChainID, token.Address.Hex()); err == nil {
				privilegesLevel := int(lvl)
				token.PrivilegesLevel = &privilegesLevel
			}

			// No image URL: only tokens of community_tokens have an image to serve.
			_ = tm.fillCommunityData(token)
		}
		result = append(result, token)
	}

	return result, rows.Err()
}

func (tm *Manager) GetCustoms(onlyCommunityCustoms bool) ([]*tokentypes.Token, error) {
	var (
		result         []*tokentypes.Token
		processedToken = make(map[string]struct{})
	)

	// It's important to process community tokens first, cause we rely to community tokens stored to community_tokens table, then discovered tokens.
	if onlyCommunityCustoms && tm.communityTokensDB != nil {
		communityTokens, err := tm.communityTokensDB.GetTokens()
		if err != nil {
			return nil, err
		}

		claimed, err := tm.claimedCommunities()
		if err != nil {
			return nil, err
		}

		for _, communityToken := range communityTokens {
			contract := types.ChainAddress{ChainID: uint64(communityToken.ChainID), Address: common.HexToAddress(communityToken.Address)}
			if communityID, ok := claimed[contract]; ok && communityID != communityToken.CommunityID {
				continue
			}
			if _, ok := processedToken[types.TokenKey(contract.ChainID, contract.Address)]; ok {
				continue
			}
			privilegesLevel := int(communityToken.PrivilegesLevel)
			token := &tokentypes.Token{
				Token: &types.Token{
					Address:  common.HexToAddress(communityToken.Address),
					Name:     communityToken.Name,
					Symbol:   communityToken.Symbol,
					Decimals: uint(communityToken.Decimals),
					ChainID:  uint64(communityToken.ChainID),
					LogoURI:  communityToken.Base64Image,
				},
				CommunityData: &tokentypes.CommunityData{
					ID: communityToken.CommunityID,
				},
				Soulbound:       !communityToken.Transferable,
				PrivilegesLevel: &privilegesLevel,
			}

			if tm.communityTokenImageBuilder != nil {
				token.LogoURI = tm.communityTokenImageBuilder.MakeCommunityTokenImagesURL(token.CommunityData.ID, token.ChainID, token.Symbol)
			}

			processedToken[token.Key()] = struct{}{}
			result = append(result, token)
		}
	}

	discoveredTokens, err := tm.getDiscoveredTokens(onlyCommunityCustoms)
	if err != nil {
		return nil, err
	}

	for _, discoveredToken := range discoveredTokens {
		if _, ok := processedToken[discoveredToken.Key()]; ok {
			continue
		}
		processedToken[discoveredToken.Key()] = struct{}{}
		result = append(result, discoveredToken)
	}

	return result, nil
}

func (tm *Manager) getCustomByChainAddress(onlyCommunityCustoms bool, chainID uint64, address common.Address) (*tokentypes.Token, error) {
	communityTokens, err := tm.GetCustoms(onlyCommunityCustoms)
	if err != nil {
		return nil, err
	}
	for _, ct := range communityTokens {
		if ct.Address == address && ct.ChainID == chainID {
			return ct, nil
		}
	}
	return nil, fmt.Errorf("custom token not found: chainID %d, address %s", chainID, address)
}

func (tm *Manager) UpsertCustom(token tokentypes.Token) error {
	if token.Token == nil {
		return fmt.Errorf("custom token is nil")
	}
	if token.CommunityData != nil && token.CommunityData.ID != "" {
		_, err := tm.saveCommunityToken(context.Background(), token, func(ctx context.Context, db sqlExecer) (bool, error) {
			return true, setClaim(ctx, db, token.ChainID, token.Address, communityClaim{token.CommunityData.ID, claimVerified, true})
		})
		return err
	}
	return tm.tokensManager.UpsertCustom(context.Background(), token.Token, func(ctx context.Context, row *types.Token) error {
		return upsertCustomSQL(ctx, tm.walletDB, tokentypes.Token{Token: row, CommunityData: token.CommunityData})
	})
}

func upsertCustomSQL(ctx context.Context, db sqlExecer, token tokentypes.Token) error {
	var communityID any
	if token.CommunityData != nil && token.CommunityData.ID != "" {
		communityID = token.CommunityData.ID
	}
	_, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO tokens (network_id,address,name,symbol,decimals,community_id) VALUES (?,?,?,?,?,?)", token.ChainID, token.Address, token.Name, token.Symbol, token.Decimals, communityID)
	return err
}

func (tm *Manager) DeleteCustom(chainID uint64, address common.Address) error {
	return tm.tokensManager.DeleteCustom(context.Background(), types.TokenKey(chainID, address), func(ctx context.Context) error {
		_, err := tm.walletDB.ExecContext(ctx, `DELETE FROM tokens WHERE address=? AND network_id=?`, address, chainID)
		return err
	})
}

func (tm *Manager) fillCommunityData(token *tokentypes.Token) error {
	if token == nil || token.CommunityData == nil || tm.communityManager == nil {
		return nil
	}

	communityInfo, _, err := tm.communityManager.GetCommunityInfo(token.CommunityData.ID)
	if err != nil {
		return err
	}
	if err == nil && communityInfo != nil {
		// Fetched data from cache. Cache is refreshed during every wallet token list call.
		token.CommunityData.Name = communityInfo.CommunityName
		token.CommunityData.Color = communityInfo.CommunityColor
		token.CommunityData.Image = communityInfo.CommunityImage
	}
	return nil
}
