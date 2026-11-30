package gateway

import "switchyard/internal/budget"

// testScopes returns the budget scopes of the key keyID of tenant in the
// directory in force, or nil.
func (g *snapshot) testScopes(tenant, keyID string) []budget.Scope {
	p, _ := g.directory().Caller(tenant, keyID)
	return p.Budgets
}
