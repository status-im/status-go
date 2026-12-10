-- 1792681635_fix_twemoji_html_in_account_emoji replaced the Twemoji <img> markup stored as wallet account emoji with
-- the emoji from its alt attribute, but devices still running an older desktop kept sending the markup in sync messages
-- and backups, so it came back after that migration had run. Saving an account now normalizes the emoji; repeat the
-- cleanup once for the values received in the meantime.
-- https://github.com/status-im/status-go/issues/8188
UPDATE keypairs_accounts
SET emoji = substr(
        emoji,
        instr(emoji, 'alt="') + 5,
        instr(substr(emoji, instr(emoji, 'alt="') + 5), '"') - 1
    )
WHERE emoji LIKE '%<img%'
  AND emoji LIKE '%/twemoji/%'
  AND instr(emoji, 'alt="') > 0
  AND instr(substr(emoji, instr(emoji, 'alt="') + 5), '"') > 1;
