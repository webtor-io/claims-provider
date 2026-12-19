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
- `Context.pass` (field 3) is in every answer of a provider that reads the friends pass; no `pass` means an older provider. `paid_tier_id` is the tier the user really pays for (absent: unknown). `expires_at` and `real_tier` are set only when the answer's tier comes from a friends pass. `ended_at`: a pass ended within the last 14 days and the answer is free. `unknown`: the pass could not be read, so do not downgrade anyone on this answer. Fields 4-5 (`tier_period`, `payment_declined`) are reserved and not set yet.

Notes
- Server performs graceful shutdown for gRPC.
- Context reads after the tier lookup (friends pass, billing period) run on a budget of min(1s, time left before the call's deadline - STORE_DB_TIMEOUT) per key and never fail `Get`: the field is left out and `claims_context_errors_total{part}` grows, not `claims_lookups_total`.
- Tests with Postgres run when `CLAIMS_TEST_PG` points at a throwaway database `postgres://.../<name>_test` (its schemas patreon, manual, billing, pass and the table tier are dropped) and `CLAIMS_TEST_SNAPSHOT` at the snapshot of the webhook database's manual DDL.

Technical accounts
- `./server tier set <email> <tier> [--for 336h]` gives a technical account a tier through its row in `manual.member` (default 14 days, the tier `free` removes the row) and prints the tier the claims now resolve to. It takes the same PG_* settings, so run it in a pod: `kubectl exec deploy/claims-provider -- ./server tier set tech@example.invalid gold`.
- Only addresses under the reserved `.invalid` TLD: no mail reaches them and identity providers return real addresses, so nobody outside the cluster signs in as one, and the command cannot change a real user's tier.
- A running server sees the change after its cache entry expires (STORE_CACHE_EXPIRE). No tier mail is sent: those follow webhook events only.

Client
- Build: `go build -o claims-client ./client`
- Run by email: `./claims-client --grpc-host 127.0.0.1 --grpc-port 50051 --email user@example.com`
- Run by Patreon ID: `./claims-client --grpc-host 127.0.0.1 --grpc-port 50051 --patreon-id 123456`
- You can also use env vars GRPC_HOST and GRPC_PORT instead of flags.