package controlplane

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"switchyard/internal/config"
)

// Policies stored in the database (DESIGN §17.2, §13). An operator policy
// has an id that follows the config policy id rules; a tenant policy
// belongs to one tenant and its id is "~<tenant>.<name>"
// (config.TenantPolicyID). Rows are never removed: deleting is soft, and
// a deleted id may be created again.

// Errors of the policy writes.
var (
	// ErrInUse is the delete of a policy that a tenant, a key or another
	// policy still references; the error is an *InUseError naming them.
	ErrInUse = errors.New("controlplane: the policy is in use")
	// ErrUnknownPolicy is a write that names a database policy that does
	// not exist, is deleted, or is out of the writer's scope (another
	// tenant's policy, or a tenant policy where only an operator one may
	// be named).
	ErrUnknownPolicy = errors.New("controlplane: unknown policy")
	// ErrPolicyCycle is a policy write whose extends would close a cycle
	// or make a chain deeper than config.MaxExtendsDepth.
	ErrPolicyCycle = errors.New("controlplane: the extends chain would form a cycle or be too deep")
	// ErrPolicyIDReferenced is the create of a policy whose id active
	// tenants, keys or policies already name; the error is a
	// *ReferencedError naming them.
	ErrPolicyIDReferenced = errors.New("controlplane: the policy id is already referenced")
)

// CreatePolicyOptions are the options of Store.CreatePolicy.
type CreatePolicyOptions struct {
	// Limit, above 0, is how many active policies the policy's owner (its
	// tenant, or the operator) may have.
	Limit int
	// Adopt lets the policy take an id that active tenants, keys or
	// policies already name: they route by it from then on (moving a
	// policy from the configuration to the database, say).
	Adopt bool
}

// ReferencedError lists what already names the id of a policy being
// created (review round 2, B12).
type ReferencedError struct {
	InUseError
}

func (e *ReferencedError) Error() string {
	return strings.Replace(e.InUseError.Error(), "the policy is in use by", "the policy id is already referenced by", 1)
}

// Is makes errors.Is(err, ErrPolicyIDReferenced) hold, and not ErrInUse.
func (e *ReferencedError) Is(target error) bool { return target == ErrPolicyIDReferenced }

// referenced returns refs as the error of a create that may not adopt
// them, or nil.
func referenced(refs *InUseError, adopt bool) error {
	if adopt || refs.empty() {
		return nil
	}
	return &ReferencedError{InUseError: *refs}
}

// InUseError lists what references a policy that cannot be deleted.
type InUseError struct {
	// Tenants, Keys and Policies are the ids of the active tenants, keys
	// and policies that name it, sorted.
	Tenants, Keys, Policies []string
}

func (e *InUseError) Error() string {
	var parts []string
	for _, l := range []struct {
		what string
		ids  []string
	}{{"tenants", e.Tenants}, {"keys", e.Keys}, {"policies", e.Policies}} {
		if len(l.ids) > 0 {
			parts = append(parts, l.what+" "+strings.Join(l.ids, ", "))
		}
	}
	return "controlplane: the policy is in use by " + strings.Join(parts, "; ")
}

// Is makes errors.Is(err, ErrInUse) hold.
func (e *InUseError) Is(target error) bool { return target == ErrInUse }

// empty reports whether nothing references the policy.
func (e *InUseError) empty() bool { return len(e.Tenants)+len(e.Keys)+len(e.Policies) == 0 }

// Policy is a policy stored in the database.
type Policy struct {
	// ID is the operator policy's id, or the tenant policy's full id
	// "~<tenant>.<name>".
	ID string
	// TenantID is the tenant a tenant policy belongs to, "" for an
	// operator policy.
	TenantID string
	// Extends is the id of the policy the body extends, or "": kept apart
	// from the body so that writes can check chains and references.
	Extends string
	// Body is the policy's own fields as JSON (config.PolicyBody, with
	// only the fields it sets).
	Body []byte
	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt, UpdatedAt time.Time
	// DeletedAt is when the policy was deleted, or zero.
	DeletedAt time.Time
	// Version is the global version of the policy's last change.
	Version int64
}

// Deleted reports whether the policy was deleted.
func (p *Policy) Deleted() bool { return !p.DeletedAt.IsZero() }

// Name returns a tenant policy's name, or the operator policy's id.
func (p *Policy) Name() string {
	if _, name, ok := config.TenantPolicyOf(p.ID); ok {
		return name
	}
	return p.ID
}

// Config returns the policy as a config policy, as its body sets it:
// neither flattened nor with defaults.
func (p *Policy) Config() (config.Policy, error) {
	b, err := config.DecodePolicyBody(p.Body)
	if err != nil {
		return config.Policy{}, fmt.Errorf("controlplane: stored policy %q: %w", p.ID, err)
	}
	c, err := b.Policy(p.ID)
	if err != nil {
		return config.Policy{}, fmt.Errorf("controlplane: stored policy %q: %w", p.ID, err)
	}
	return c, nil
}

// clonePolicy returns a copy of p that shares nothing with it.
func clonePolicy(p Policy) Policy {
	p.Body = append([]byte(nil), p.Body...)
	return p
}

// policyLookup reads a policy by id within a write, deleted or not,
// reporting whether the database has a row for it.
type policyLookup func(id string) (Policy, bool, error)

// configPolicies reports whether id names a policy of the configuration
// in force; nil means none is known, so that a store never told the
// configuration's ids refuses an id the database has no row for rather
// than assuming the configuration has it (review round 2: fail closed).
type configPolicies func(id string) bool

// resolveRef reports, within a write, what the reference id resolves to:
// a configuration policy (nil row), an active database policy (its row),
// or ErrUnknownPolicy for a deleted database policy, a tenant policy id
// the database does not have, or an id neither the database nor the
// configuration has (with no configuration ids set, every id the
// database has no row for). A configuration policy wins over a database row of
// the same id, as in the directory.
func resolveRef(id string, get policyLookup, isConfig configPolicies) (*Policy, error) {
	_, _, isTenant := config.TenantPolicyOf(id)
	if !isTenant && isConfig != nil && isConfig(id) {
		return nil, nil
	}
	row, found, err := get(id)
	switch {
	case err != nil:
		return nil, err
	case found && row.Deleted(), !found:
		return nil, ErrUnknownPolicy
	}
	return &row, nil
}

// shadowed reports whether the database row of the policy id is shadowed
// by a configuration policy of the same id (the directory skips the row
// as an id collision): what names the id resolves to the configuration's
// policy, so deleting the row changes nothing for it (review round 2).
func shadowed(id string, isConfig configPolicies) bool {
	_, _, isTenant := config.TenantPolicyOf(id)
	return !isTenant && isConfig != nil && isConfig(id)
}

// checkChain reports, within a write, why p's extends cannot be stored:
// walking the database policies up from p.Extends, a reference that does
// not resolve (resolveRef), a tenant policy that is another tenant's, or a
// tenant policy above an operator policy, is ErrUnknownPolicy; reaching p
// itself, or going deeper than config.MaxExtendsDepth, is ErrPolicyCycle.
// The walk stops at a configuration policy.
func checkChain(p *Policy, get policyLookup, isConfig configPolicies) error {
	cur, depth := p.Extends, 0
	for cur != "" {
		if cur == p.ID {
			return ErrPolicyCycle
		}
		depth++
		if depth > config.MaxExtendsDepth {
			return ErrPolicyCycle
		}
		row, err := resolveRef(cur, get, isConfig)
		if err != nil {
			return err
		}
		if row == nil {
			return nil // a configuration policy
		}
		if row.TenantID != "" && (p.TenantID == "" || row.TenantID != p.TenantID) {
			return ErrUnknownPolicy
		}
		cur = row.Extends
	}
	return nil
}

// policyRefCheck reports, within a write, whether a tenant (keyTenant
// "") or a key of the tenant keyTenant may name the policy id: it must
// resolve (resolveRef) and, when it is a database policy, be for a tenant
// an operator policy, for a key an operator policy or one of its own
// tenant's.
func policyRefCheck(id, keyTenant string, get policyLookup, isConfig configPolicies) error {
	if id == "" {
		return nil
	}
	row, err := resolveRef(id, get, isConfig)
	switch {
	case err != nil:
		return err
	case row != nil && row.TenantID != "" && (keyTenant == "" || row.TenantID != keyTenant):
		return ErrUnknownPolicy
	}
	return nil
}
