package communityassets

import (
	"context"
	"database/sql"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// ScanStore keeps how far back the incoming transfers of an account have been
// searched for tokens.
type ScanStore struct {
	db *sql.DB
}

func NewScanStore(db *sql.DB) *ScanStore {
	return &ScanStore{db: db}
}

type scan struct {
	// nextBlock is the newest block not searched yet, 0 when none was searched.
	nextBlock uint64
	done      bool
}

func (s *ScanStore) get(ctx context.Context, chainID uint64, account common.Address) (scan, error) {
	var result scan
	err := s.db.QueryRowContext(ctx, `SELECT next_block, done FROM received_tokens_scans WHERE chain_id = ? AND account = ?`, chainID, account).
		Scan(&result.nextBlock, &result.done)
	if errors.Is(err, sql.ErrNoRows) {
		return scan{}, nil
	}
	return result, err
}

func (s *ScanStore) set(ctx context.Context, chainID uint64, account common.Address, value scan) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO received_tokens_scans (chain_id, account, next_block, done) VALUES (?, ?, ?, ?)`,
		chainID, account, value.nextBlock, value.done)
	return err
}
