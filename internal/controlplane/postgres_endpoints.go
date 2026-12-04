package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The PostgresStore's tenant endpoints (migration 0008).

// endpointColumns are the columns scanEndpoint reads, in order.
const endpointColumns = "tenant_id, id, wire, base_url, auth, timeouts, max_concurrency, tags, models, created_at, updated_at, deleted_at, version"

// endpointTimeoutsJSON is an endpoint's timeouts as stored: Go duration
// strings, a zero one left out.
type endpointTimeoutsJSON struct {
	Connect    string `json:"connect,omitempty"`
	FirstToken string `json:"first_token,omitempty"`
	Idle       string `json:"idle,omitempty"`
	Total      string `json:"total,omitempty"`
}

// encodeEndpointTimeouts returns the stored form of t.
func encodeEndpointTimeouts(t EndpointTimeouts) ([]byte, error) {
	s := func(d time.Duration) string {
		if d == 0 {
			return ""
		}
		return d.String()
	}
	return json.Marshal(endpointTimeoutsJSON{Connect: s(t.Connect), FirstToken: s(t.FirstToken), Idle: s(t.Idle), Total: s(t.Total)})
}

// decodeEndpointTimeouts parses stored timeouts.
func decodeEndpointTimeouts(b []byte) (EndpointTimeouts, error) {
	var j endpointTimeoutsJSON
	if len(b) > 0 {
		if err := json.Unmarshal(b, &j); err != nil {
			return EndpointTimeouts{}, fmt.Errorf("controlplane: stored endpoint timeouts: %w", err)
		}
	}
	var out EndpointTimeouts
	for _, f := range []struct {
		text string
		dst  *time.Duration
	}{{j.Connect, &out.Connect}, {j.FirstToken, &out.FirstToken}, {j.Idle, &out.Idle}, {j.Total, &out.Total}} {
		if f.text == "" {
			continue
		}
		d, err := time.ParseDuration(f.text)
		if err != nil {
			return EndpointTimeouts{}, fmt.Errorf("controlplane: stored endpoint timeouts: %w", err)
		}
		*f.dst = d
	}
	return out, nil
}

// scanEndpoint reads endpointColumns.
func scanEndpoint(r row) (Endpoint, error) {
	var (
		e                Endpoint
		timeouts, models []byte
		maxConc          int32
		deleted          *time.Time
	)
	if err := r.Scan(&e.TenantID, &e.ID, &e.Wire, &e.BaseURL, &e.Auth, &timeouts, &maxConc, &e.Tags, &models,
		&e.CreatedAt, &e.UpdatedAt, &deleted, &e.Version); err != nil {
		return Endpoint{}, err
	}
	e.MaxConcurrency = int(maxConc)
	if deleted != nil {
		e.DeletedAt = deleted.UTC()
	}
	e.CreatedAt, e.UpdatedAt = e.CreatedAt.UTC(), e.UpdatedAt.UTC()
	if len(e.Tags) == 0 {
		e.Tags = nil
	}
	var err error
	if e.Timeouts, err = decodeEndpointTimeouts(timeouts); err != nil {
		return Endpoint{}, err
	}
	if e.Models, err = decodeEndpointModels(models); err != nil {
		return Endpoint{}, err
	}
	return e, nil
}

// endpointArgs returns e's stored timeouts, tags and models.
func endpointArgs(e *Endpoint) (timeouts []byte, tags []string, models []byte, err error) {
	if timeouts, err = encodeEndpointTimeouts(e.Timeouts); err != nil {
		return nil, nil, nil, err
	}
	if models, err = encodeEndpointModels(e.Models); err != nil {
		return nil, nil, nil, err
	}
	tags = e.Tags
	if tags == nil {
		tags = []string{}
	}
	return timeouts, tags, models, nil
}

// getEndpoint reads the tenant's endpoint id through q.
func getEndpoint(ctx context.Context, q querier, tenantID, id string) (Endpoint, error) {
	e, err := scanEndpoint(q.QueryRow(ctx, "SELECT "+endpointColumns+" FROM cp_endpoints WHERE tenant_id = $1 AND id = $2", tenantID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Endpoint{}, ErrNotFound
	}
	if err != nil {
		return Endpoint{}, dbErr("read the endpoint", err)
	}
	return e, nil
}

// ListEndpoints implements Store.
func (s *PostgresStore) ListEndpoints(ctx context.Context, tenantID string, p Page) ([]Endpoint, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+endpointColumns+` FROM cp_endpoints
WHERE tenant_id = $1 AND id > $2 COLLATE "C" AND ($3 OR deleted_at IS NULL) ORDER BY id COLLATE "C" LIMIT $4`,
		tenantID, p.After, p.IncludeDeleted, p.Limit)
	if err != nil {
		return nil, dbErr("list endpoints", err)
	}
	es, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Endpoint, error) { return scanEndpoint(r) })
	if err != nil {
		return nil, dbErr("list endpoints", err)
	}
	return es, nil
}

// GetEndpoint implements Store.
func (s *PostgresStore) GetEndpoint(ctx context.Context, tenantID, id string) (Endpoint, error) {
	return getEndpoint(ctx, s.pool, tenantID, id)
}

// CreateEndpoint implements Store. Writes hold the write lock, so the
// count of the tenant's endpoints cannot change before the insert.
func (s *PostgresStore) CreateEndpoint(ctx context.Context, e Endpoint, maxPerTenant int) (Endpoint, error) {
	var out Endpoint
	err := s.write(ctx, "create the endpoint", func(tx pgx.Tx, v int64) error {
		if err := activeTenantTx(ctx, tx, e.TenantID); err != nil {
			return err
		}
		if maxPerTenant > 0 {
			var n int64
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM cp_endpoints WHERE tenant_id = $1 AND deleted_at IS NULL", e.TenantID).Scan(&n); err != nil {
				return dbErr("count the endpoints", err)
			}
			if n >= int64(maxPerTenant) {
				// The id is checked first, as the memory store does.
				if _, err := getEndpoint(ctx, tx, e.TenantID, e.ID); err == nil {
					return ErrDuplicateID
				}
				return ErrLimit
			}
		}
		timeouts, tags, models, err := endpointArgs(&e)
		if err != nil {
			return err
		}
		out, err = scanEndpoint(tx.QueryRow(ctx, `INSERT INTO cp_endpoints
(tenant_id, id, wire, base_url, auth, timeouts, max_concurrency, tags, models, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING `+endpointColumns,
			e.TenantID, e.ID, e.Wire, e.BaseURL, e.Auth, timeouts, e.MaxConcurrency, tags, models, v))
		if err != nil {
			return dbErr("create the endpoint", err)
		}
		return nil
	})
	return out, err
}

// UpdateEndpoint implements Store.
func (s *PostgresStore) UpdateEndpoint(ctx context.Context, tenantID, id string, ifVersion int64, update func(*Endpoint) error) (Endpoint, error) {
	var out Endpoint
	err := s.write(ctx, "update the endpoint", func(tx pgx.Tx, v int64) error {
		cur, err := getEndpoint(ctx, tx, tenantID, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			return ErrDeleted
		}
		next := cloneEndpoint(cur)
		if err := update(&next); err != nil {
			return err
		}
		timeouts, tags, models, err := endpointArgs(&next)
		if err != nil {
			return err
		}
		out, err = scanEndpoint(tx.QueryRow(ctx, `UPDATE cp_endpoints SET wire = $3, base_url = $4, auth = $5, timeouts = $6,
max_concurrency = $7, tags = $8, models = $9, updated_at = now(), version = $10
WHERE tenant_id = $1 AND id = $2 RETURNING `+endpointColumns,
			tenantID, id, next.Wire, next.BaseURL, next.Auth, timeouts, next.MaxConcurrency, tags, models, v))
		if err != nil {
			return dbErr("update the endpoint", err)
		}
		if Rebinds(&cur, &next) {
			n, err := shredEndpointCredentialTx(ctx, tx, tenantID, id, v)
			out.KeyRemoved = n > 0
			return err
		}
		return nil
	})
	return out, err
}

// shredEndpointCredentialTx deletes and shreds the tenant's active
// credential of endpoint id at version v, in tx, and returns how many it
// shredded.
func shredEndpointCredentialTx(ctx context.Context, tx pgx.Tx, tenantID, id string, v int64) (int64, error) {
	tag, err := tx.Exec(ctx, `UPDATE cp_credentials SET deleted_at = now(), updated_at = now(), version = $3,
ciphertext = '', nonce = '', wrapped_dek = '' WHERE tenant_id = $1 AND provider = $2 AND deleted_at IS NULL`,
		tenantID, EndpointProvider(id), v)
	if err != nil {
		return 0, dbErr("delete the endpoint's credential", err)
	}
	return tag.RowsAffected(), nil
}

// keyableEndpointTx reports, in tx, why a credential for provider cannot
// be stored for tenant: for "endpoint:<id>", the endpoint must exist, be
// active and send a key; its row is locked FOR SHARE until the write
// commits, so a concurrent delete waits for it and then shreds the
// credential (P17 review A6, B4). Any other provider passes.
func keyableEndpointTx(ctx context.Context, tx pgx.Tx, tenantID, provider string) error {
	id, ok := EndpointOf(provider)
	if !ok {
		return nil
	}
	var auth string
	err := tx.QueryRow(ctx, `SELECT auth FROM cp_endpoints WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL FOR SHARE`, tenantID, id).Scan(&auth)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return dbErr("read the credential's endpoint", err)
	case auth == AuthNone:
		return ErrNotFound
	}
	return nil
}

// DeleteEndpoint implements Store.
func (s *PostgresStore) DeleteEndpoint(ctx context.Context, tenantID, id string, ifVersion int64) (Endpoint, error) {
	var out Endpoint
	err := s.write(ctx, "delete the endpoint", func(tx pgx.Tx, v int64) error {
		cur, err := getEndpoint(ctx, tx, tenantID, id)
		switch {
		case err != nil:
			return err
		case ifVersion != 0 && ifVersion != cur.Version:
			return ErrVersionMismatch
		case cur.Deleted():
			out = cur
			return errNoChange
		}
		out, err = scanEndpoint(tx.QueryRow(ctx, `UPDATE cp_endpoints SET deleted_at = now(), updated_at = now(), version = $3
WHERE tenant_id = $1 AND id = $2 RETURNING `+endpointColumns, tenantID, id, v))
		if err != nil {
			return dbErr("delete the endpoint", err)
		}
		_, err = shredEndpointCredentialTx(ctx, tx, tenantID, id, v)
		return err
	})
	return out, err
}
