# Wallet transfer-out (fork-only)

Lets a signed-in user move part of the wallet balance they **paid for** to an
allow-listed partner service. Today the only destination is `matcha-camera`
(Matcha Camera points). Off by default; while off the site behaves exactly as
before (the two new endpoints answer `wallet_transfer_disabled` without reading
the request, and nothing is written; the only other difference is one new,
empty table `matcha_wallet_transfers`).

**Not available with Redis or batch updates.** When the site runs with
`REDIS_CONN_STRING` (Redis) or `BATCH_UPDATE_ENABLED`, the feature is off
whatever the options say: both endpoints answer `wallet_transfer_disabled`, and
nothing is written, debited or cached (see "Why not with Redis" below).

**Not available while requests are not counted.** With
`matcha_concurrency.max_in_flight_per_user` at `0` nobody can tell whether the
account has a model request in progress, so `POST …/transfer-out` answers
`wallet_transfer_disabled`, as tipping does (`wallet-tip.md`). The query endpoint
goes on.

The site only debits quota and signs a receipt. What a transfer is worth at the
destination (the exchange rate) is decided by the destination, not here.

## Endpoints

Both need a real sign-in session (web cookie or the login JWT as
`Authorization: Bearer`). Personal access tokens are refused whatever their
scopes. Both answer HTTP 200 with `{"success", "message", "code", "data"}`.

### `POST /api/user/self/wallet/transfer-out`

```json
{"quota": 2500000, "destination": "matcha-camera", "idempotency_key": "cam-6f1c0d2e9a7b4c55"}
```

- `quota`: positive JSON integer, in quota units (`quota_per_unit` quota = 1 USD;
  500000 on a default install). Strings and fractions are refused.
- `idempotency_key`: 16–64 characters of `A-Z a-z 0-9 _ -`, chosen by the caller,
  unique per user. Sending the same key again returns the first transfer
  (`replayed: true`) and debits nothing, also while a model request is in
  progress; the same key with a different amount or destination is refused.
  **After a timeout, always try again with the same key**, also when the query
  endpoint answers that there is no such transfer: the first call may still be
  running and only be recorded a moment later, and a new key would debit twice.

Success:

```json
{"success": true, "message": "", "data": {
  "transfer_id": "wt_…", "idempotency_key": "…", "destination": "matcha-camera",
  "quota": 2500000, "quota_per_unit": 500000, "created_at": 1764900000,
  "replayed": false,
  "receipt": "{\"v\":1,\"kid\":\"…\",\"transfer_id\":\"wt_…\",\"user_id\":42,\"destination\":\"matcha-camera\",\"idempotency_key\":\"…\",\"quota\":2500000,\"quota_per_unit\":500000,\"created_at\":1764900000}",
  "signature": "<base64 Ed25519 signature>"}}
```

Refusals (`success: false`, `code`):

| code | meaning |
|---|---|
| `wallet_transfer_disabled` | switched off, options invalid, no signing key configured, or the site runs with Redis (`REDIS_CONN_STRING`) or `BATCH_UPDATE_ENABLED` (transfers are never allowed there, see "Why not with Redis"), or requests in progress are not counted |
| `wallet_transfer_invalid_request` | bad JSON, unknown field, bad amount or key |
| `wallet_transfer_destination_not_allowed` | destination not on the allow list |
| `wallet_transfer_requests_in_progress` | the account has a model request in progress; send the same request again when it is over |
| `wallet_transfer_insufficient_balance` | balance too low (`data.available_quota`) |
| `wallet_transfer_exceeds_paid` | more than the paid-for allowance (`data.available_quota`) |
| `wallet_transfer_daily_limit` | per-account daily limit reached (`data.available_quota`) |
| `wallet_transfer_idempotency_conflict` | key already used for a different transfer |
| `wallet_transfer_failed` | anything else (nothing was debited unless a later query finds the key) |

### `GET /api/user/self/wallet/transfers/:idempotency_key`

Returns the caller's transfer made with that key, in the same shape as a
success above (`replayed: true`), or `wallet_transfer_not_found`. Callers that
timed out use it to learn whether the transfer happened. Transfers stay readable
after the feature is switched off, as long as the signing key is configured and
the site does not run with Redis (with Redis this endpoint answers
`wallet_transfer_disabled` too).

## Money rules

A transfer is refused while a model request of the account is in progress, and
while a transfer runs the account's new model requests get the usual 429
`too_many_concurrent_requests`: a request may start on a balance above the trust
threshold without reserving, and would then be charged to a balance that has
left. Tips do the same.

Then, all in one database transaction, after locking the user row (`SELECT … FOR
UPDATE` on MySQL/PostgreSQL; SQLite runs write transactions one at a time):

1. the key is not used yet (otherwise: replay);
2. balance ≥ amount;
3. amount ≤ **paid total − already transferred − tip deduction** (0 for an
   account without tips, see `wallet-tip.md`);
4. amount ≤ daily limit − transferred today (UTC+8 day);
5. `UPDATE users SET quota = quota - amount WHERE id = ? AND quota >= amount`
   (the predicate alone keeps the balance from going negative);
6. insert the transfer row (`UNIQUE(user_id, idempotency_key)`, `UNIQUE(transfer_id)`).

A wallet log line ("Transferred $x to Matcha Camera (transfer wt_…)", type
"manage") is written after commit.

**Paid total** = what the user's successful `top_ups` rows were actually paid
for, order by order:

| provider | counts as |
|---|---|
| `epay` | `min(amount × quota_per_unit, money ÷ Price × quota_per_unit)` – the same paid-money basis as the invitation rebate (`epayPaidQuota` in `model/topup.go`), so a discounted order counts at what was paid: at ¥7 per $1, paying ¥63 for $10 counts as $9 |
| none (legacy rows) | as `epay`, and **nothing** when `amount` is above 10,000 (an early Creem row stores quota in `amount`) |
| `stripe` | `min(money × quota_per_unit, checkout_money ÷ StripeUnitPrice × quota_per_unit)` – a preset discount lowers the charge, not the credit; without `checkout_money` (older rows) the first value |
| `creem` | `amount` (already quota) |
| `waffo`, `waffo_pancake` | `amount × quota_per_unit` |
| `balance` | nothing |

When a row has `credit_quota` (the exact credit agreed at checkout), that value
takes the place of the credited quota above: `amount × quota_per_unit`,
`money × quota_per_unit` for Stripe, `amount` for Creem. `amount` is 0 in a row
bought for no whole number of USD.

`Price` is the current top-up price option (yuan per USD). When it is 0 or the
row has no `money`, the paid value cannot be computed and the order counts as
nothing. Changing `Price` later changes how existing Epay orders count (a lower
price never counts more than the credited amount).

Not counted: redemption codes, check-in, invitation rewards and rebates,
administrator quota changes, the trial pack's bonus (its top-up row records
only the paid part, which is then counted like any Epay order), subscriptions
(their rows have amount 0) and unpaid/failed orders. Known edge: the rule does
not track which quota was spent first, so a user who spent their paid quota and
later received free quota can still transfer up to their paid total.

## Why not with Redis

With `REDIS_CONN_STRING` set, relay requests authorize against the cached
balance and write their spending to the database unconditionally. A transfer
debits the database, but a request that read the balance before the transfer
committed can write that old balance into the cache afterwards (the cache
script only refuses to overwrite a balance that is already there, and the key
expires every `SYNC_FREQUENCY` seconds). The cache then still shows the
transferred quota and relay requests can spend it a second time, leaving a
negative database balance (security review and recheck, 2026-12-05: reproduced
with plain concurrent requests, no hooks, on SQLite + miniredis and on
PostgreSQL + Redis). Keeping the cache right would mean changing the shared
upstream cache code, so the feature refuses to run with Redis instead, the same
way it refuses batch-update mode. The site this was written for runs without
Redis.

## Before switching on

1. Make sure neither `REDIS_CONN_STRING` nor `BATCH_UPDATE_ENABLED` is set in
   the container environment; with either the feature stays off
   (`wallet_transfer_disabled`). Turning Redis on later switches the feature
   off, query endpoint included (transfers already made stay in the table for
   reconciliation).
2. Make sure `matcha_concurrency.max_in_flight_per_user` is not `0` and the site
   runs as one instance (requests in progress are counted in memory). After
   changing it from `0`, wait until requests that started before are over, or
   restart, before switching transfers on.
   Asynchronous jobs (video, music) are not counted: what such a job costs more
   than was taken for it at the start is debited when it ends, and can take a
   balance that was transferred out meanwhile below zero.
   **If transfers are on already when this version is deployed, look at the
   option first**: with `0` (or less) they stop working the moment it starts.
3. Make sure the running image contains the commit that refuses Redis (fork
   commit "wallet transfer is off with Redis"); an image with only the earlier
   cache handling must not be switched on with Redis.
4. Look for success rows without a provider and check their amounts are
   plain USD figures (single to low hundreds):

   ```sql
   SELECT payment_provider, count(*), sum(amount), max(amount), sum(money)
   FROM top_ups WHERE status = 'success' GROUP BY payment_provider;
   SELECT id, user_id, amount, money, payment_method, create_time
   FROM top_ups WHERE status = 'success' AND (payment_provider = '' OR payment_provider IS NULL)
   ORDER BY amount DESC LIMIT 20;
   ```

   Rows above 10,000 count as nothing; rows below are capped at what was paid
   at the current `Price`.
5. Check the `Price` option is the real list price (yuan per USD).

## Options (`PUT /api/option/`)

| key | default | meaning |
|---|---|---|
| `matcha_wallet_transfer.enabled` | `false` | master switch |
| `matcha_wallet_transfer.daily_limit` | `50` | whole USD per account per UTC+8 day (1–1000; anything else counts as off) |
| `matcha_wallet_transfer.destinations` | `matcha-camera` | comma-separated allow list; only `matcha-camera` is recognised |

## Signing key

Receipts are signed with Ed25519 over `"matcha-wallet-transfer-v1\n" + receipt`.
The private key never goes into the database, the options or the repository.

Generate (on the server that runs the site, into a directory only it can read):

```sh
umask 077
openssl genpkey -algorithm ed25519 -out wallet-transfer-signing.pem
openssl pkey -in wallet-transfer-signing.pem -pubout -out wallet-transfer-signing.pub.pem   # give this to the destination
```

Configure one of:

- `MATCHA_WALLET_TRANSFER_SIGNING_KEY_FILE=/path/inside/container/wallet-transfer-signing.pem` (mount the file read-only), or
- `MATCHA_WALLET_TRANSFER_SIGNING_KEY=<the PEM text, or the 32-byte seed in base64>`.

The key is read once at startup; a missing or unreadable key keeps the feature
off (logged without key material). `kid` in each receipt is the first 8 bytes of
SHA-256 of the raw public key, in hex, so destinations can hold more than one
public key while rotating.

## Verifying a receipt (destination side)

1. Verify the signature over the exact `receipt` string (with the prefix above)
   with a configured public key; reject otherwise.
2. Parse the receipt; check `v == 1`, `destination`, `quota_per_unit` equals the
   value the destination expects, and that `user_id` is the account that
   signed in.
3. Credit at most once per `transfer_id` (unique index on the destination side).

## Tests

`model/matcha_wallet_transfer_test.go`, `controller/matcha_wallet_transfer_test.go`,
`middleware/matcha_wallet_transfer_routes_test.go`. The race tests race the
balance, the paid total and the daily limit each on its own; the latter two
are only held by the user row lock, so they fail on PostgreSQL / MySQL if
`lockForUpdate` is lost in a merge (SQLite serialises write transactions and
passes either way). They run on an in-process multi-connection SQLite file; to
run them on throwaway PostgreSQL and MySQL servers too:

```sh
MATCHA_TEST_POSTGRES_DSN='host=127.0.0.1 port=55432 user=postgres password=… dbname=wt sslmode=disable' \
MATCHA_TEST_MYSQL_DSN='root:…@tcp(127.0.0.1:53306)/wt?charset=utf8mb4&parseTime=True&loc=Local' \
MATCHA_TEST_REDIS_ADDR='127.0.0.1:56379' \
go test -count=1 -run 'WalletTransferRacesOn|WalletTransferRedisHerd' ./model/
```

The endpoint tests (a transfer and a model request exclude each other) take the
same two variables. Run the packages one after the other: both empty the tables.

```sh
MATCHA_TEST_POSTGRES_DSN='…' MATCHA_TEST_MYSQL_DSN='…' go test -count=1 -run 'WalletTransfer' ./controller/
```

With Redis: `TestWalletTransferRefusedWithRedis` and
`TestWalletTransferOffWithRedis` (cold and warm cache: refused, no cache
command, balance and cache unchanged), and the recheck's concurrent
reproduction kept as `runWalletTransferRedisHerds` (a $4 transfer racing up to
16 cache readers, cold and warm; every transfer must be refused and the cache
must equal the database). It runs on SQLite + miniredis always, and on the
PostgreSQL / MySQL servers above when `MATCHA_TEST_REDIS_ADDR` points at a
throwaway Redis (its current database is emptied).
