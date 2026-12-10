package controlplane

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// The PostgresStore's policies (migration 0009).

// policyColumns are the columns scanPolicy reads, in order.
const policyColumns = "id, coalesce(tenant_id, ''), extends, body, created_at, updated_at, deleted_at, version"

// scanPolicy reads policyColumns.
func scanPolicy(r row) (Policy, error) {
	var (
		p       Policy
		deleted *time.Time
	)
	if err := r.Scan(&p.ID, &p.TenantID, &p.Extends, &p.Body, &p.CreatedAt, &p.UpdatedAt, &deleted, &p.Version); err != nil {
		return Policy{}, err
	}
	if deleted != nil {
		p.DeletedAt = deleted.UTC()
	}
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p, nil
}

// getPolicy reads the policy id through q.
func getPolicy(ctx context.Context, q querier, id string) (Policy, error) {
	p, err := scanPolicy(q.QueryRow(ctx, "SELECT "+policyColumns+" FROM cp_policies WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Policy{}, ErrNotFound
	}
	if err != nil {
		return Policy{}, dbErr("read the policy", err)
	}
	return p, nil
}

// lookupPolicyTx is a policyLookup in tx: it reads the policy's row,
// deleted or not, and locks it FOR SHARE until the write commits (writes
// hold the write lock as well).
func lookupPolicyTx(ctx context.Context, tx pgx.Tx) policyLookup {
	return func(id string) (Policy, bool, error) {
		p, err := scanPolicy(tx.QueryRow(ctx, "SELECT "+policyColumns+" FROM cp_policies WHERE id = $1 FOR SHARE", id))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return Policy{}, false, nil
		case err != nil:
			return Policy{}, false, dbErr("read a referenced policy", err)
		}
		return p, true, nil
	}
}

// SetConfigPolicies implements Store.
func (s *PostgresStore) SetConfigPolicies(isConfig func(id string) bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.isConfig = isConfig
}

// configPolicies returns SetConfigPolicies' function.
func (s *PostgresStore) configPolicies() configPolicies {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.isConfig
}

// nullString returns s, or nil when it is empty.
func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListPolicies implements Store.
func (s *PostgresStore) ListPolicies(ctx context.Context, tenantID string, p Page) ([]Policy, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+policyColumns+` FROM cp_policies
WHERE coalesce(tenant_id, '') = $1 AND id > $2 COLLATE "C" AND ($3 OR deleted_at IS NULL) ORDER BY id COLLATE "C" LIMIT $4`,
		tenantID, p.After, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list policies", err)
	}
	ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Policy, error) { return scanPolicy(r) })
	if err != nil {
		return nil, dbErr("list policies", err)
	}
	return ps, nil
}

// GetPolicy implements Store.
func (s *PostgresStore) GetPolicy(ctx context.Context, id string) (Policy, error) {
	return getPolicy(ctx, s.pool, id)
}

// CreatePolicy implements Store. Writes hold the write lock, so the count
// and the checks cannot change before the insert.
func (s *PostgresStore) CreatePolicy(ctx context.Context, p Policy, opts CreatePolicyOptions) (Policy, error) {
	var out Policy
	err := s.write(ctx, "create the policy", func(tx pgx.Tx, v int64) error {
		if p.TenantID != "" {
			if err := activeTenantTx(ctx, tx, p.TenantID); err != nil {
				return err
			}
		}
		cur, err := getPolicy(ctx, tx, p.ID)
		switch {
		case err == nil && !cur.Deleted():
			return ErrDuplicateID
		case err != nil && !errors.Is(err, ErrNotFound):
			return err
		}
		// An id comes (back) only when nothing names it, or when adopting.
		refs, err := policyReferrersTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if err := referenced(refs, opts.Adopt); err != nil {
			return err
		}
		if limit := opts.Limit; limit > 0 {
			var n int64
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM cp_policies WHERE coalesce(tenant_id, '') = $1 AND deleted_at IS NULL",
				p.TenantID).Scan(&n); err != nil {
				return dbErr("count the policies", err)
			}
			if n >= int64(limit) {
				return ErrLimit
			}
		}
		if err := checkChain(&p, lookupPolicyTx(ctx, tx), s.configPolicies()); err != nil {
			return err
		}
		// A deleted policy's row is replaced: its id may be used again.
		out, err = scanPolicy(tx.QueryRow(ctx, `INSERT INTO cp_policies (id, tenant_id, extends, body, version)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, extends = EXCLUDED.extends, body = EXCLUDED.body,
created_at = now(), updated_at = now(), deleted_at = NULL, version = EXCLUDED.version
WHERE cp_policies.deleted_at IS NOT NULL RETURNING `+policyColumns,
			p.ID, nullString(p.TenantID), p.Extends, p.Body, v))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDuplicateID
		}
		if err != nil {
			return dbErr("create the policy", err)
		}
		return nil
	})
	return out, err
}

// UpdatePolicy implements Store.
func (s *PostgresStore) UpdatePolicy(ctx context.Context, id string, ifVersion int64, update func(*Policy) error) (Policy, error) {
	var out Policy
	err := s.write(ctx, "update the policy", func(tx pgx.Tx, v int64) error {
		cur, err := getPolicy(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			return ErrDeleted
		}
		next := clonePolicy(cur)
		if err := update(&next); err != nil {
			return err
		}
		next.ID, next.TenantID = cur.ID, cur.TenantID
		if err := checkChain(&next, lookupPolicyTx(ctx, tx), s.configPolicies()); err != nil {
			return err
		}
		out, err = scanPolicy(tx.QueryRow(ctx, `UPDATE cp_policies SET extends = $2, body = $3, updated_at = now(), version = $4
WHERE id = $1 RETURNING `+policyColumns, id, next.Extends, next.Body, v))
		if err != nil {
			return dbErr("update the policy", err)
		}
		return nil
	})
	return out, err
}

// policyReferrersTx returns what references the policy id, in tx, locking
// the referencing rows FOR SHARE.
func policyReferrersTx(ctx context.Context, tx pgx.Tx, id string) (*InUseError, error) {
	e := &InUseError{}
	for _, q := range []struct {
		sql string
		dst *[]string
	}{
		{`SELECT id FROM cp_tenants WHERE policy = $1 AND deleted_at IS NULL FOR SHARE`, &e.Tenants},
		{`SELECT id FROM cp_keys WHERE policy = $1 AND revoked_at IS NULL FOR SHARE`, &e.Keys},
		{`SELECT id FROM cp_policies WHERE extends = $1 AND deleted_at IS NULL FOR SHARE`, &e.Policies},
	} {
		rows, err := tx.Query(ctx, q.sql, id)
		if err != nil {
			return nil, dbErr("read the policy's referrers", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, dbErr("read the policy's referrers", err)
		}
		slices.Sort(ids)
		*q.dst = ids
	}
	return e, nil
}

// DeletePolicy implements Store.
func (s *PostgresStore) DeletePolicy(ctx context.Context, id string, ifVersion int64) (Policy, error) {
	var out Policy
	err := s.write(ctx, "delete the policy", func(tx pgx.Tx, v int64) error {
		cur, err := getPolicy(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			out = cur
			return errNoChange
		}
		refs, err := policyReferrersTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !refs.empty() && !shadowed(id, s.configPolicies()) {
			return refs
		}
		out, err = scanPolicy(tx.QueryRow(ctx, `UPDATE cp_policies SET deleted_at = now(), updated_at = now(), version = $2
WHERE id = $1 RETURNING `+policyColumns, id, v))
		if err != nil {
			return dbErr("delete the policy", err)
		}
		return nil
	})
	return out, err
}
