package controlplane

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// The PostgresStore's credentials and admin tokens (migration 0007).

// credentialColumns and adminTokenColumns are the columns
// scanCredential and scanAdminToken read, in order.
const (
	credentialColumns = "id, tenant_id, provider, hint, max_concurrency, format, nonce, ciphertext, wrapped_dek, kms_backend, kms_key_id, created_at, updated_at, deleted_at, version" //nolint:gosec // G101: a column list, not a credential
	adminTokenColumns = "id, tenant_id, hash, hint, expires_at, created_at, updated_at, revoked_at, version"                                                                           //nolint:gosec // G101: a column list, not a credential
)

// scanCredential reads credentialColumns.
func scanCredential(r row) (Credential, error) {
	var (
		c       Credential
		format  int16
		deleted *time.Time
	)
	var maxConc int32
	if err := r.Scan(&c.ID, &c.TenantID, &c.Provider, &c.Hint, &maxConc, &format, &c.Sealed.Nonce, &c.Sealed.Ciphertext, &c.Sealed.WrappedDEK,
		&c.Sealed.Backend, &c.Sealed.KeyID, &c.CreatedAt, &c.UpdatedAt, &deleted, &c.Version); err != nil {
		return Credential{}, err
	}
	c.Sealed.Format = int(format)
	c.MaxConcurrency = int(maxConc)
	if deleted != nil {
		c.DeletedAt = deleted.UTC()
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	return c, nil
}

// scanAdminToken reads adminTokenColumns.
func scanAdminToken(r row) (AdminToken, error) {
	var (
		t                AdminToken
		expires, revoked *time.Time
	)
	if err := r.Scan(&t.ID, &t.TenantID, &t.Hash, &t.Hint, &expires, &t.CreatedAt, &t.UpdatedAt, &revoked, &t.Version); err != nil {
		return AdminToken{}, err
	}
	t.ExpiresAt = storedTime(expires)
	if revoked != nil {
		t.RevokedAt = revoked.UTC()
	}
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	return t, nil
}

// querier is a pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// getCredential reads the tenant's credential id through q.
func getCredential(ctx context.Context, q querier, tenantID, id string) (Credential, error) {
	c, err := scanCredential(q.QueryRow(ctx, "SELECT "+credentialColumns+" FROM cp_credentials WHERE tenant_id = $1 AND id = $2", tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, ErrNotFound
	}
	if err != nil {
		return Credential{}, dbErr("read the credential", err)
	}
	return c, nil
}

// getAdminToken reads the admin token id through q.
func getAdminToken(ctx context.Context, q querier, id string) (AdminToken, error) {
	t, err := scanAdminToken(q.QueryRow(ctx, "SELECT "+adminTokenColumns+" FROM cp_admin_tokens WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminToken{}, ErrNotFound
	}
	if err != nil {
		return AdminToken{}, dbErr("read the admin token", err)
	}
	return t, nil
}

// ListCredentials implements Store.
func (s *PostgresStore) ListCredentials(ctx context.Context, tenantID string, p Page) ([]Credential, error) {
	afterTenant, afterID := tenantID, p.After
	if tenantID == "" && p.After != "" {
		var ok bool
		if afterTenant, afterID, ok = splitCursor(p.After); !ok {
			return nil, nil
		}
	}
	rows, err := s.pool.Query(ctx, "SELECT "+credentialColumns+` FROM cp_credentials
WHERE ($1 = '' OR tenant_id = $1) AND (tenant_id, id) > ($2 COLLATE "C", $3 COLLATE "C") AND ($4 OR deleted_at IS NULL)
ORDER BY tenant_id COLLATE "C", id COLLATE "C" LIMIT $5`,
		tenantID, afterTenant, afterID, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list credentials", err)
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Credential, error) { return scanCredential(r) })
	if err != nil {
		return nil, dbErr("list credentials", err)
	}
	return cs, nil
}

// GetCredential implements Store.
func (s *PostgresStore) GetCredential(ctx context.Context, tenantID, id string) (Credential, error) {
	return getCredential(ctx, s.pool, tenantID, id)
}

// activeTenantTx checks, within a write, that the tenant id exists and is
// not deleted.
func activeTenantTx(ctx context.Context, tx pgx.Tx, id string) error {
	t, err := getTenant(ctx, tx, id)
	switch {
	case err != nil:
		return err
	case t.Deleted():
		return ErrDeleted
	}
	return nil
}

// CreateCredential implements Store.
func (s *PostgresStore) CreateCredential(ctx context.Context, c Credential) (Credential, error) {
	var out Credential
	err := s.write(ctx, "create the credential", func(tx pgx.Tx, v int64) error {
		if err := activeTenantTx(ctx, tx, c.TenantID); err != nil {
			return err
		}
		if err := keyableEndpointTx(ctx, tx, c.TenantID, c.Provider); err != nil {
			return err
		}
		var err error
		out, err = scanCredential(tx.QueryRow(ctx, `INSERT INTO cp_credentials
(id, tenant_id, provider, hint, max_concurrency, format, nonce, ciphertext, wrapped_dek, kms_backend, kms_key_id, version)
VALUES ($1, $2, $3, $4, $12, $5, $6, $7, $8, $9, $10, $11) RETURNING `+credentialColumns,
			c.ID, c.TenantID, c.Provider, c.Hint, c.Sealed.Format, c.Sealed.Nonce, c.Sealed.Ciphertext, c.Sealed.WrappedDEK,
			c.Sealed.Backend, c.Sealed.KeyID, v, c.MaxConcurrency))
		if err != nil {
			return dbErr("create the credential", err)
		}
		return nil
	})
	return out, err
}

// UpdateCredential implements Store.
func (s *PostgresStore) UpdateCredential(ctx context.Context, tenantID, id string, ifVersion int64, update func(*Credential) error) (Credential, error) {
	var out Credential
	err := s.write(ctx, "update the credential", func(tx pgx.Tx, v int64) error {
		cur, err := getCredential(ctx, tx, tenantID, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			return ErrDeleted
		}
		if err := keyableEndpointTx(ctx, tx, tenantID, cur.Provider); err != nil {
			return err
		}
		next := cloneCredential(cur)
		if err := update(&next); err != nil {
			return err
		}
		sl := next.Sealed
		out, err = scanCredential(tx.QueryRow(ctx, `UPDATE cp_credentials SET hint = $2, format = $3, nonce = $4, ciphertext = $5,
wrapped_dek = $6, kms_backend = $7, kms_key_id = $8, max_concurrency = $11, updated_at = now(), version = $9
WHERE tenant_id = $10 AND id = $1 RETURNING `+credentialColumns,
			id, next.Hint, sl.Format, sl.Nonce, sl.Ciphertext, sl.WrappedDEK, sl.Backend, sl.KeyID, v, tenantID, next.MaxConcurrency))
		if err != nil {
			return dbErr("update the credential", err)
		}
		return nil
	})
	return out, err
}

// DeleteCredential implements Store.
func (s *PostgresStore) DeleteCredential(ctx context.Context, tenantID, id string, ifVersion int64) (Credential, error) {
	var out Credential
	err := s.write(ctx, "delete the credential", func(tx pgx.Tx, v int64) error {
		cur, err := getCredential(ctx, tx, tenantID, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			out = cur
			return errNoChange
		}
		out, err = scanCredential(tx.QueryRow(ctx, `UPDATE cp_credentials SET deleted_at = now(), updated_at = now(), version = $2,
ciphertext = '', nonce = '', wrapped_dek = '' WHERE tenant_id = $3 AND id = $1 RETURNING `+credentialColumns, id, v, tenantID))
		if err != nil {
			return dbErr("delete the credential", err)
		}
		return nil
	})
	return out, err
}

// ListAdminTokens implements Store.
func (s *PostgresStore) ListAdminTokens(ctx context.Context, tenantID string, p Page) ([]AdminToken, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+adminTokenColumns+` FROM cp_admin_tokens
WHERE tenant_id = $1 AND id > $2 COLLATE "C" AND ($3 OR revoked_at IS NULL) ORDER BY id COLLATE "C" LIMIT $4`,
		tenantID, p.After, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list admin tokens", err)
	}
	ts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AdminToken, error) { return scanAdminToken(r) })
	if err != nil {
		return nil, dbErr("list admin tokens", err)
	}
	return ts, nil
}

// GetAdminToken implements Store.
func (s *PostgresStore) GetAdminToken(ctx context.Context, id string) (AdminToken, error) {
	return getAdminToken(ctx, s.pool, id)
}

// CreateAdminToken implements Store.
func (s *PostgresStore) CreateAdminToken(ctx context.Context, t AdminToken) (AdminToken, error) {
	var out AdminToken
	err := s.write(ctx, "create the admin token", func(tx pgx.Tx, v int64) error {
		if err := activeTenantTx(ctx, tx, t.TenantID); err != nil {
			return err
		}
		var err error
		out, err = scanAdminToken(tx.QueryRow(ctx, `INSERT INTO cp_admin_tokens (id, tenant_id, hash, hint, expires_at, version)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+adminTokenColumns, t.ID, t.TenantID, t.Hash, t.Hint, nullTime(t.ExpiresAt), v))
		if err != nil {
			return dbErr("create the admin token", err)
		}
		return nil
	})
	return out, err
}

// RevokeAdminToken implements Store.
func (s *PostgresStore) RevokeAdminToken(ctx context.Context, id string, ifVersion int64) (AdminToken, error) {
	var out AdminToken
	err := s.write(ctx, "revoke the admin token", func(tx pgx.Tx, v int64) error {
		cur, err := getAdminToken(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Revoked():
			out = cur
			return errNoChange
		}
		out, err = scanAdminToken(tx.QueryRow(ctx, `UPDATE cp_admin_tokens SET revoked_at = now(), updated_at = now(), version = $2
WHERE id = $1 RETURNING `+adminTokenColumns, id, v))
		if err != nil {
			return dbErr("revoke the admin token", err)
		}
		return nil
	})
	return out, err
}
