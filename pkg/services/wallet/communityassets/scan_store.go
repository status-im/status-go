package communityassets

import (
	"context"
	"database/sql"

	"github.com/ethereum/go-ethereum/common"
)

// ScanStore keeps the blocks whose incoming transfers are to be searched for
// tokens, for each account.
type ScanStore struct {
	db *sql.DB
}

func NewScanStore(db *sql.DB) *ScanStore {
	return &ScanStore{db: db}
}

// scan is a range of blocks searched from the newest to the oldest.
type scan struct {
	// lastBlock is the oldest block to search, 0 for the history before the first fetch.
	lastBlock uint64
	// nextBlock is the newest block not searched yet, 0 when none was searched.
	nextBlock uint64
	done      bool
}

// unfinished returns the ranges left to search. The history before the first
// fetch is one of them until it is stored as done.
func (s *ScanStore) unfinished(ctx context.Context, chainID uint64, account common.Address) ([]scan, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT last_block, next_block, done FROM received_tokens_scans WHERE chain_id = ? AND account = ? ORDER BY last_block DESC`, chainID, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var scans []scan
	historyStored := false
	for rows.Next() {
		var stored scan
		if err := rows.Scan(&stored.lastBlock, &stored.nextBlock, &stored.done); err != nil {
			return nil, err
		}
		historyStored = historyStored || stored.lastBlock == 0
		if !stored.done {
			scans = append(scans, stored)
		}
	}
	if !historyStored {
		scans = append(scans, scan{})
	}
	return scans, rows.Err()
}

// addSkipped adds the blocks of a fetch that left out transfers.
func (s *ScanStore) addSkipped(ctx context.Context, chainID uint64, account common.Address, fromBlock, toBlock uint64) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO received_tokens_scans (chain_id, account, last_block, next_block) VALUES (?, ?, ?, ?)`,
		chainID, account, fromBlock, toBlock)
	return err
}

func (s *ScanStore) set(ctx context.Context, chainID uint64, account common.Address, value scan) error {
	if value.done && value.lastBlock > 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM received_tokens_scans WHERE chain_id = ? AND account = ? AND last_block = ?`, chainID, account, value.lastBlock)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO received_tokens_scans (chain_id, account, last_block, next_block, done) VALUES (?, ?, ?, ?, ?)`,
		chainID, account, value.lastBlock, value.nextBlock, value.done)
	return err
}
