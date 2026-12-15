package ens

import (
	"context"
	"database/sql"
	"errors"
)

type Persistence struct {
	db *sql.DB
}

func NewPersistence(db *sql.DB) *Persistence {
	return &Persistence{db: db}
}

func (p *Persistence) GetENSToBeVerified(now uint64) ([]*VerificationRecord, error) {
	rows, err := p.db.Query(`SELECT public_key, name, verified, verified_at, clock, verification_retries, next_retry FROM ens_verification_records WHERE NOT(verified) AND verification_retries < ? AND next_retry <= ?`, maxRetries, now)
	if err != nil {
		return nil, err
	}

	var records []*VerificationRecord
	for rows.Next() {
		var record VerificationRecord
		err := rows.Scan(&record.PublicKey, &record.Name, &record.Verified, &record.VerifiedAt, &record.Clock, &record.VerificationRetries, &record.NextRetry)
		if err != nil {
			return nil, err
		}
		records = append(records, &record)
	}

	return records, nil
}

// UpdateRecords stores the outcome of the records and returns those stored. A
// record whose name was replaced since it was read is skipped.
func (p *Persistence) UpdateRecords(records []*VerificationRecord) (updated []*VerificationRecord, err error) {
	var tx *sql.Tx
	tx, err = p.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return nil, err
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	var stmt *sql.Stmt
	stmt, err = tx.Prepare(`UPDATE ens_verification_records SET verified = ?, verified_at = ?, verification_retries = ?, next_retry = ? WHERE public_key = ? AND name = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	for _, record := range records {
		var result sql.Result
		result, err = stmt.Exec(record.Verified, record.VerifiedAt, record.VerificationRetries, record.NextRetry, record.PublicKey, record.Name)
		if err != nil {
			return nil, err
		}
		var affected int64
		affected, err = result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 1 {
			updated = append(updated, record)
		}
	}

	return updated, nil
}

// AddRecord adds a record or return the latest available if already in the database and
// hasn't changed
func (p *Persistence) AddRecord(record VerificationRecord, now uint64) (response *VerificationRecord, err error) {
	if !record.Valid() {
		err = errors.New("invalid ens record")
		return
	}
	var tx *sql.Tx
	tx, err = p.db.BeginTx(context.Background(), &sql.TxOptions{})
	if err != nil {
		return
	}

	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		// don't shadow original error
		_ = tx.Rollback()
	}()

	dbRecord := &VerificationRecord{PublicKey: record.PublicKey}

	err = tx.QueryRow(`SELECT name, clock, verified, verified_at, verification_retries FROM ens_verification_records WHERE public_key = ?`, record.PublicKey).Scan(&dbRecord.Name, &dbRecord.Clock, &dbRecord.Verified, &dbRecord.VerifiedAt, &dbRecord.VerificationRetries)
	if err != nil && err != sql.ErrNoRows {
		return
	}

	if dbRecord.Name == record.Name && dbRecord.Clock < record.Clock && dbRecord.failedForGood() &&
		dbRecord.VerifiedAt+uint64(recheckFinalAfter.Seconds()) <= now {
		_, err = tx.Exec(`UPDATE ens_verification_records SET clock = ?, verification_retries = 0, next_retry = 0 WHERE public_key = ?`, record.Clock, record.PublicKey)
		if err != nil {
			return
		}
		dbRecord.Clock = record.Clock
		dbRecord.VerificationRetries = 0
		response = dbRecord
		return
	}

	if dbRecord.Clock >= record.Clock || dbRecord.Name == record.Name {
		response = dbRecord
		return
	}

	_, err = tx.Exec(`INSERT INTO ens_verification_records(public_key, name, clock) VALUES (?,?,?)`, record.PublicKey, record.Name, record.Clock)
	return
}

func (p *Persistence) GetVerifiedRecord(publicKey string) (*VerificationRecord, error) {
	record := &VerificationRecord{}
	err := p.db.QueryRow(`SELECT name, clock FROM ens_verification_records WHERE verified AND public_key =  ?`, publicKey).Scan(&record.Name, &record.Clock)
	switch err {
	case sql.ErrNoRows:
		return nil, nil
	case nil:
		return record, nil
	}

	return nil, err

}

// WithdrawClaim drops the name a contact claimed before clock.
func (p *Persistence) WithdrawClaim(publicKey string, clock uint64) error {
	_, err := p.db.Exec(`DELETE FROM ens_verification_records WHERE public_key = ? AND clock < ?`, publicKey, clock)
	return err
}
