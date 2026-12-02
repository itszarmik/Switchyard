package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Bring your own key (DESIGN §16.2): tenant credentials and the KMS that
// protects the database's.

// Credential settings.
const (
	// DefaultCredentialCacheTTL is control_plane.credentials.cache_ttl.
	DefaultCredentialCacheTTL = 10 * time.Minute
	// DefaultCredentialRecheck is
	// control_plane.credentials.recheck_interval.
	DefaultCredentialRecheck = 5 * time.Minute
	// DefaultKMSTimeout is control_plane.credentials.kms.timeout.
	DefaultKMSTimeout = 5 * time.Second
	// DefaultVaultMount is control_plane.credentials.kms.vault.mount.
	DefaultVaultMount = "transit"
	// DefaultGCPKMSEndpoint is control_plane.credentials.kms.gcp.endpoint.
	DefaultGCPKMSEndpoint = "https://cloudkms.googleapis.com"
	// DefaultGCPMetadataEndpoint is
	// control_plane.credentials.kms.gcp.metadata_endpoint.
	DefaultGCPMetadataEndpoint = "http://metadata.google.internal"
	// LocalKEKBytes is the size of a local key-encryption key.
	LocalKEKBytes = 32
	// MinCredentialCacheTTL and MaxCredentialCacheTTL bound cache_ttl.
	MinCredentialCacheTTL = time.Second
	MaxCredentialCacheTTL = 24 * time.Hour
)

// KMS backends.
const (
	KMSLocal = "local"
	KMSVault = "vault"
	KMSAWS   = "aws"
	KMSGCP   = "gcp"
)

var (
	// awsRegionRE matches an AWS region name, such as eu-west-1.
	awsRegionRE = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	// gcpKeyRE matches a Cloud KMS crypto key's resource name.
	gcpKeyRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/keyRings/[^/]+/cryptoKeys/[^/]+$`)
	// vaultNameRE matches a Vault mount path or Transit key name.
	vaultNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(/[A-Za-z0-9][A-Za-z0-9_.-]*)*$`)
)

// applyCredentialDefaults fills control_plane.credentials's defaults.
func applyCredentialDefaults(c *Config) {
	cr := &c.ControlPlane.Credentials
	setDefault(&cr.CacheTTL, Duration(DefaultCredentialCacheTTL))
	setDefault(&cr.RecheckInterval, Duration(DefaultCredentialRecheck))
	setDefault(&cr.KMS.Timeout, Duration(DefaultKMSTimeout))
	setDefault(&cr.KMS.Vault.Mount, DefaultVaultMount)
	setDefault(&cr.KMS.GCP.Endpoint, DefaultGCPKMSEndpoint)
	setDefault(&cr.KMS.GCP.MetadataEndpoint, DefaultGCPMetadataEndpoint)
	if r := cr.KMS.AWS.Region; r != "" {
		domain := "amazonaws.com"
		if strings.HasPrefix(r, "cn-") {
			domain = "amazonaws.com.cn" // the China regions
		}
		setDefault(&cr.KMS.AWS.Endpoint, "https://kms."+r+"."+domain)
		setDefault(&cr.KMS.AWS.STSEndpoint, "https://sts."+r+"."+domain)
	}
}

// ValidBYOK reports whether mode is a tenant byok mode, "" (off) included.
func ValidBYOK(mode string) bool {
	switch mode {
	case "", BYOKOff, BYOKPreferred, BYOKRequired:
		return true
	}
	return false
}

// checkBYOK validates the byok mode of the tenant at base.
func (st *loadState) checkBYOK(base, mode string) {
	if !ValidBYOK(mode) {
		st.errorAt(base+".byok", fmt.Sprintf("must be one of %s, %s, %s, got %s", BYOKOff, BYOKPreferred, BYOKRequired, st.describe(base+".byok", mode)))
	}
}

// validateTenantCredentials checks the configuration's tenant credentials:
// each names a configured provider and is set. A required tenant without
// any credential is warned about, since it can be routed nowhere.
func (st *loadState) validateTenantCredentials(c *Config) {
	providers := make(map[string]bool, len(c.Providers))
	for _, p := range c.Providers {
		providers[p.ID] = true
	}
	for i := range c.Tenants {
		t := &c.Tenants[i]
		base := indexPath("tenants", i)
		for _, id := range slices.Sorted(maps.Keys(t.Credentials)) {
			path := base + ".credentials." + id
			switch {
			case !providers[id]:
				st.errorAt(path, "names no provider; the keys of credentials are provider ids")
			case !t.Credentials[id].IsSet():
				st.errorAt(path, msgRequired)
			}
		}
		if t.BYOK == BYOKRequired && len(t.Credentials) == 0 && !c.ControlPlane.Enabled {
			st.warnAt(base+".byok", "required with no credentials: the tenant's requests can be routed to no provider")
		}
	}
}

// validateCredentials checks control_plane.credentials: the cache and
// recheck intervals and the KMS backend's settings. Nothing is checked
// against the KMS itself: the gateway does not call it at startup.
func (st *loadState) validateCredentials(c *Config) {
	cr := &c.ControlPlane.Credentials
	base := "control_plane.credentials"
	if cr.CacheTTL < Duration(MinCredentialCacheTTL) || cr.CacheTTL > Duration(MaxCredentialCacheTTL) {
		st.errorAt(base+".cache_ttl", fmt.Sprintf("must be between %s and %s, got %s", MinCredentialCacheTTL, MaxCredentialCacheTTL, cr.CacheTTL))
	}
	st.checkPositive(base+".recheck_interval", cr.RecheckInterval)
	k := &cr.KMS
	kb := base + ".kms"
	st.checkPositive(kb+".timeout", k.Timeout)
	switch k.Backend {
	case "":
		return
	case KMSLocal:
		st.validateLocalKMS(kb+".local", &k.Local)
	case KMSVault:
		st.validateVaultKMS(kb+".vault", &k.Vault)
	case KMSAWS:
		st.validateAWSKMS(kb+".aws", &k.AWS)
	case KMSGCP:
		st.validateGCPKMS(kb+".gcp", &k.GCP)
	default:
		st.checkOneOf(kb+".backend", k.Backend, KMSLocal, KMSVault, KMSAWS, KMSGCP)
		return
	}
	if !c.ControlPlane.Enabled {
		st.warnAt(kb+".backend", "has no effect without control_plane.enabled: only the database holds sealed credentials")
	}
}

// validateLocalKMS checks the local backend: at least one key, each with a
// unique id and a base64 value of 32 bytes, and an active id among them.
// A key's value is never echoed.
func (st *loadState) validateLocalKMS(base string, l *LocalKMS) {
	if len(l.Keys) == 0 {
		st.errorAt(base+".keys", "required with backend local: at least one key-encryption key")
		return
	}
	ids := make(map[string]string)
	for i := range l.Keys {
		kp := indexPath(base+".keys", i)
		st.checkID(kp+".id", "key", l.Keys[i].ID, ids)
		if _, err := DecodeKEK(l.Keys[i].Key); err != nil {
			st.errorAt(kp+".key", err.Error())
		}
	}
	switch {
	case l.Active == "":
		st.errorAt(base+".active", "required: the id of the key that wraps new credentials")
	case ids[l.Active] == "":
		st.errorAt(base+".active", "must be the id of one of keys, got "+st.describe(base+".active", l.Active))
	}
}

// DecodeKEK decodes a local key-encryption key: standard or URL-safe
// base64, padded or not, of exactly 32 bytes. The error never includes
// the value.
func DecodeKEK(s Secret) ([]byte, error) {
	v := strings.TrimSpace(s.Value())
	if v == "" {
		return nil, errors.New(msgRequired)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(v); err == nil {
			if len(b) != LocalKEKBytes {
				return nil, fmt.Errorf("must decode to %d bytes, got %d (generate one with `openssl rand -base64 32`)", LocalKEKBytes, len(b))
			}
			return b, nil
		}
	}
	return nil, errors.New("must be base64 (generate one with `openssl rand -base64 32`)")
}

// validateVaultKMS checks the vault backend.
func (st *loadState) validateVaultKMS(base string, v *VaultKMS) {
	st.checkKMSURL(base+".address", v.Address, true, v.InsecureHTTP)
	switch {
	case v.Token.IsSet() && v.TokenFile != "":
		st.errorAt(base+".token_file", "set token or token_file, not both")
	case !v.Token.IsSet() && v.TokenFile == "":
		st.errorAt(base+".token", "required with backend vault, or set token_file")
	}
	if !vaultNameRE.MatchString(v.Mount) {
		st.errorAt(base+".mount", "must be a Vault mount path, such as transit")
	}
	if v.Key == "" {
		st.errorAt(base+".key", msgRequired)
	} else if !vaultNameRE.MatchString(v.Key) || strings.Contains(v.Key, "/") {
		st.errorAt(base+".key", "must be a Transit key name: letters, digits, '_', '-' and '.'")
	}
}

// validateAWSKMS checks the aws backend.
func (st *loadState) validateAWSKMS(base string, a *AWSKMS) {
	if a.KeyID == "" {
		st.errorAt(base+".key_id", msgRequired)
	} else if strings.ContainsAny(a.KeyID, " \t\r\n\"\\") {
		st.errorAt(base+".key_id", "must be a key ARN, a key id, or an alias (alias/name or its ARN)")
	}
	if !awsRegionRE.MatchString(a.Region) {
		st.errorAt(base+".region", "required: an AWS region such as eu-west-1")
	}
	st.checkKMSURL(base+".endpoint", a.Endpoint, a.Region != "", a.InsecureHTTP)
	st.checkKMSURL(base+".sts_endpoint", a.STSEndpoint, a.Region != "", a.InsecureHTTP)
	for i, k := range a.PreviousKeyIDs {
		switch {
		case k == "" || strings.ContainsAny(k, " \t\r\n\"\\"):
			st.errorAt(indexPath(base+".previous_key_ids", i), "must be a key ARN or key id")
		case strings.HasPrefix(k, "alias/") || strings.Contains(k, ":alias/"):
			// A credential records the key ARN that wrapped it, never an
			// alias, so an alias here would match nothing (P16 review A31).
			st.errorAt(indexPath(base+".previous_key_ids", i), "must be a key ARN or key id, not an alias: list the ARNs of the keys the alias pointed to (aws kms describe-key --key-id <alias> shows the current one), or keep the alias as key_id")
		}
	}
}

// validateGCPKMS checks the gcp backend.
func (st *loadState) validateGCPKMS(base string, g *GCPKMS) {
	if !gcpKeyRE.MatchString(g.Key) {
		st.errorAt(base+".key", "required: projects/P/locations/L/keyRings/R/cryptoKeys/K")
	}
	st.checkKMSURL(base+".endpoint", g.Endpoint, true, g.InsecureHTTP)
	// The metadata server is plain http on the node by design.
	st.checkKMSURL(base+".metadata_endpoint", g.MetadataEndpoint, true, true)
	for i, k := range g.PreviousKeyIDs {
		if !gcpKeyRE.MatchString(k) {
			st.errorAt(indexPath(base+".previous_key_ids", i), "must be projects/P/locations/L/keyRings/R/cryptoKeys/K")
		}
	}
}

// checkKMSURL validates a KMS or token endpoint: an absolute http or https
// URL with a host and no credentials, query or fragment, and https unless
// the host is loopback or insecure allows plain http (the KMS's token and
// the data keys would cross the network in the clear). The URL is never
// echoed. An empty one is an error only when required.
func (st *loadState) checkKMSURL(path, raw string, required, insecure bool) {
	if raw == "" {
		if required {
			st.errorAt(path, msgRequired)
		}
		return
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		st.errorAt(path, "must be an absolute http:// or https:// URL with a host")
	case u.User != nil:
		st.errorAt(path, "must not embed credentials")
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#"):
		st.errorAt(path, "must not have a query string or a fragment")
	case u.Scheme == "http" && !insecure && !LoopbackHost(u.Hostname()):
		st.errorAt(path, "is plain http to a remote host: the KMS's token and the data keys would cross the network in the clear; use https, or set insecure_http: true")
	}
}

// LoopbackHost reports whether host (without a port) is localhost or a
// loopback address.
func LoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
