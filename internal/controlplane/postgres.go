package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"switchyard/internal/usage"
)

// Channel is the Postgres NOTIFY channel of control-plane changes; the
// payload is the write's version.
const Channel = "switchyard_control_plane"

// writeLockKey is the advisory lock every write takes before its version,
// so that versions are assigned in commit order: a replica that has seen
// version v has seen every version below it.
const writeLockKey int64 = 0x5359_4350_4c4e_0001 // "SYCPLN" 1

// poolConns bounds the store's pool: admin writes and syncs are rare and
// short.
const poolConns = 4

// tenantColumns and keyColumns are the columns scanTenant and scanKey
// read, in order.
const (
	tenantColumns = "id, policy, rate_limit, budgets, byok, created_at, updated_at, deleted_at, version"
	keyColumns    = "id, tenant_id, hash, hint, tags, policy, rate_limit, expires_at, grace_until, created_at, updated_at, revoked_at, version"
)

// errNoChange rolls back a write that has nothing to change.
var errNoChange = errors.New("controlplane: no change")

// PostgresStore is the Store in Postgres: the cp_* tables of migrations
// 0005, 0007, 0008 and 0009, in the first schema of the connection's search_path.
// It also implements Listener, with a connection of its own. It is safe
// for concurrent use.
type PostgresStore struct {
	pool    *pgxpool.Pool
	connCfg *pgx.ConnConfig
	// isConfig is SetConfigPolicies'.
	cfgMu    sync.RWMutex
	isConfig configPolicies
}

var (
	_ Store    = (*PostgresStore)(nil)
	_ Listener = (*PostgresStore)(nil)
)

// NewPostgresStore connects to the database at dsn and applies the
// embedded migrations it lacks (usage.Migrate). Errors never include the
// DSN.
func NewPostgresStore(ctx context.Context, dsn string) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// pgx redacts passwords only on a best-effort basis.
		return nil, errors.New("controlplane: the postgres DSN is not a valid connection string")
	}
	cfg.MaxConns = poolConns
	cfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("controlplane: connect to postgres: %w", err)
	}
	if _, err := usage.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{pool: pool, connCfg: cfg.ConnConfig.Copy()}, nil
}

// Close closes the pool. A Listen in progress ends with its context.
func (s *PostgresStore) Close() { s.pool.Close() }

// dbErr wraps a database error with the operation.
func dbErr(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("controlplane: %s: %w", op, err)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "cp_keys_hash_key":
			return ErrDuplicateHash
		case "cp_keys_pkey", "cp_tenants_pkey", "cp_credentials_pkey", "cp_admin_tokens_pkey", "cp_endpoints_pkey", "cp_policies_pkey":
			return ErrDuplicateID
		case "cp_admin_tokens_hash_key":
			return ErrDuplicateHash
		case "cp_credentials_active_provider":
			return ErrDuplicateProvider
		}
	}
	return fmt.Errorf("controlplane: %s: %w", op, err)
}

// write runs fn in a transaction that holds the write lock, with the
// write's new version, then sends the notification. When fn returns
// errNoChange, the transaction rolls back and nil is returned. fn's other
// errors are returned as they are.
func (s *PostgresStore) write(ctx context.Context, op string, fn func(tx pgx.Tx, v int64) error) error {
	var fnErr error
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", writeLockKey); err != nil {
			return err
		}
		var v int64
		if err := tx.QueryRow(ctx, "SELECT nextval('cp_version')").Scan(&v); err != nil {
			return err
		}
		if fnErr = fn(tx, v); fnErr != nil {
			return fnErr
		}
		_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", Channel, strconv.FormatInt(v, 10))
		return err
	})
	switch {
	case errors.Is(fnErr, errNoChange):
		return nil
	case fnErr != nil:
		return fnErr
	case err != nil:
		return dbErr(op, err)
	}
	return nil
}

// row is a pgx row or rows.
type row interface{ Scan(dest ...any) error }

// scanTenant reads tenantColumns.
func scanTenant(r row) (Tenant, error) {
	var (
		t             Tenant
		rate, budgets []byte
		deleted       *time.Time
	)
	if err := r.Scan(&t.ID, &t.Policy, &rate, &budgets, &t.BYOK, &t.CreatedAt, &t.UpdatedAt, &deleted, &t.Version); err != nil {
		return Tenant{}, err
	}
	if deleted != nil {
		t.DeletedAt = deleted.UTC()
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	lim, err := decodeRateLimit(rate)
	if err != nil {
		return Tenant{}, err
	}
	if lim != nil {
		t.RateLimit = *lim
	}
	if t.Budgets, err = decodeBudgets(budgets); err != nil {
		return Tenant{}, err
	}
	return t, nil
}

// scanKey reads keyColumns.
func scanKey(r row) (Key, error) {
	var (
		key                     Key
		rate                    []byte
		expires, grace, revoked *time.Time
	)
	if err := r.Scan(&key.ID, &key.TenantID, &key.Hash, &key.Hint, &key.Tags, &key.Policy, &rate, &expires, &grace,
		&key.CreatedAt, &key.UpdatedAt, &revoked, &key.Version); err != nil {
		return Key{}, err
	}
	key.ExpiresAt, key.GraceUntil = storedTime(expires), storedTime(grace)
	if revoked != nil {
		key.RevokedAt = revoked.UTC()
	}
	key.CreatedAt, key.UpdatedAt = key.CreatedAt.UTC(), key.UpdatedAt.UTC()
	if len(key.Tags) == 0 {
		key.Tags = nil
	}
	var err error
	if key.RateLimit, err = decodeRateLimit(rate); err != nil {
		return Key{}, err
	}
	return key, nil
}

// storedTime returns a nullable timestamp column's value: zero for NULL,
// and for a stored 0001-01-01T00:00:00Z, which is Go's zero time and would
// otherwise read as "never", the earliest instant expiryNanos treats as
// expired (1970-01-01), since the column holds an expiry far in the past.
func storedTime(t *time.Time) time.Time {
	switch {
	case t == nil:
		return time.Time{}
	case t.IsZero():
		return time.Unix(0, 0).UTC()
	}
	return t.UTC()
}

// nullTime returns t, or nil when it is zero.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Changes implements Source, in one repeatable-read, read-only
// transaction, so tenants and keys come from one snapshot.
func (s *PostgresStore) Changes(ctx context.Context, since int64) (Changes, error) {
	c := Changes{Version: since}
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// The rows' highest version and the sequence's, in this
		// snapshot: the database's head, which a restore or failover can
		// move back (see Changes.Head).
		var rowsMax int64
		if err := tx.QueryRow(ctx, `SELECT greatest(coalesce((SELECT max(version) FROM cp_tenants), 0),
	coalesce((SELECT max(version) FROM cp_keys), 0), coalesce((SELECT max(version) FROM cp_credentials), 0),
	coalesce((SELECT max(version) FROM cp_admin_tokens), 0), coalesce((SELECT max(version) FROM cp_endpoints), 0),
	coalesce((SELECT max(version) FROM cp_policies), 0)),
	(SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM cp_version)`).
			Scan(&rowsMax, &c.Head); err != nil {
			return dbErr("read the version", err)
		}
		c.Head = max(c.Head, rowsMax)
		if err := tx.QueryRow(ctx, "SELECT coalesce((SELECT installation_id FROM cp_meta WHERE singleton), '')").Scan(&c.Installation); err != nil {
			return dbErr("read the installation id", err)
		}
		tenantWhere, keyWhere, args := "version > $1", "version > $1", []any{since}
		if since == 0 {
			tenantWhere, keyWhere, args = "deleted_at IS NULL", "revoked_at IS NULL", nil
			c.Version = rowsMax
		}
		rows, err := tx.Query(ctx, "SELECT "+tenantColumns+" FROM cp_tenants WHERE "+tenantWhere, args...)
		if err != nil {
			return dbErr("read tenants", err)
		}
		if c.Tenants, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Tenant, error) { return scanTenant(r) }); err != nil {
			return dbErr("read tenants", err)
		}
		rows, err = tx.Query(ctx, "SELECT "+keyColumns+" FROM cp_keys WHERE "+keyWhere, args...)
		if err != nil {
			return dbErr("read keys", err)
		}
		if c.Keys, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Key, error) { return scanKey(r) }); err != nil {
			return dbErr("read keys", err)
		}
		credWhere := "version > $1"
		if since == 0 {
			credWhere = "deleted_at IS NULL" //nolint:gosec // G101: a SQL condition, not a credential
		}
		rows, err = tx.Query(ctx, "SELECT "+credentialColumns+" FROM cp_credentials WHERE "+credWhere, args...)
		if err != nil {
			return dbErr("read credentials", err)
		}
		if c.Credentials, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Credential, error) { return scanCredential(r) }); err != nil {
			return dbErr("read credentials", err)
		}
		rows, err = tx.Query(ctx, "SELECT "+adminTokenColumns+" FROM cp_admin_tokens WHERE "+keyWhere, args...)
		if err != nil {
			return dbErr("read admin tokens", err)
		}
		if c.AdminTokens, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (AdminToken, error) { return scanAdminToken(r) }); err != nil {
			return dbErr("read admin tokens", err)
		}
		rows, err = tx.Query(ctx, "SELECT "+endpointColumns+" FROM cp_endpoints WHERE "+credWhere, args...)
		if err != nil {
			return dbErr("read endpoints", err)
		}
		if c.Endpoints, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Endpoint, error) { return scanEndpoint(r) }); err != nil {
			return dbErr("read endpoints", err)
		}
		rows, err = tx.Query(ctx, "SELECT "+policyColumns+" FROM cp_policies WHERE "+credWhere, args...)
		if err != nil {
			return dbErr("read policies", err)
		}
		if c.Policies, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Policy, error) { return scanPolicy(r) }); err != nil {
			return dbErr("read policies", err)
		}
		return nil
	})
	if err != nil {
		return Changes{}, err
	}
	for _, t := range c.Tenants {
		c.Version = max(c.Version, t.Version)
	}
	for _, k := range c.Keys {
		c.Version = max(c.Version, k.Version)
	}
	for _, cr := range c.Credentials {
		c.Version = max(c.Version, cr.Version)
	}
	for _, t := range c.AdminTokens {
		c.Version = max(c.Version, t.Version)
	}
	for _, e := range c.Endpoints {
		c.Version = max(c.Version, e.Version)
	}
	for _, p := range c.Policies {
		c.Version = max(c.Version, p.Version)
	}
	return c, nil
}

// ListTenants implements Store.
func (s *PostgresStore) ListTenants(ctx context.Context, p Page) ([]Tenant, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+tenantColumns+` FROM cp_tenants
WHERE id > $1 COLLATE "C" AND ($2 OR deleted_at IS NULL) ORDER BY id COLLATE "C" LIMIT $3`, p.After, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list tenants", err)
	}
	ts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Tenant, error) { return scanTenant(r) })
	if err != nil {
		return nil, dbErr("list tenants", err)
	}
	return ts, nil
}

// getTenant reads the tenant id through q.
func getTenant(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, id string) (Tenant, error) {
	t, err := scanTenant(q.QueryRow(ctx, "SELECT "+tenantColumns+" FROM cp_tenants WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, dbErr("read the tenant", err)
	}
	return t, nil
}

// GetTenant implements Store.
func (s *PostgresStore) GetTenant(ctx context.Context, id string) (Tenant, error) {
	return getTenant(ctx, s.pool, id)
}

// CreateTenant implements Store.
func (s *PostgresStore) CreateTenant(ctx context.Context, t Tenant) (Tenant, error) {
	var out Tenant
	err := s.write(ctx, "create the tenant", func(tx pgx.Tx, v int64) error {
		if err := policyRefCheck(t.Policy, "", lookupPolicyTx(ctx, tx), s.configPolicies()); err != nil {
			return err
		}
		rate, err := encodeRateLimit(&t.RateLimit)
		if err != nil {
			return err
		}
		budgets, err := encodeBudgets(t.Budgets)
		if err != nil {
			return err
		}
		out, err = scanTenant(tx.QueryRow(ctx, `INSERT INTO cp_tenants (id, policy, rate_limit, budgets, byok, version)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+tenantColumns, t.ID, t.Policy, rate, budgets, t.BYOK, v))
		if err != nil {
			return dbErr("create the tenant", err)
		}
		return nil
	})
	return out, err
}

// UpdateTenant implements Store.
func (s *PostgresStore) UpdateTenant(ctx context.Context, id string, ifVersion int64, update func(*Tenant) error) (Tenant, error) {
	var out Tenant
	err := s.write(ctx, "update the tenant", func(tx pgx.Tx, v int64) error {
		cur, err := getTenant(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			return ErrDeleted
		}
		next := cloneTenant(cur)
		if err := update(&next); err != nil {
			return err
		}
		if next.Policy != cur.Policy {
			if err := policyRefCheck(next.Policy, "", lookupPolicyTx(ctx, tx), s.configPolicies()); err != nil {
				return err
			}
		}
		rate, err := encodeRateLimit(&next.RateLimit)
		if err != nil {
			return err
		}
		budgets, err := encodeBudgets(next.Budgets)
		if err != nil {
			return err
		}
		out, err = scanTenant(tx.QueryRow(ctx, `UPDATE cp_tenants SET policy = $2, rate_limit = $3, budgets = $4, byok = $5,
updated_at = now(), version = $6 WHERE id = $1 RETURNING `+tenantColumns, id, next.Policy, rate, budgets, next.BYOK, v))
		if err != nil {
			return dbErr("update the tenant", err)
		}
		return nil
	})
	return out, err
}

// DeleteTenant implements Store.
func (s *PostgresStore) DeleteTenant(ctx context.Context, id string, ifVersion int64) (Tenant, error) {
	var out Tenant
	err := s.write(ctx, "delete the tenant", func(tx pgx.Tx, v int64) error {
		cur, err := getTenant(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			out = cur
			return errNoChange
		}
		out, err = scanTenant(tx.QueryRow(ctx, `UPDATE cp_tenants SET deleted_at = now(), updated_at = now(), version = $2
WHERE id = $1 RETURNING `+tenantColumns, id, v))
		if err != nil {
			return dbErr("delete the tenant", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE cp_keys SET revoked_at = now(), updated_at = now(), version = $2
WHERE tenant_id = $1 AND revoked_at IS NULL`, id, v); err != nil {
			return dbErr("revoke the tenant's keys", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE cp_admin_tokens SET revoked_at = now(), updated_at = now(), version = $2
WHERE tenant_id = $1 AND revoked_at IS NULL`, id, v); err != nil {
			return dbErr("revoke the tenant's admin tokens", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE cp_credentials SET deleted_at = now(), updated_at = now(), version = $2,
ciphertext = '', nonce = '', wrapped_dek = '' WHERE tenant_id = $1 AND deleted_at IS NULL`, id, v); err != nil {
			return dbErr("delete the tenant's credentials", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE cp_endpoints SET deleted_at = now(), updated_at = now(), version = $2
WHERE tenant_id = $1 AND deleted_at IS NULL`, id, v); err != nil {
			return dbErr("delete the tenant's endpoints", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE cp_policies SET deleted_at = now(), updated_at = now(), version = $2
WHERE tenant_id = $1 AND deleted_at IS NULL`, id, v); err != nil {
			return dbErr("delete the tenant's policies", err)
		}
		return nil
	})
	return out, err
}

// ListKeys implements Store.
func (s *PostgresStore) ListKeys(ctx context.Context, tenantID string, p Page) ([]Key, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+keyColumns+` FROM cp_keys
WHERE tenant_id = $1 AND id > $2 COLLATE "C" AND ($3 OR revoked_at IS NULL) ORDER BY id COLLATE "C" LIMIT $4`, tenantID, p.After, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list keys", err)
	}
	ks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Key, error) { return scanKey(r) })
	if err != nil {
		return nil, dbErr("list keys", err)
	}
	return ks, nil
}

// getKey reads the key id through q.
func getKey(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, id string) (Key, error) {
	k, err := scanKey(q.QueryRow(ctx, "SELECT "+keyColumns+" FROM cp_keys WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrNotFound
	}
	if err != nil {
		return Key{}, dbErr("read the key", err)
	}
	return k, nil
}

// GetKey implements Store.
func (s *PostgresStore) GetKey(ctx context.Context, id string) (Key, error) {
	return getKey(ctx, s.pool, id)
}

// insertKey inserts k at version v, after checking that its tenant is
// active.
func insertKey(ctx context.Context, tx pgx.Tx, k Key, v int64, isConfig configPolicies) (Key, error) {
	t, err := getTenant(ctx, tx, k.TenantID)
	switch {
	case err != nil:
		return Key{}, err
	case t.Deleted():
		return Key{}, ErrDeleted
	}
	if err := policyRefCheck(k.Policy, k.TenantID, lookupPolicyTx(ctx, tx), isConfig); err != nil {
		return Key{}, err
	}
	rate, err := encodeRateLimit(k.RateLimit)
	if err != nil {
		return Key{}, err
	}
	tags := k.Tags
	if tags == nil {
		tags = []string{}
	}
	out, err := scanKey(tx.QueryRow(ctx, `INSERT INTO cp_keys (id, tenant_id, hash, hint, tags, policy, rate_limit, expires_at, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING `+keyColumns,
		k.ID, k.TenantID, k.Hash, k.Hint, tags, k.Policy, rate, nullTime(k.ExpiresAt), v))
	if err != nil {
		return Key{}, dbErr("create the key", err)
	}
	return out, nil
}

// CreateKey implements Store.
func (s *PostgresStore) CreateKey(ctx context.Context, k Key) (Key, error) {
	var out Key
	err := s.write(ctx, "create the key", func(tx pgx.Tx, v int64) error {
		var err error
		out, err = insertKey(ctx, tx, k, v, s.configPolicies())
		return err
	})
	return out, err
}

// UpdateKey implements Store.
func (s *PostgresStore) UpdateKey(ctx context.Context, id string, ifVersion int64, update func(*Key) error) (Key, error) {
	var out Key
	err := s.write(ctx, "update the key", func(tx pgx.Tx, v int64) error {
		cur, err := getKey(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Revoked():
			return ErrDeleted
		}
		next := cloneKey(cur)
		if err := update(&next); err != nil {
			return err
		}
		if next.Policy != cur.Policy {
			if err := policyRefCheck(next.Policy, cur.TenantID, lookupPolicyTx(ctx, tx), s.configPolicies()); err != nil {
				return err
			}
		}
		rate, err := encodeRateLimit(next.RateLimit)
		if err != nil {
			return err
		}
		tags := next.Tags
		if tags == nil {
			tags = []string{}
		}
		out, err = scanKey(tx.QueryRow(ctx, `UPDATE cp_keys SET tags = $2, policy = $3, rate_limit = $4, expires_at = $5,
updated_at = now(), version = $6 WHERE id = $1 RETURNING `+keyColumns,
			id, tags, next.Policy, rate, nullTime(next.ExpiresAt), v))
		if err != nil {
			return dbErr("update the key", err)
		}
		return nil
	})
	return out, err
}

// RevokeKey implements Store.
func (s *PostgresStore) RevokeKey(ctx context.Context, id string, ifVersion int64) (Key, error) {
	var out Key
	err := s.write(ctx, "revoke the key", func(tx pgx.Tx, v int64) error {
		cur, err := getKey(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Revoked():
			out = cur
			return errNoChange
		}
		out, err = scanKey(tx.QueryRow(ctx, `UPDATE cp_keys SET revoked_at = now(), updated_at = now(), version = $2
WHERE id = $1 RETURNING `+keyColumns, id, v))
		if err != nil {
			return dbErr("revoke the key", err)
		}
		return nil
	})
	return out, err
}

// RotateKey implements Store.
func (s *PostgresStore) RotateKey(ctx context.Context, id string, ifVersion int64, next Key, grace time.Duration) (Key, Key, error) {
	var old, created Key
	err := s.write(ctx, "rotate the key", func(tx pgx.Tx, v int64) error {
		cur, err := getKey(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Revoked():
			return ErrDeleted
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
			return dbErr("rotate the key", err)
		}
		if cur.Expired(now) {
			return ErrInactive
		}
		// The settings come from the row this write locked, so a change
		// committed just before is not lost on the new key.
		if created, err = insertKey(ctx, tx, rotated(cur, next), v, s.configPolicies()); err != nil {
			return err
		}
		endOld(&cur, now, grace)
		old, err = scanKey(tx.QueryRow(ctx, `UPDATE cp_keys SET revoked_at = $2, grace_until = $3, updated_at = now(), version = $4
WHERE id = $1 RETURNING `+keyColumns, id, nullTime(cur.RevokedAt), nullTime(cur.GraceUntil), v))
		if err != nil {
			return dbErr("rotate the key", err)
		}
		return nil
	})
	return old, created, err
}

// Listen implements Listener: it opens a connection of its own, LISTENs on
// Channel, calls ready, then calls wake for each notification, until ctx
// is done or the connection fails.
func (s *PostgresStore) Listen(ctx context.Context, ready, wake func()) error {
	conn, err := pgx.ConnectConfig(ctx, s.connCfg)
	if err != nil {
		return dbErr("connect to listen", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return dbErr("listen", err)
	}
	ready()
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return dbErr("wait for a notification", err)
		}
		wake()
	}
}
