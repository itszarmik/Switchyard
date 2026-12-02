package app

import (
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"switchyard/internal/auth"
	"switchyard/internal/config"
	byoksecrets "switchyard/internal/secrets"
	"switchyard/internal/server"
	"switchyard/internal/telemetry"
)

// Bring your own key (DESIGN §16.2): the KMS of the database tenants'
// credentials and the resolver that decrypts them for requests, built
// once at startup (control_plane.credentials is restart-only), and the
// tenant admin tokens of the admin API (DESIGN §17.2).

// newCredentials returns the KMS of cfg's control_plane.credentials, or
// nil without a backend, and the resolver of database credentials (one
// without a KMS makes every database credential unavailable). Nothing
// calls the KMS here: a KMS outage at startup does not keep the replica
// from serving, its credentials' providers are ineligible until it
// answers.
func newCredentials(cfg *config.Config, reg prometheus.Registerer, logger *slog.Logger) (byoksecrets.KMS, *byoksecrets.CredentialResolver, error) {
	m, err := byoksecrets.NewMetrics(reg)
	if err != nil {
		return nil, nil, fmt.Errorf("app: %w", err)
	}
	cr := cfg.ControlPlane.Credentials
	// Credentials the backend reads outside the configuration (a Vault
	// token file's token, AWS credentials from the environment) join the
	// log scrubber's secrets; the configuration's are there already.
	onSecret := func(v string) { telemetry.AddSecrets(logger, []string{v}) }
	kms, err := byoksecrets.New(cr.KMS, byoksecrets.Options{Metrics: m, OnSecret: onSecret})
	if err != nil {
		return nil, nil, fmt.Errorf("app: control_plane.credentials.kms: %w", err)
	}
	if kms != nil {
		logger.Info("tenant credentials enabled", "kms_backend", kms.Name(), "kms_key_id", kms.ActiveKeyID())
		k := cr.KMS
		if k.Backend == config.KMSVault && k.Vault.InsecureHTTP || k.Backend == config.KMSAWS && k.AWS.InsecureHTTP ||
			k.Backend == config.KMSGCP && k.GCP.InsecureHTTP {
			logger.Warn("the KMS of tenant credentials may be reached over plain http (insecure_http): its token and the data keys can cross the network in the clear",
				"kms_backend", k.Backend)
		}
	}
	return kms, byoksecrets.NewCredentialResolver(byoksecrets.ResolverOptions{KMS: kms, TTL: cr.CacheTTL.Std(), Metrics: m}), nil
}

// tenantTokens checks tenant admin tokens against the directory in force.
func (d *directory) tenantTokens(token string) (tenant, tokenID string, res server.TokenResult) {
	tenant, tokenID, r := d.holder.Load().CheckAdminToken(token)
	switch r {
	case auth.OK:
		return tenant, tokenID, server.TokenOK
	case auth.Expired:
		return "", "", server.TokenExpired
	case auth.Stale:
		return "", "", server.TokenStale
	}
	return "", "", server.TokenUnknown
}
