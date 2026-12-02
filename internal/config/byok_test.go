package config

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

// byokTenantYAML is a tenants section with one tenant whose extra fields are
// given.
func byokTenantYAML(fields string) string {
	return "tenants:\n  - id: acme\n    keys: [{id: k1, hash: \"sha256:" + strings.Repeat("a", 64) + "\"}]\n    " + fields + "\n"
}

func TestTenantBYOKValidation(t *testing.T) {
	env := map[string]string{"OPENAI_TENANT": "sk-tenant-secret-0123456789abcdef"}
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"off by default", catalogYAML(chatModel("", ""), byokTenantYAML("")), nil},
		{"each mode", catalogYAML(chatModel("", ""), byokTenantYAML("byok: off")+"  - {id: b, byok: preferred, keys: []}\n  - {id: c, byok: required, credentials: {a: \"${OPENAI_TENANT}\"}, keys: []}\n"),
			[]want{warnAt("tenants[1].keys", ""), warnAt("tenants[2].keys", "")}},
		{"unknown mode", catalogYAML(chatModel("", ""), byokTenantYAML("byok: always")),
			[]want{errAt("tenants[0].byok", "must be one of off, preferred, required")}},
		{"credential of a provider", catalogYAML(chatModel("", ""), byokTenantYAML("byok: preferred\n    credentials: {a: \"${OPENAI_TENANT}\"}")), nil},
		{"credential of no provider", catalogYAML(chatModel("", ""), byokTenantYAML("credentials: {nope: \"${OPENAI_TENANT}\"}")),
			[]want{errAt("tenants[0].credentials.nope", "names no provider")}},
		{"empty credential", catalogYAML(chatModel("", ""), byokTenantYAML("credentials: {a: \"\"}")),
			[]want{errAt("tenants[0].credentials.a", "required")}},
		{"required without credentials", catalogYAML(chatModel("", ""), byokTenantYAML("byok: required")),
			[]want{warnAt("tenants[0].byok", "can be routed to no provider")}},
		{"literal credential", catalogYAML(chatModel("", ""), byokTenantYAML("credentials: {a: sk-literal-secret-0123456789abcdefgh}")),
			[]want{warnAt("tenants[0].credentials.a", "")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, tt.yaml, env, nil), tt.wants...)
		})
	}
}

func TestCredentialsValidation(t *testing.T) {
	const pg = "storage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	kek := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	env := map[string]string{"DSN": "postgres://db/switchyard", "KEK": kek, "SHORT": "c2hvcnQ=", "VAULT_TOKEN": "hvs.fake-token-0123456789"}
	cp := func(creds string) string { return pg + "control_plane: {enabled: true, credentials: " + creds + "}\n" }
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"none", cp("{}"), nil},
		{"local", cp("{kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"${KEK}\"}, {id: k0, key: \"${KEK}\"}]}}}"), nil},
		{"local without keys", cp("{kms: {backend: local}}"),
			[]want{errAt("control_plane.credentials.kms.local.keys", "at least one key-encryption key")}},
		{"local short key", cp("{kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"${SHORT}\"}]}}}"),
			[]want{errAt("control_plane.credentials.kms.local.keys[0].key", "must decode to 32 bytes, got 5")}},
		{"local not base64", cp("{kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"${DSN}\"}]}}}"),
			[]want{errAt("control_plane.credentials.kms.local.keys[0].key", "must be base64")}},
		{"local unknown active", cp("{kms: {backend: local, local: {active: k2, keys: [{id: k1, key: \"${KEK}\"}]}}}"),
			[]want{errAt("control_plane.credentials.kms.local.active", "must be the id of one of keys")}},
		{"local duplicate ids", cp("{kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"${KEK}\"}, {id: k1, key: \"${KEK}\"}]}}}"),
			[]want{errAt("control_plane.credentials.kms.local.keys[1].id", "duplicate key id")}},
		{"vault", cp("{kms: {backend: vault, vault: {address: \"https://vault:8200\", token: \"${VAULT_TOKEN}\", key: switchyard}}}"), nil},
		{"vault token file", cp("{kms: {backend: vault, vault: {address: \"https://vault:8200\", token_file: /var/run/vault/token, key: switchyard}}}"), nil},
		{"vault without token", cp("{kms: {backend: vault, vault: {address: \"https://vault:8200\", key: switchyard}}}"),
			[]want{errAt("control_plane.credentials.kms.vault.token", "required with backend vault")}},
		{"vault both tokens", cp("{kms: {backend: vault, vault: {address: \"https://vault:8200\", token: \"${VAULT_TOKEN}\", token_file: /t, key: k}}}"),
			[]want{errAt("control_plane.credentials.kms.vault.token_file", "not both")}},
		{"vault bad address", cp("{kms: {backend: vault, vault: {address: \"vault:8200\", token: \"${VAULT_TOKEN}\", key: k}}}"),
			[]want{errAt("control_plane.credentials.kms.vault.address", "absolute http:// or https:// URL")}},
		{"vault address with credentials", cp("{kms: {backend: vault, vault: {address: \"https://u:p@vault\", token: \"${VAULT_TOKEN}\", key: k}}}"),
			[]want{errAt("control_plane.credentials.kms.vault.address", "must not embed credentials")}},
		{"vault key with a slash", cp("{kms: {backend: vault, vault: {address: \"https://vault\", token: \"${VAULT_TOKEN}\", key: a/b}}}"),
			[]want{errAt("control_plane.credentials.kms.vault.key", "Transit key name")}},
		{"aws", cp("{kms: {backend: aws, aws: {key_id: alias/switchyard, region: eu-west-1}}}"), nil},
		{"aws without region", cp("{kms: {backend: aws, aws: {key_id: alias/switchyard}}}"),
			[]want{errAt("control_plane.credentials.kms.aws.region", "an AWS region")}},
		{"aws without key", cp("{kms: {backend: aws, aws: {region: eu-west-1}}}"),
			[]want{errAt("control_plane.credentials.kms.aws.key_id", "required")}},
		{"gcp", cp("{kms: {backend: gcp, gcp: {key: projects/p/locations/global/keyRings/r/cryptoKeys/k}}}"), nil},
		{"gcp bad key", cp("{kms: {backend: gcp, gcp: {key: projects/p/keyRings/r}}}"),
			[]want{errAt("control_plane.credentials.kms.gcp.key", "projects/P/locations/L/keyRings/R/cryptoKeys/K")}},
		{"unknown backend", cp("{kms: {backend: hsm}}"),
			[]want{errAt("control_plane.credentials.kms.backend", "must be one of local, vault, aws, gcp")}},
		{"cache ttl", cp("{cache_ttl: 500ms}"),
			[]want{errAt("control_plane.credentials.cache_ttl", "must be between 1s and 24h0m0s")}},
		{"recheck", cp("{recheck_interval: -1s}"),
			[]want{errAt("control_plane.credentials.recheck_interval", "")}},
		{"kms without the control plane", pg + "control_plane: {credentials: {kms: {backend: local, local: {active: k1, keys: [{id: k1, key: \"${KEK}\"}]}}}}\n",
			[]want{warnAt("control_plane.credentials.kms.backend", "no effect without control_plane.enabled")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := problemsOf(t, "version: 1\n"+tt.yaml, env, nil)
			checkProblems(t, got, tt.wants...)
			for _, p := range got {
				if strings.Contains(p.Message, kek) || strings.Contains(p.Message, "c2hvcnQ") || strings.Contains(p.Message, "hvs.") {
					t.Errorf("a problem echoes a secret: %s", p)
				}
			}
		})
	}
}

func TestCredentialsDefaultsAndRestart(t *testing.T) {
	c := mustLoad(t, "version: 1\ncontrol_plane: {credentials: {kms: {aws: {region: eu-west-1}}}}\n", nil, nil).Config()
	cr := c.ControlPlane.Credentials
	if cr.CacheTTL.Std() != DefaultCredentialCacheTTL || cr.RecheckInterval.Std() != DefaultCredentialRecheck ||
		cr.KMS.Timeout.Std() != DefaultKMSTimeout || cr.KMS.Vault.Mount != "transit" ||
		cr.KMS.AWS.Endpoint != "https://kms.eu-west-1.amazonaws.com" || cr.KMS.AWS.STSEndpoint != "https://sts.eu-west-1.amazonaws.com" ||
		cr.KMS.GCP.Endpoint != DefaultGCPKMSEndpoint {
		t.Errorf("defaults %+v", cr)
	}
	if !slices.Contains(RestartOnly(), "control_plane.credentials") {
		t.Error("control_plane.credentials is not restart-only")
	}
}

// Tenant credentials are secrets: placeholders replace them under
// LoadOptions.SecretPlaceholders, and SecretValues lists them for the log
// scrubber.
func TestTenantCredentialsAreSecrets(t *testing.T) {
	if secretPlaceholder("tenants[3].credentials.openai", true) != placeholderSecret {
		t.Error("a tenant credential gets no placeholder")
	}
	if secretPlaceholder("tenants[3].budgets", true) != "" {
		t.Error("a non-secret path gets a placeholder")
	}
	c := mustLoad(t, catalogYAML(chatModel("", ""), byokTenantYAML("credentials: {a: \"${K}\"}")),
		map[string]string{"K": "sk-tenant-secret-0123456789abcdef"}, nil).Config()
	if !slices.Contains(c.SecretValues(), "sk-tenant-secret-0123456789abcdef") {
		t.Error("SecretValues leaves out a tenant credential")
	}
}

func TestCheckTenantBYOK(t *testing.T) {
	c := checkTenantConfig(t)
	if ps := CheckTenant(c, &Tenant{ID: "t1", BYOK: "maybe"}); len(ps) != 1 || ps[0].Path != "byok" {
		t.Errorf("problems %v", ps)
	}
	if ps := CheckTenant(c, &Tenant{ID: "t1", BYOK: BYOKRequired}); len(ps) != 0 {
		t.Errorf("problems %v", ps)
	}
}

// P16 review A5: a KMS endpoint over plain http to a remote host is an
// error unless insecure_http allows it; loopback and the metadata server
// stay allowed.
func TestKMSOverPlainHTTP(t *testing.T) {
	const pg = "storage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	env := map[string]string{"DSN": "postgres://db/switchyard", "VAULT_TOKEN": "hvs.fake-token-0123456789"}
	vault := func(addr, extra string) string {
		return pg + "control_plane: {enabled: true, credentials: {kms: {backend: vault, vault: {address: \"" + addr +
			"\", token: \"${VAULT_TOKEN}\", key: switchyard" + extra + "}}}}\n"
	}
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"remote http", vault("http://vault.prod.example.com:8200", ""),
			[]want{errAt("control_plane.credentials.kms.vault.address", "plain http to a remote host")}},
		{"remote http allowed", vault("http://vault.prod.example.com:8200", ", insecure_http: true"), nil},
		{"loopback http", vault("http://127.0.0.1:8200", ""), nil},
		{"localhost http", vault("http://localhost:8200", ""), nil},
		{"https", vault("https://vault.prod.example.com:8200", ""), nil},
		{"aws endpoint", pg + "control_plane: {enabled: true, credentials: {kms: {backend: aws, aws: {key_id: alias/x, region: eu-west-1, endpoint: \"http://kms.internal\"}}}}\n",
			[]want{errAt("control_plane.credentials.kms.aws.endpoint", "plain http")}},
		{"gcp metadata is http by design", pg + "control_plane: {enabled: true, credentials: {kms: {backend: gcp, gcp: {key: projects/p/locations/l/keyRings/r/cryptoKeys/k}}}}\n", nil},
		{"previous key ids", pg + "control_plane: {enabled: true, credentials: {kms: {backend: gcp, gcp: {key: projects/p/locations/l/keyRings/r/cryptoKeys/k, previous_key_ids: [nope]}}}}\n",
			[]want{errAt("control_plane.credentials.kms.gcp.previous_key_ids[0]", "must be projects/")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, "version: 1\n"+tt.yaml, env, nil), tt.wants...)
		})
	}
}

func TestAWSChinaEndpoints(t *testing.T) {
	c := mustLoad(t, "version: 1\ncontrol_plane: {credentials: {kms: {aws: {region: cn-north-1}}}}\n", nil, nil).Config()
	if a := c.ControlPlane.Credentials.KMS.AWS; a.Endpoint != "https://kms.cn-north-1.amazonaws.com.cn" || a.STSEndpoint != "https://sts.cn-north-1.amazonaws.com.cn" {
		t.Errorf("endpoints %q %q", a.Endpoint, a.STSEndpoint)
	}
}

// P16 review A31: an alias in aws.previous_key_ids would never match (a
// credential records the key ARN that wrapped it), so it is refused.
func TestPreviousKeyIDsRefuseAliases(t *testing.T) {
	const pg = "storage: {ledger: {driver: postgres, dsn: \"${DSN}\"}}\n"
	env := map[string]string{"DSN": "postgres://db/switchyard"}
	aws := func(prev string) string {
		return pg + "control_plane: {enabled: true, credentials: {kms: {backend: aws, aws: {key_id: \"arn:aws:kms:eu-west-1:111122223333:key/0000aaaa-new\", region: eu-west-1, previous_key_ids: [\"" + prev + "\"]}}}}\n"
	}
	const path = "control_plane.credentials.kms.aws.previous_key_ids[0]"
	tests := []struct {
		name  string
		yaml  string
		wants []want
	}{
		{"alias name", aws("alias/old"), []want{errAt(path, "not an alias")}},
		{"alias ARN", aws("arn:aws:kms:eu-west-1:111122223333:alias/old"), []want{errAt(path, "not an alias")}},
		{"key ARN", aws("arn:aws:kms:eu-west-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"), nil},
		{"key id", aws("1234abcd-12ab-34cd-56ef-1234567890ab"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkProblems(t, problemsOf(t, "version: 1\n"+tt.yaml, env, nil), tt.wants...)
		})
	}
}
