# Tips to desk pet authors (fork-only)

A signed-in user can give part of the balance they **paid for** to the author
of a public desk pet ("打赏"). Off by default; while off nothing is debited and
no tip is written. Two new tables: `matcha_public_ids`, `matcha_wallet_tips`.

This site moves the balance. The desk-pets service decides which pets are
public and signs a voucher for one tip; only its public key is configured here.

What a tip can never do: leave the site as money, go to an account without a
public pet, or carry free quota (check-in, rebates, redemption codes, trial
pack bonus, administrator changes, received tips).

## Switching on

Tipping is on only when **all** of this is right. Anything missing or
unreadable is the same as off (`wallet_tip_disabled`).

| what | where | value |
|---|---|---|
| `matcha_wallet_tip.enabled` | `PUT /api/option/` | exactly `true` (default `false`) |
| `matcha_wallet_tip.min_cents`, `.max_cents` | option | one tip, US cents of quota: `10`, `500` (hard limits 1–5000) |
| `matcha_wallet_tip.daily_usd` | option | sent per account per day: `10` (1–100) |
| `matcha_wallet_tip.monthly_usd` | option | sent per account in any 30 days: `50` (1–3000) |
| `matcha_wallet_tip.payee_daily_usd` | option | received per account per day: `50` (1–100) |
| `matcha_wallet_tip.paid_hold_hours` | option | a top-up counts this long after it was paid: `72` (0–720) |
| `MATCHA_PETS_VOUCHER_PUBLIC_KEYS` | environment | voucher key(s) of desk-pets, `kid:base64url`, comma-separated, at most 2 |
| `matcha_concurrency.max_in_flight_per_user` | option | not `0`: requests in progress must be counted |
| `REDIS_CONN_STRING`, `BATCH_UPDATE_ENABLED` | environment | **not** set (see `wallet-transfer.md`, "Why not with Redis") |
| `QuotaPerUnit` | option | a whole number divisible by 100 |

Options are whole numbers without sign, space or point. Days change at 00:00
UTC+8. In addition one account can tip the same author 3 times a day (fixed).

The site must run as **one instance**: requests in progress are counted in
memory. After changing `max_in_flight_per_user` from `0`, wait until requests
that started before are over (or restart) before switching tipping on.

`MATCHA_PETS_STATUS_PUBLIC_KEYS` (same format, another key pair) belongs to the
account-state query below and does not affect tipping.

## Money rules

An account can tip

```
min(balance, paid − used − subscriptions bought with balance − transferred out − tipped)
```

- *paid*: `walletTransferPaidQuotaTx`, as in `wallet-transfer.md`, only orders
  paid at least `paid_hold_hours` ago;
- *used*: `users.used_quota`, at least 0;
- *tipped*: minus what reversals gave back.

Usage counts against paid quota first. Who paid $10, got $5 free and used $8
can tip $2.

One transaction (SQLite: `BEGIN IMMEDIATE`; MySQL, PostgreSQL: both user rows
locked, lower id first, but an invited account before its inviter, as in the
settlement of a top-up): look for the key again, check both accounts, sums and
limits, `UPDATE … SET quota = quota - q WHERE quota >= q`, `UPDATE … SET quota =
quota + q WHERE quota <= max - q`, insert the row. Any failure rolls all of it
back. Unique indexes on (payer, idempotency key) and on the voucher's `jti` back
this up.

While a tip runs, the payer's new model requests get the usual 429
`too_many_concurrent_requests`, and a tip is refused while one is in progress:
a request may start on a balance above the trust threshold without reserving.

### Transfer-out

`wallet-transfer.md` rule 3 becomes: paid total − transferred − **tip
deduction**. The deduction is

- 0 for an account without tips (unchanged result);
- what it tipped, for an account that only sent tips;
- what it tipped **plus everything it used** or spent on subscriptions, once it
  received a tip (one that was reversed in full does not count). Otherwise a received tip could leave as paid quota that
  is long spent.

## User endpoints

Sign-in session only; personal access tokens are refused. Every answer is HTTP
200 with `{"success", "message", "code", "data"}`, except: 403 with
`SECURITY_PROOF_*` when the confirmation is missing or does not fit, 429 above
10 tips or 60 reads per minute and account, 401 without a session.

### `GET /api/user/self/wallet/tips/allowance`

Off: `{"success": true, "code": "wallet_tip_disabled", "data": {"enabled": false}}`.

On: `data` has `enabled`, `frozen`, `quota_per_unit`, `balance`, `available`
(the formula above), `min_quota`, `max_quota`, `today_remaining`,
`month_remaining`, `max_now` (largest amount possible now, 0 if none),
`same_author_per_day`, `paid_hold_hours`, `requests_in_progress`.

### `POST /api/user/self/wallet/tips`

1. Get a voucher from desk-pets.
2. Make an idempotency key (16–64 of `A-Z a-z 0-9 _ -`) and **store it before
   sending**.
3. `GET /api/verify/methods?scope=wallet.tip`, then `POST /api/verify` with
   `"scope": "wallet.tip"` and exactly this context, the same values as in the
   request and the voucher:
   `{"payee": "au_…", "quota": 1500000, "pet_id": "pet_…", "idempotency_key": "…"}`.
   Method: the second factor if the account has one, else the password, else a
   linked sign-in provider.
4. Send within a minute:

```
X-Security-Proof: <proof_token>
{"voucher": "…", "quota": 1500000, "idempotency_key": "…"}
```

```json
{"success": true, "message": "", "data": {
  "tip_id": "tip_…", "quota": 1500000, "quota_per_unit": 500000, "status": "success", "reversed_quota": 0,
  "pet_id": "pet_…", "pet_version": 2, "pet_name": "…", "author_name": "…",
  "balance_after": 3500000, "created_at": 1797930123, "replayed": false}}
```

**After a timeout or any unclear answer** send the same request again, or ask
`by-key`: both wait for a request of the account that is still running, then
return its tip (`replayed: true`) without a new confirmation, also when the
voucher has expired. Neither can see a request that is still on its way to the
site, so after `wallet_tip_not_found` try again **with the same key**: that never
makes a second tip, a new key does. A confirmation is spent when it is checked; after a later refusal the
user confirms again, with the same key.

| code | meaning |
|---|---|
| `wallet_tip_disabled` | off |
| `wallet_tip_invalid_request` | bad JSON, amount, key, cursor, … |
| `wallet_tip_voucher_invalid` | wrong signature, contents or payer, or expired |
| `wallet_tip_voucher_used` | the voucher already made a tip |
| `wallet_tip_self` | own pet |
| `wallet_tip_amount_out_of_range` | `data.min_quota`, `data.max_quota` |
| `wallet_tip_insufficient_balance`, `wallet_tip_exceeds_paid` | `data.available`, `data.today_remaining`, `data.month_remaining` |
| `wallet_tip_daily_limit`, `wallet_tip_monthly_limit` | the same `data`; `{"limit": "same_author"}` for the 3 per author and day |
| `wallet_tip_payee_limit` | the author reached the daily amount |
| `wallet_tip_payee_unavailable` | author disabled, deleted, frozen, or balance at the site's maximum |
| `wallet_tip_frozen` | the payer is frozen |
| `wallet_tip_requests_in_progress` | wait for the model request; the confirmation is not spent |
| `wallet_tip_idempotency_conflict` | the key belongs to another tip |
| `wallet_tip_failed` | anything else; ask `by-key` |

### `GET /api/user/self/wallet/tips/by-key/:key`

The caller's tip in the same shape, or `wallet_tip_not_found`. Works while off,
when the POST above only answers `wallet_tip_disabled`.

### `GET /api/user/self/wallet/tips?direction=sent|received&limit=20&cursor=…`

`data.items`, newest first, and `data.next_cursor` (null on the last page).
Received tips hold amount, time, pet and status, **nothing about the payer**;
sent tips add the author's pen name. Works while off.

Each side also gets a line in its usage log (type "manage", request id = tip
id); the author's line does not mention the payer.

## Administrator endpoints

Administrator session, or an administrator's access token with the scope given.
Both accounts must rank below the operator; root may act on everyone. Every
attempt is in the audit log.

- `POST /api/matcha/wallet-tips/admin/:tip_id/reverse` `{"reason": "1–200 characters"}` (`user:write`):
  takes `min(author's balance, tip)` back and gives exactly that to the payer.
  Never creates quota, never makes a balance negative. Once per tip; refused with
  `wallet_tip_nothing_to_reverse` when the author has nothing. Works while switched off
  (not with Redis or batch updates) and for deleted authors. A reversed tip still
  counts toward the limits.
- `POST /api/matcha/wallet-tips/admin/freeze` `{"user_id": 7, "send": true, "receive": true}` (`user:write`):
  `true` freezes, `false` allows, a missing side stays. It stops tips and nothing
  else: a frozen account can still transfer out and use models.
- `GET /api/matcha/wallet-tips/admin/summary` (`billing:read`): totals, the ten
  authors with most payers in 30 days, and the reconciliation.

### Reconciliation

Read `summary` every hour; `summary.ok` is true when all three are 0:

| field | meaning | when it is not 0 |
|---|---|---|
| `log_difference` | 2 × tips − their log lines, since yesterday, without the last minute | balances and rows are right, a log line is missing: look for "failed to record log" around that time. Deleting old logs also does this |
| `self_tips` | payer = author | must not happen: switch off, look at the rows |
| `over_limit` | accounts over a daily or 30-day amount, pairs over 3 a day | expected for up to 30 days after a limit was lowered; otherwise switch off, look at the rows |

By hand (balances before a tip are in its row):

```sql
SELECT tip_id, payer_id, payee_id, quota, status, reversed_quota, payer_balance_before, payee_balance_before, created_at
FROM matcha_wallet_tips ORDER BY id DESC LIMIT 20;
```

## When a top-up is refunded

The site has no refund function; refunds are made by hand. Order matters:

1. **disable the account.** Freezing its sending is not enough: it could still
   transfer the money out (`wallet-transfer.md`) or spend it. A model request
   already in progress goes on and is charged, so look at the balance again a
   few minutes later;
2. change the order's status in `top_ups` from `success` to `refunded`, so the
   paid total falls (by the whole order);
3. subtract the credited quota with the normal administrator adjustment. It
   takes the whole amount, also from a balance that does not cover it: the
   balance is then below 0;
4. if it is: list the tips the account sent after that payment and reverse them
   one by one, newest first, until the balance is back at 0 or none is left.
   **Do not subtract again**, step 3 took everything already;
5. enable the account when done; its user signs in again.

Reversal and adjustment work on disabled accounts. What was transferred out
(`matcha_wallet_transfers`) cannot be taken back here. If the account has pets in
the gallery, desk-pets hides them once it learns that the author is disabled;
they stay hidden after step 5 until somebody decides there.

Stolen account: disable it **first**, for the same reason, and the accounts it
tipped, which could spend what they got; then reverse. What could not be taken
back is the operator's decision (administrator adjustment).

### When paid quota is taken away without a refund

The administrator adjustment changes the balance only; the order still counts
as paid. Free quota the account has, or gets later, could then be tipped in place
of what was taken, up to that amount. So together with the adjustment either
change the order's status as in step 2, or, if the order has to stay, freeze the
account's sending. The freeze does not cover transfer-out, which counts the same
orders.

## Account-state query and public numbers

`matcha_public_ids` gives each account that asks for a `matcha-desk-pets` ticket
a random public number `au_…`; tickets, vouchers and desk-pets use only that.
**Never delete rows of this table:** the number is the link to the published
pets.

`POST /api/matcha/desk-pets/account-states` `{"ids": ["au_…"]}` (1–200), signed
by desk-pets, answers `active`, `disabled`, `deleted` or `unknown` per number
and nothing else. Headers `X-Pets-Kid`, `X-Pets-Timestamp`, `X-Pets-Signature`:
Ed25519 over `"matcha-pets-account-states/1\n" + timestamp + "\n" + hex(sha256(body))`,
at most 120 s old. 404 until `MATCHA_PETS_STATUS_PUBLIC_KEYS` is set.

## Rollout

1. Look at `SELECT sql FROM sqlite_master WHERE name = 'users'`: it must say
   `AUTOINCREMENT`. Without it the id of a deleted account can come back and
   bring its public number to somebody else.
2. Back up the database. Deploy with tipping off; the tables are created at
   start. Check `summary`: 0 tips, `ok: true`; `allowance`: `enabled: false`;
   one transfer-out allowance unchanged.
3. Set `MATCHA_PETS_VOUCHER_PUBLIC_KEYS` and restart. A malformed value is
   reported once in the start log and counts as not set.
4. Set the options, `enabled` last. Start with `daily_usd` = `2`.
5. Make one real tip between two own accounts, look at both logs, the row and
   `summary`, then reverse it.
6. Let the hourly check read `summary.ok`.

Stop: `matcha_wallet_tip.enabled` = `false`. Works at once; lists, `by-key`,
reversal and `summary` go on.

A pet that is hidden or taken down gets no new vouchers, but one signed before
can still be used until about 630 seconds after it was signed (ten minutes and
30 seconds of clock tolerance). To stop tips to its author at once, freeze the
author's receiving.

Roll back the image, in this order:

1. `matcha_wallet_tip.enabled` = `false`.
2. If any tip was ever made: `matcha_wallet_transfer.enabled` = `false`, and leave
   it off while the older image runs. An older image ignores the transfer-out
   deduction above: quota that was tipped away still counts as transferable
   there, and free quota or received tips could leave the site in its place.
3. If the older image lacks the commit "desk tickets carry the audience the
   client asks for" (when in doubt, do it): set `SYNC_TICKET_LEGACY_AUD=on` in
   the `.env` of desk-sync (the sync service of Matcha Desk) and recreate its
   container (`docker compose up -d`).
   `docker exec desk-sync /tearoom-sync ctl status` must then say
   `matcha-desk-remote tickets  accepted (SYNC_TICKET_LEGACY_AUD=on)`.
   Such an image signs every desk ticket for `matcha-desk-remote`. With `auto`,
   the default, desk-sync refuses those for good once it has taken the first
   ticket for `matcha-desk-sync`, which the current image issues: nobody could
   open a sync session any more. `on` takes both kinds, so it can be set early.
4. Deploy the older image. It ignores both tables; do not drop them: they are the
   record, and a newer image needs them.

Forward again: deploy the newer image, set `SYNC_TICKET_LEGACY_AUD` back to
`auto`, then the options.

## Tests

`model/matcha_wallet_tip*_test.go`, `model/matcha_public_id_test.go`,
`router/matcha_wallet_tip_test.go` (whole way: session, confirmation, voucher,
tip), `middleware/matcha_concurrency_limit_test.go`,
`setting/operation_setting/matcha_wallet_tip_setting_test.go`. On throwaway
servers as well:

```sh
MATCHA_TEST_POSTGRES_DSN='…' MATCHA_TEST_MYSQL_DSN='…' go test ./model -run 'WalletTip|WalletTransfer|MatchaPublic|MatchaAccount'
```

`MATCHA_TEST_VECTORS_DIR` points `controller` tests at sample files of the
desk-pets side (`pets/vouchers.json`, `pets/status-requests.json`).
`TestWalletTipWholeWay` fails when an upstream merge loses the `wallet.tip`
scope in `service/security_verification.go`.
