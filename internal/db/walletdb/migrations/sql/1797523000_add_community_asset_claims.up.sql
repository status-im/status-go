-- community_id is empty when the contract names no community.
-- confirmed: the contract was read, so the community is the one it names.
-- state: 0 none, 1 checking, 2 verified, 3 false, 4 unknown
-- checked_at, checks: when the state was last settled, and how often.
-- failed_reads, read_at: how often the contract could not be read, and when last.
CREATE TABLE IF NOT EXISTS community_asset_claims (
    chain_id UNSIGNED BIGINT NOT NULL,
    address VARCHAR NOT NULL,
    community_id TEXT NOT NULL,
    state INTEGER NOT NULL,
    confirmed BOOLEAN NOT NULL,
    checked_at BIGINT NOT NULL DEFAULT 0,
    checks INTEGER NOT NULL DEFAULT 0,
    failed_reads INTEGER NOT NULL DEFAULT 0,
    read_at BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (chain_id, address)
) WITHOUT ROWID;

INSERT OR IGNORE INTO community_asset_claims (chain_id, address, community_id, state, confirmed)
SELECT network_id, address, community_id, community_id != '', TRUE FROM tokens WHERE community_id IS NOT NULL;

