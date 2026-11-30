// Package controlplane is Switchyard's dynamic control plane (DESIGN
// §17.2): tenants and API keys issued, changed and revoked at runtime
// through the admin API, without a config edit or a reload, and the
// in-memory directory every request authenticates against.
//
// There are two sources of tenants and keys. The configuration's stay as
// they are, read only. With control_plane.enabled, the database adds more:
// rows in the ledger's Postgres database (migration 0005, tables cp_tenants
// and cp_keys), written by the admin API through a Store. Every write takes
// a global version from the cp_version sequence, under an advisory lock so
// that versions are assigned in commit order, and sends a NOTIFY on
// switchyard_control_plane in the same transaction.
//
// Each replica holds a Directory: an immutable, in-memory merge of both
// sources, swapped atomically in a Holder, which the auth middleware
// authenticates against. Authentication is one atomic load, one SHA-256
// and one map lookup, as with the config alone, plus a time comparison
// for a database key (its expiry, and control_plane.max_staleness). The
// Principal a key authenticates as carries the key's view of its tenant
// and its budget scopes, so a request sees one consistent tenant for its
// whole life: a revocation stops new requests, and those in flight
// finish.
//
// A Syncer keeps the database part current. It loads every active row at
// startup, before the replica serves; then it applies the rows changed
// since its version (an incremental sync: deletes are soft) whenever a
// notification arrives on its dedicated LISTEN connection, and every
// control_plane.poll_interval anyway, so a lost notification delays a
// change by one interval at most. Each change publishes a new Directory.
// A read also returns the database's head version: when it is below the
// replica's (a restore, a failover to a lagging standby), the Syncer
// reloads everything and replaces its data, and it does so every
// FullResyncInterval anyway, so any divergence heals. Every read carries
// the database's installation id (cp_meta), and a read from another
// installation than the one loaded at Start is refused. When a sync fails,
// the replica keeps its last Directory and says so in metrics and logs;
// with max_staleness set, database keys are refused (auth.Stale: 503,
// never counted as a failed authentication) once the last successful sync
// started longer ago than that.
//
// IDs and hashes are unique across sources: the admin API refuses an id
// or hash the configuration uses (409), and if a later reload adds a
// colliding one, the configuration wins and the database entry is skipped,
// logged and counted. Policies stay in the configuration: a database
// tenant or key may name only a policy in force, and one whose policy (or
// budget soft profile) a reload removed is skipped: refused, logged and
// counted (fail closed).
//
// Plaintext keys are returned once, by create and rotate, and never
// stored or logged: the database holds the SHA-256 hash and the last four
// characters (the hint).
package controlplane
