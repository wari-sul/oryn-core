// Package queue implements the Postgres-backed job queue: enqueue-in-tx, SKIP
// LOCKED consumers claiming across tenants via orphis_claim_jobs, heartbeats,
// retry/backoff and dead-lettering. Handler effects commit atomically with the
// job's completion.
package queue
