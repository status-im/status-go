-- community_id is empty when the contract names no community.
-- confirmed: the community was read from the contract.
-- state: 0 none, 1 checking, 2 verified, 3 false, 4 unknown
CREATE TABLE IF NOT EXISTS community_asset_claims (
    chain_id UNSIGNED BIGINT NOT NULL,
    address VARCHAR NOT NULL,
    community_id TEXT NOT NULL,
    state INTEGER NOT NULL,
    confirmed BOOLEAN NOT NULL,
    checked_at BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (chain_id, address)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_community_asset_claims_community ON community_asset_claims (community_id);

INSERT OR IGNORE INTO community_asset_claims (chain_id, address, community_id, state, confirmed)
SELECT network_id, address, community_id, 1, TRUE FROM tokens WHERE community_id IS NOT NULL AND community_id != '';

-- Transfers of blocks above next_block have been searched for received tokens.
CREATE TABLE IF NOT EXISTS received_tokens_scans (
    chain_id UNSIGNED BIGINT NOT NULL,
    account VARCHAR NOT NULL,
    next_block UNSIGNED BIGINT NOT NULL DEFAULT 0,
    done BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (chain_id, account)
) WITHOUT ROWID;
