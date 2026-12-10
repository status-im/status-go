-- 1792681635_fix_twemoji_html_in_account_emoji replaced the Twemoji <img> markup stored as wallet account emoji with
-- the emoji from its alt attribute, but devices still running an older desktop kept sending the markup in sync messages
-- and backups, so it came back after that migration had run. Saving an account now normalizes the emoji; repeat the
-- cleanup once for the values received in the meantime, with the same rule as accounts.normalizeAccountEmoji:
-- an emoji is never left as markup. The alt attribute is kept when it looks like an emoji (at most 16 code points,
-- a non-ASCII character, no ASCII letters or markup characters), otherwise the default 👛 is used.
-- https://github.com/status-im/status-go/issues/8188
UPDATE keypairs_accounts
SET emoji = CASE
        WHEN markup.alt <> ''
         AND length(markup.alt) <= 16
         AND length(CAST(markup.alt AS BLOB)) > length(markup.alt)
         AND markup.alt NOT GLOB '*[a-zA-Z<>&]*'
        THEN markup.alt
        ELSE '👛'
    END
FROM (
    SELECT
        address,
        CASE
            WHEN instr(emoji, 'alt="') > 0
             AND instr(substr(emoji, instr(emoji, 'alt="') + 5), '"') > 0
            THEN substr(
                emoji,
                instr(emoji, 'alt="') + 5,
                instr(substr(emoji, instr(emoji, 'alt="') + 5), '"') - 1
            )
            ELSE ''
        END AS alt
    FROM keypairs_accounts
    WHERE emoji LIKE '%<img%'
) AS markup
WHERE keypairs_accounts.address = markup.address;
