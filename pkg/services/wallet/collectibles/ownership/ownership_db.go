package ownership

//go:generate go tool mockgen -package=mock_ownership -source=ownership_db.go -destination=mock/ownership_db.go

import (
	"database/sql"
	"fmt"
	"math/big"
	"sync"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common"

	"github.com/jmoiron/sqlx"

	"github.com/status-im/status-go/internal/db/sqlite"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/pkg/services/wallet/bigint"
	w_common "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
)

const InvalidTimestamp = int64(-1)

type OwnershipStorage interface {
	GetOwnership(id thirdparty.CollectibleUniqueID) ([]thirdparty.AccountBalance, error)
	Update(chainID w_common.ChainID, ownerAddress common.Address, balances []thirdparty.CollectibleIDBalance, timestamp int64) (removedIDs, updatedIDs, insertedIDs []thirdparty.CollectibleUniqueID, err error)
	Upsert(chainID w_common.ChainID, ownerAddress common.Address, balances []thirdparty.CollectibleIDBalance) (updatedIDs, insertedIDs []thirdparty.CollectibleUniqueID, err error)
	SetTransferID(ownerAddress common.Address, id thirdparty.CollectibleUniqueID, transferID common.Hash) (bool, error)
	GetTransferID(ownerAddress common.Address, id thirdparty.CollectibleUniqueID) (*common.Hash, error)
	GetCollectiblesWithNoTransferID(account common.Address, chainID w_common.ChainID) ([]thirdparty.CollectibleUniqueID, error)
	GetLatestOwnershipUpdateTimestamp(chainID w_common.ChainID) (int64, error)
	GetOwnedCollectibles(chainIDs []w_common.ChainID, ownerAddresses []common.Address, offset int, limit int) ([]thirdparty.CollectibleUniqueID, error)
	FetchCachedCollectibleOwnersByContractAddress(chainID w_common.ChainID, contractAddress common.Address) (*thirdparty.CollectibleContractOwnership, error)
	GetOwnedCollectible(chainID w_common.ChainID, ownerAddresses common.Address, contractAddress common.Address, tokenID *big.Int) (*thirdparty.CollectibleUniqueID, error)
	GetIDsNotInDB(ownerAddress common.Address, newIDs []thirdparty.CollectibleUniqueID) ([]thirdparty.CollectibleUniqueID, error)
	GetOwnershipUpdateTimestamp(owner common.Address, chainID w_common.ChainID) (int64, error)
}

type OwnershipDB struct {
	db *sql.DB
	mu sync.Mutex
}

func NewOwnershipDB(sqlDb *sql.DB) *OwnershipDB {
	return &OwnershipDB{
		db: sqlDb,
	}
}

const selectOwnershipColumns = "chain_id, contract_address, token_id"

const collectiblesOwnershipColumns = "token_id, owner_address, balance"

const ownershipTimestampColumns = "owner_address, chain_id, timestamp"
const selectOwnershipTimestampColumns = "timestamp"

// The TEMP tables are connection-local, so this must run on the same connection
// as the statements that read them: pass the transaction, not the pooled *sql.DB.
func insertTmpOwnership(
	db sqlite.StatementExecutor,
	chainID w_common.ChainID,
	ownerAddress common.Address,
	balances []thirdparty.CollectibleIDBalance,
	uuid string,
) error {
	// Put old/new ownership data into temp tables
	// NOTE: Temp table CREATE doesn't work with prepared statements,
	// so we have to use Exec directly
	_, err := db.Exec(fmt.Sprintf(`
		DROP TABLE IF EXISTS temp.old_collectibles_ownership_cache_%[1]s;
		CREATE TABLE temp.old_collectibles_ownership_cache_%[1]s(
			contract_address VARCHAR NOT NULL,
			token_id BLOB NOT NULL,
			balance BLOB NOT NULL,
			last_tx_timestamp INTEGER NOT NULL
		);
		DROP TABLE IF EXISTS temp.new_collectibles_ownership_cache_%[1]s;
		CREATE TABLE temp.new_collectibles_ownership_cache_%[1]s(
			contract_address VARCHAR NOT NULL,
			token_id BLOB NOT NULL,
			balance BLOB NOT NULL,
			last_tx_timestamp INTEGER NOT NULL
		);`, uuid))
	if err != nil {
		return err
	}

	insertTmpOldOwnership, err := db.Prepare(fmt.Sprintf(`
			INSERT INTO temp.old_collectibles_ownership_cache_%[1]s
			SELECT contract_address, token_id, balance, last_tx_timestamp FROM collectibles_ownership_cache
			WHERE chain_id = ? AND owner_address = ?`, uuid))
	if err != nil {
		return err
	}
	defer insertTmpOldOwnership.Close()

	_, err = insertTmpOldOwnership.Exec(chainID, ownerAddress)
	if err != nil {
		return err
	}

	insertTmpNewOwnership, err := db.Prepare(fmt.Sprintf(`
			INSERT INTO temp.new_collectibles_ownership_cache_%[1]s (contract_address, token_id, balance, last_tx_timestamp)
			VALUES (?, ?, ?, ?)`, uuid))
	if err != nil {
		return err
	}
	defer insertTmpNewOwnership.Close()

	for _, balance := range balances {
		// Ensure all balances belong to the same chainID
		if balance.ID.ContractID.ChainID != chainID {
			return fmt.Errorf("balance %s belongs to chainID %d, expected %d", balance.ID.HashKey(), balance.ID.ContractID.ChainID, chainID)
		}
		_, err = insertTmpNewOwnership.Exec(
			balance.ID.ContractID.Address,
			(*bigint.SQLBigIntBytes)(balance.ID.TokenID.Int),
			(*bigint.SQLBigIntBytes)(balance.Balance.Int),
			balance.TxTimestamp,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

func removeOldAddressOwnership(
	creator sqlite.StatementCreator,
	chainID w_common.ChainID,
	ownerAddress common.Address,
	uuid string,
) ([]thirdparty.CollectibleUniqueID, error) {
	// Find collectibles in the DB that are not in the temp table
	removedQuery, err := creator.Prepare(fmt.Sprintf(`
	SELECT %[2]d, tOld.contract_address, tOld.token_id
		FROM temp.old_collectibles_ownership_cache_%[1]s tOld
		LEFT JOIN temp.new_collectibles_ownership_cache_%[1]s tNew ON
			tOld.contract_address = tNew.contract_address AND tOld.token_id = tNew.token_id
		WHERE
			tNew.contract_address IS NULL
	`, uuid, chainID))
	if err != nil {
		return nil, err
	}
	defer removedQuery.Close()

	removedRows, err := removedQuery.Query()
	if err != nil {
		return nil, err
	}

	defer removedRows.Close()
	removedIDs, err := rowsToIDs(removedRows)
	if err != nil {
		return nil, err
	}

	removeOwnership, err := creator.Prepare("DELETE FROM collectibles_ownership_cache WHERE chain_id = ? AND owner_address = ? AND contract_address = ? AND token_id = ?")
	if err != nil {
		return nil, err
	}
	defer removeOwnership.Close()

	for _, id := range removedIDs {
		_, err = removeOwnership.Exec(
			chainID,
			ownerAddress,
			id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int),
		)
		if err != nil {
			return nil, err
		}
	}

	return removedIDs, nil
}

func updateChangedAddressOwnership(
	creator sqlite.StatementCreator,
	chainID w_common.ChainID,
	ownerAddress common.Address,
	uuid string,
) ([]thirdparty.CollectibleUniqueID, error) {
	// Find collectibles in the temp table that are in the DB and have a different balance or timestamp
	updatedQuery, err := creator.Prepare(fmt.Sprintf(`
		SELECT %[2]d, tNew.contract_address, tNew.token_id
		FROM temp.new_collectibles_ownership_cache_%[1]s tNew
		LEFT JOIN temp.old_collectibles_ownership_cache_%[1]s tOld ON
			tOld.contract_address = tNew.contract_address AND tOld.token_id = tNew.token_id
		WHERE
			tOld.contract_address IS NOT NULL AND (tOld.balance != tNew.balance OR tOld.last_tx_timestamp != tNew.last_tx_timestamp)
	`, uuid, chainID))
	if err != nil {
		return nil, err
	}
	defer updatedQuery.Close()

	updatedRows, err := updatedQuery.Query()
	if err != nil {
		return nil, err
	}
	defer updatedRows.Close()

	updatedIDs, err := rowsToIDs(updatedRows)
	if err != nil {
		return nil, err
	}

	updateOwnership, err := creator.Prepare(fmt.Sprintf(`
		UPDATE collectibles_ownership_cache
		SET (balance, last_tx_timestamp) = (SELECT tNew.balance, tNew.last_tx_timestamp
			FROM temp.new_collectibles_ownership_cache_%[1]s tNew
			WHERE tNew.contract_address = collectibles_ownership_cache.contract_address AND tNew.token_id = collectibles_ownership_cache.token_id)
		WHERE chain_id = ? AND owner_address = ? AND contract_address = ? AND token_id = ?
	`, uuid))
	if err != nil {
		return nil, err
	}
	defer updateOwnership.Close()

	for _, id := range updatedIDs {
		_, err = updateOwnership.Exec(
			chainID,
			ownerAddress,
			id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int))
		if err != nil {
			return nil, err
		}
	}

	return updatedIDs, nil
}

func insertNewAddressOwnership(
	creator sqlite.StatementCreator,
	chainID w_common.ChainID,
	ownerAddress common.Address,
	uuid string,
) ([]thirdparty.CollectibleUniqueID, error) {
	// Find collectibles in the temp table that are not in the DB
	insertedQuery, err := creator.Prepare(fmt.Sprintf(`
		SELECT %[2]d, tNew.contract_address, tNew.token_id
		FROM temp.new_collectibles_ownership_cache_%[1]s tNew
		LEFT JOIN temp.old_collectibles_ownership_cache_%[1]s tOld ON
			tOld.contract_address = tNew.contract_address AND tOld.token_id = tNew.token_id
		WHERE
			tOld.contract_address IS NULL
	`, uuid, chainID))
	if err != nil {
		return nil, err
	}
	defer insertedQuery.Close()

	insertedRows, err := insertedQuery.Query()
	if err != nil {
		return nil, err
	}
	defer insertedRows.Close()

	insertedIDs, err := rowsToIDs(insertedRows)
	if err != nil {
		return nil, err
	}

	insertOwnership, err := creator.Prepare(fmt.Sprintf(`
		INSERT INTO collectibles_ownership_cache
		SELECT
			%[2]d, tNew.contract_address, tNew.token_id, X'%[3]s', tNew.balance, NULL, tNew.last_tx_timestamp
		FROM temp.new_collectibles_ownership_cache_%[1]s tNew
		WHERE
			tNew.contract_address = ? AND tNew.token_id = ?
	`, uuid, chainID, ownerAddress.Hex()[2:]))
	if err != nil {
		return nil, err
	}
	defer insertOwnership.Close()

	for _, id := range insertedIDs {
		_, err = insertOwnership.Exec(
			id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int))
		if err != nil {
			return nil, err
		}
	}

	return insertedIDs, nil
}

func updateAddressOwnership(
	tx sqlite.StatementCreator,
	chainID w_common.ChainID,
	ownerAddress common.Address,
	uuid string,
) (removedIDs, updatedIDs, insertedIDs []thirdparty.CollectibleUniqueID, err error) {
	removedIDs, err = removeOldAddressOwnership(tx, chainID, ownerAddress, uuid)
	if err != nil {
		return
	}

	updatedIDs, err = updateChangedAddressOwnership(tx, chainID, ownerAddress, uuid)
	if err != nil {
		return
	}

	insertedIDs, err = insertNewAddressOwnership(tx, chainID, ownerAddress, uuid)
	if err != nil {
		return
	}

	return
}

func updateAddressOwnershipTimestamp(creator sqlite.StatementCreator, ownerAddress common.Address, chainID w_common.ChainID, timestamp int64) error {
	updateTimestamp, err := creator.Prepare(fmt.Sprintf(`INSERT OR REPLACE INTO collectibles_ownership_update_timestamps (%s)
																				VALUES (?, ?, ?)`, ownershipTimestampColumns))
	if err != nil {
		return err
	}
	defer updateTimestamp.Close()

	_, err = updateTimestamp.Exec(ownerAddress, chainID, timestamp)

	return err
}

// Returns the list of added/removed IDs when comparing the given list of IDs with the ones in the DB.
// Call before Update for the result to be useful.
func (o *OwnershipDB) GetIDsNotInDB(
	ownerAddress common.Address,
	newIDs []thirdparty.CollectibleUniqueID) ([]thirdparty.CollectibleUniqueID, error) {
	ret := make([]thirdparty.CollectibleUniqueID, 0, len(newIDs))

	exists, err := o.db.Prepare(`SELECT EXISTS (
			SELECT 1 FROM collectibles_ownership_cache
			WHERE chain_id=? AND contract_address=? AND token_id=? AND owner_address=?
		)`)
	if err != nil {
		return nil, err
	}
	defer exists.Close()

	for _, id := range newIDs {
		row := exists.QueryRow(
			id.ContractID.ChainID,
			id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int),
			ownerAddress,
		)
		var exists bool
		err = row.Scan(&exists)
		if err != nil {
			return nil, err
		}
		if !exists {
			ret = append(ret, id)
		}
	}

	return ret, nil
}

func (o *OwnershipDB) Update(chainID w_common.ChainID, ownerAddress common.Address, balances []thirdparty.CollectibleIDBalance, timestamp int64) (removedIDs, updatedIDs, insertedIDs []thirdparty.CollectibleUniqueID, err error) {
	// Ensure all steps are done atomically
	o.mu.Lock()
	defer o.mu.Unlock()

	uuid := fmt.Sprintf("%d_%s", chainID, ownerAddress.Hex())

	var tx *sql.Tx
	tx, err = o.db.Begin()
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			_ = tx.Rollback()
			return
		}
		logOwnershipChanges(chainID, ownerAddress, len(balances), removedIDs, insertedIDs)
	}()

	err = insertTmpOwnership(tx, chainID, ownerAddress, balances, uuid)
	if err != nil {
		return
	}

	// Compare tmp and current ownership tables and update the current one
	removedIDs, updatedIDs, insertedIDs, err = updateAddressOwnership(tx, chainID, ownerAddress, uuid)
	if err != nil {
		return
	}

	// Update timestamp
	err = updateAddressOwnershipTimestamp(tx, ownerAddress, chainID, timestamp)
	return
}

// Reports what a committed ownership write did to the cache. Called only after
// a successful commit, so the log never claims a change that was rolled back.
func logOwnershipChanges(chainID w_common.ChainID, ownerAddress common.Address, fetched int, removedIDs, insertedIDs []thirdparty.CollectibleUniqueID) {
	if len(removedIDs) > 0 {
		logutils.ZapLogger().Info("collectibles ownership removed by fetched set",
			zap.Uint64("chainID", uint64(chainID)),
			zap.String("owner", logutils.TruncateWithDot(ownerAddress.Hex())),
			zap.Int("fetchedBalances", fetched),
			zap.Int("removed", len(removedIDs)),
			zap.Int("inserted", len(insertedIDs)))
	}
	if len(removedIDs) > 0 || len(insertedIDs) > 0 {
		idStrings := func(ids []thirdparty.CollectibleUniqueID) []string {
			res := make([]string, 0, len(ids))
			for _, id := range ids {
				res = append(res, fmt.Sprintf("%d-%s-%s", id.ContractID.ChainID, id.ContractID.Address.Hex(), id.TokenID.String()))
			}
			return res
		}
		logutils.ZapLogger().Debug("collectibles ownership updated",
			zap.Uint64("chainID", uint64(chainID)),
			zap.String("owner", ownerAddress.Hex()),
			zap.Int("fetchedBalances", fetched),
			zap.Strings("removed", idStrings(removedIDs)),
			zap.Strings("inserted", idStrings(insertedIDs)))
	}
}

func (o *OwnershipDB) Upsert(chainID w_common.ChainID, ownerAddress common.Address, balances []thirdparty.CollectibleIDBalance) (updatedIDs, insertedIDs []thirdparty.CollectibleUniqueID, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	uuid := fmt.Sprintf("%d_%s", chainID, ownerAddress.Hex())

	var tx *sql.Tx
	tx, err = o.db.Begin()
	if err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = tx.Commit()
			return
		}
		_ = tx.Rollback()
	}()

	err = insertTmpOwnership(tx, chainID, ownerAddress, balances, uuid)
	if err != nil {
		return
	}

	updatedIDs, err = updateChangedAddressOwnership(tx, chainID, ownerAddress, uuid)
	if err != nil {
		return
	}
	insertedIDs, err = insertNewAddressOwnership(tx, chainID, ownerAddress, uuid)
	return
}

func (o *OwnershipDB) GetOwnedCollectibles(chainIDs []w_common.ChainID, ownerAddresses []common.Address, offset int, limit int) ([]thirdparty.CollectibleUniqueID, error) {
	query, args, err := sqlx.In(fmt.Sprintf(`SELECT DISTINCT %s
		FROM collectibles_ownership_cache
		WHERE chain_id IN (?) AND owner_address IN (?)
		LIMIT ? OFFSET ?`, selectOwnershipColumns), chainIDs, ownerAddresses, limit, offset)
	if err != nil {
		return nil, err
	}

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return rowsToIDs(rows)
}

// OwnedContracts returns the contracts of the collectibles owner holds on chainID.
func (o *OwnershipDB) OwnedContracts(chainID w_common.ChainID, owner common.Address) ([]common.Address, error) {
	rows, err := o.db.Query(`SELECT DISTINCT contract_address FROM collectibles_ownership_cache WHERE chain_id = ? AND owner_address = ?`, chainID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var contracts []common.Address
	for rows.Next() {
		var contract common.Address
		if err := rows.Scan(&contract); err != nil {
			return nil, err
		}
		contracts = append(contracts, contract)
	}
	return contracts, rows.Err()
}

func (o *OwnershipDB) FetchCachedCollectibleOwnersByContractAddress(chainID w_common.ChainID, contractAddress common.Address) (*thirdparty.CollectibleContractOwnership, error) {
	query, args, err := sqlx.In(fmt.Sprintf(`SELECT %s
		FROM collectibles_ownership_cache
		WHERE chain_id = ? AND contract_address = ?`, collectiblesOwnershipColumns), chainID, contractAddress)
	if err != nil {
		return nil, err
	}

	var ret thirdparty.CollectibleContractOwnership

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tokenID := &bigint.BigInt{Int: big.NewInt(0)}
	var ownerAddress common.Address
	balance := &bigint.BigInt{Int: big.NewInt(0)}
	var tokenBalances []thirdparty.TokenBalance

	for rows.Next() {
		err = rows.Scan(
			(*bigint.SQLBigIntBytes)(tokenID.Int),
			&ownerAddress,
			(*bigint.SQLBigIntBytes)(balance.Int),
		)
		if err != nil {
			return nil, err
		}

		tokenBalance := thirdparty.TokenBalance{
			TokenID: tokenID,
			Balance: balance,
		}
		tokenBalances = append(tokenBalances, tokenBalance)

		collectibleOwner := thirdparty.CollectibleOwner{
			OwnerAddress:  ownerAddress,
			TokenBalances: tokenBalances,
		}

		ret.ContractAddress = contractAddress
		ret.Owners = append(ret.Owners, collectibleOwner)
	}

	return &ret, nil
}

func (o *OwnershipDB) GetOwnedCollectible(chainID w_common.ChainID, ownerAddresses common.Address, contractAddress common.Address, tokenID *big.Int) (*thirdparty.CollectibleUniqueID, error) {
	query := fmt.Sprintf(`SELECT %s
		FROM collectibles_ownership_cache
		WHERE chain_id = ? AND owner_address = ? AND contract_address = ? AND token_id = ?`, selectOwnershipColumns)

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(chainID, ownerAddresses, contractAddress, (*bigint.SQLBigIntBytes)(tokenID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids, err := rowsToIDs(rows)
	if err != nil {
		return nil, err
	}

	if len(ids) == 0 {
		return nil, nil
	}

	return &ids[0], nil
}

func (o *OwnershipDB) GetOwnershipUpdateTimestamp(owner common.Address, chainID w_common.ChainID) (int64, error) {
	query := fmt.Sprintf(`SELECT %s
		FROM collectibles_ownership_update_timestamps
		WHERE owner_address = ? AND chain_id = ?`, selectOwnershipTimestampColumns)

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return InvalidTimestamp, err
	}
	defer stmt.Close()

	row := stmt.QueryRow(owner, chainID)

	var timestamp int64

	err = row.Scan(&timestamp)

	if err == sql.ErrNoRows {
		return InvalidTimestamp, nil
	} else if err != nil {
		return InvalidTimestamp, err
	}

	return timestamp, nil
}

func (o *OwnershipDB) GetLatestOwnershipUpdateTimestamp(chainID w_common.ChainID) (int64, error) {
	query := `SELECT MAX(timestamp)
		FROM collectibles_ownership_update_timestamps
		WHERE chain_id = ?`

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return InvalidTimestamp, err
	}
	defer stmt.Close()

	row := stmt.QueryRow(chainID)

	var timestamp sql.NullInt64

	err = row.Scan(&timestamp)

	if err != nil {
		return InvalidTimestamp, err
	}
	if timestamp.Valid {
		return timestamp.Int64, nil
	}

	return InvalidTimestamp, nil
}

func (o *OwnershipDB) GetOwnership(id thirdparty.CollectibleUniqueID) ([]thirdparty.AccountBalance, error) {
	query := `SELECT c.owner_address, c.balance, c.last_tx_timestamp
		FROM collectibles_ownership_cache c
		WHERE
			c.chain_id = ? AND c.contract_address = ? AND c.token_id = ?`

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(id.ContractID.ChainID, id.ContractID.Address, (*bigint.SQLBigIntBytes)(id.TokenID.Int))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ret []thirdparty.AccountBalance
	for rows.Next() {
		accountBalance := thirdparty.AccountBalance{
			Balance: &bigint.BigInt{Int: big.NewInt(0)},
		}
		err = rows.Scan(
			&accountBalance.Address,
			(*bigint.SQLBigIntBytes)(accountBalance.Balance.Int),
			&accountBalance.TxTimestamp,
		)
		if err != nil {
			return nil, err
		}

		ret = append(ret, accountBalance)
	}

	return ret, nil
}

func (o *OwnershipDB) SetTransferID(ownerAddress common.Address, id thirdparty.CollectibleUniqueID, transferID common.Hash) (bool, error) {
	query := `UPDATE collectibles_ownership_cache
		SET transfer_id = ?
		WHERE chain_id = ? AND contract_address = ? AND token_id = ? AND owner_address = ?`

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return false, err
	}
	defer stmt.Close()

	res, err := stmt.Exec(transferID, id.ContractID.ChainID, id.ContractID.Address, (*bigint.SQLBigIntBytes)(id.TokenID.Int), ownerAddress)
	if err != nil {
		return false, err
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	if rowsAffected > 0 {
		return true, nil
	}

	return false, nil
}

func (o *OwnershipDB) GetTransferID(ownerAddress common.Address, id thirdparty.CollectibleUniqueID) (*common.Hash, error) {
	query := `SELECT transfer_id
		FROM collectibles_ownership_cache
		WHERE chain_id = ? AND contract_address = ? AND token_id = ? AND owner_address = ?
		LIMIT 1`

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	row := stmt.QueryRow(id.ContractID.ChainID, id.ContractID.Address, (*bigint.SQLBigIntBytes)(id.TokenID.Int), ownerAddress)

	var dbTransferID []byte

	err = row.Scan(&dbTransferID)

	if err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	if len(dbTransferID) > 0 {
		transferID := common.BytesToHash(dbTransferID)
		return &transferID, nil
	}

	return nil, nil
}

func (o *OwnershipDB) GetCollectiblesWithNoTransferID(account common.Address, chainID w_common.ChainID) ([]thirdparty.CollectibleUniqueID, error) {
	query := `SELECT contract_address, token_id
		FROM collectibles_ownership_cache
		WHERE chain_id = ? AND owner_address = ? AND transfer_id IS NULL`

	stmt, err := o.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	rows, err := stmt.Query(chainID, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ret []thirdparty.CollectibleUniqueID
	for rows.Next() {
		id := thirdparty.CollectibleUniqueID{
			ContractID: thirdparty.ContractID{
				ChainID: chainID,
			},
			TokenID: &bigint.BigInt{Int: big.NewInt(0)},
		}
		err = rows.Scan(
			&id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int),
		)
		if err != nil {
			return nil, err
		}

		ret = append(ret, id)
	}

	return ret, nil
}

func rowsToIDs(rows *sql.Rows) ([]thirdparty.CollectibleUniqueID, error) {
	var ids []thirdparty.CollectibleUniqueID
	for rows.Next() {
		id := thirdparty.CollectibleUniqueID{
			TokenID: &bigint.BigInt{Int: big.NewInt(0)},
		}
		err := rows.Scan(
			&id.ContractID.ChainID,
			&id.ContractID.Address,
			(*bigint.SQLBigIntBytes)(id.TokenID.Int),
		)
		if err != nil {
			return nil, err
		}

		ids = append(ids, id)
	}

	return ids, rows.Err()
}
