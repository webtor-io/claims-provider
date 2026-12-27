# claims-provider

Provides claims for user by email via gRPC.

Run
- Local: `go run . serve`
- Docker: `docker build -t claims-provider . && docker run --rm -p 50051:50051 -p 8081:8081 claims-provider`

Configuration (flags or env)
- GRPC_HOST / --grpc-host: gRPC listening host (default "")
- GRPC_PORT / --grpc-port: gRPC listening port (default 50051)
- STORE_CACHE_CONCURRENCY / --store-cache-concurrency: maximum concurrent cache builders (default 10)
- STORE_CACHE_EXPIRE / --store-cache-expire: cache expiration for successful entries (e.g. 60s) (default 60s)
- STORE_CACHE_ERROR_EXPIRE / --store-cache-error-expire: cache expiration for errors (default 10s)
- STORE_CACHE_CAPACITY / --store-cache-capacity: cache capacity (default 1000)
- STORE_DB_TIMEOUT / --store-db-timeout: DB query timeout (default 5s)
- Probe and PG options are provided by github.com/webtor-io/common-services (HTTP probe on 8081).

API
- gRPC service: ClaimsProvider
- Method: Get(GetRequest{email}) -> GetResponse{context, claims}
- `fresh: true` in the request skips the cache: the answer is read from the database and replaces the cached one. For callers that know the membership has just changed (web-ui on a webhook event or a Patreon link).
- `Context.pass` (field 3) is in every answer of a provider that reads the friends pass; no `pass` means an older provider. `paid_tier_id` is the tier the user really pays for (absent: unknown). `expires_at` and `real_tier` are set only when the answer's tier comes from a friends pass. `ended_at`: a pass ended within the last 14 days and the answer is free. `unknown`: the pass could not be read, so do not downgrade anyone on this answer.
- `Context.tier_period` (field 4): when the answer's tier renews or ends, from the source that holds it longest (manual without an end, a renewing Patreon pledge, Patreon without an honest date, then the latest end). `state` is empty when the source is known but no honest date is: no `at` then. Absent when a friends pass gave the tier or the period of an asked key could not be read. `Context.payment_declined` (field 5): only on a free answer, a failed Patreon charge of the last 31 days that may still recover by itself; with `patreon_user_id` in the request only that patron counts, otherwise the patron of the last Patreon message with the request's address. Both are kept per key for 10 minutes, past the claims cache: `fresh`, another tier of the key or a passed `at` reads them again; on another server the wording of the same date can lag up to that long.
- `Context.had_trial` (field 6): only on a free answer, true when a Patreon free trial was ever seen for the request's address or Patreon id - a `patreon.message` with `is_free_trial` true, the same trial check the webhook's Friends Pass redeem uses. false on a paid answer, when the read failed, and from an older provider: a caller reads a missing field as "no trial". Kept per key for the same window as the period read and read again after `fresh`.
- `Claims.trials` (field 5): what the tier of the answer lets an account try free, one entry per `kind` (enum `TrialKind`, whose numbers are what the tables store): `resources` tries of `days` days each, `max_gb` - the largest torrent (absent: none set), `rate` in Mbit/s (absent: the speed is not changed). Not the membership's free trial, that is `Context.had_trial`. Read from the `enabled` rows of `public.tier_trial` in the webhook's database by the final tier, so a friends pass brings the terms of its own tier. Empty when the tier has no such rows, when the read failed, and from an older provider: a caller reads an empty list as "nothing to try". Kept per tier for STORE_CACHE_EXPIRE (a failed read for 10 seconds); `fresh` does not read it again, it is about a person, not a tier.
- `tier_period`, `payment_declined` and `had_trial` read `patreon.message` through its indexes `message_user_id_idx` and `message_member_email_lower_idx`, whose validity the store reads from `pg_index` at first use and then every 10 minutes. Without the email index the lookup by address is off (a WARN on every check, no `payment_declined` for an address); without the user id index a read that needs it fails and counts in `claims_context_errors_total{part="period"}`. Without its index the past-trial read of that key fails and counts in `claims_context_errors_total{part="trial"}`: it never reads the whole table.

Notes
- With `PG_HOST` set, `serve` asks the database for an answer before it opens any port and exits if there is none within 10 seconds: readiness is a TCP check, so a pod that cannot reach the database would otherwise replace a healthy one.
- Server performs graceful shutdown for gRPC.
- Context reads after the tier lookup (friends pass, billing period, past trial) run on a budget of min(1s, time left before the call's deadline - STORE_DB_TIMEOUT) per key and never fail `Get`: the field is left out and `claims_context_errors_total{part}` grows, not `claims_lookups_total`.
- The trial terms are read once per tier on 1s of their own, whoever asks first; a caller with less than that left before its deadline gets none and starts no read. A failed read leaves `Claims.trials` empty and counts once in `claims_context_errors_total{part="terms"}`.
- Tests with Postgres run when `CLAIMS_TEST_PG` points at a throwaway database `postgres://.../<name>_test` (its schemas patreon, manual, billing, pass and the tables tier, price and tier_trial are dropped) and `CLAIMS_TEST_SNAPSHOT` at the snapshot of the webhook database's manual DDL.

Technical accounts
- `./server tier set <email> <tier> [--for 336h]` gives a technical account a tier through its row in `manual.member` (default 14 days, the tier `free` removes the row) and prints the tier the claims now resolve to. It takes the same PG_* settings, so run it in a pod: `kubectl exec deploy/claims-provider -- ./server tier set tech@example.invalid gold`.
- Only addresses under the reserved `.invalid` TLD: no mail reaches them and identity providers return real addresses, so nobody outside the cluster signs in as one, and the command cannot change a real user's tier.
- A running server sees the change after its cache entry expires (STORE_CACHE_EXPIRE). No tier mail is sent: those follow webhook events only.

Client
- Build: `go build -o claims-client ./client`
- Run by email: `./claims-client --grpc-host 127.0.0.1 --grpc-port 50051 --email user@example.com`
- Run by Patreon ID: `./claims-client --grpc-host 127.0.0.1 --grpc-port 50051 --patreon-id 123456`
- You can also use env vars GRPC_HOST and GRPC_PORT instead of flags.