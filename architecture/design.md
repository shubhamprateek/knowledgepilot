# Design decisions and next steps

The model adapter is not a trust boundary: only our typed tool registry
executes handlers. Tool output is untrusted evidence. Final citation IDs
must be retrieved in the current request; this reduces fabricated sources
but cannot guarantee semantic support of every claim.

Postgres is the authoritative queue. Lease/version checks fence a stale
worker, and chunk publication commits atomically. Multiple workers can
operate with shared storage; no measured HA or load claims. Keep the
worker in the service process initially to avoid billed worker instances.

Before every network request reserve a persistent allowance. A storage
failure blocks inference rather than bypassing budget enforcement; a failed
call still consumes allowance because its provider accounting may be
ambiguous. The app neither upgrades subscriptions nor falls back to paid
inference.

Next milestones: evaluation corpus with recall and answer/citation accuracy,
streaming, reranking, parser isolation, individual workspace auth, telemetry
aggregates without document body logs, and validated free-only deployment.
