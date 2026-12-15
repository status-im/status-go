-- Names were once stored as verified without an on-chain lookup, e.g. when
-- synced from a paired device. Look every verified name up again.
UPDATE ens_verification_records SET verified = 0, verification_retries = 0, next_retry = 0 WHERE verified = 1;
