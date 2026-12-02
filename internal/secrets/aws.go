package secrets

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"switchyard/internal/config"
)

// credentialMargin is how long before their expiry temporary credentials
// and access tokens are renewed.
const credentialMargin = 5 * time.Minute

// The AWS KMS JSON API.
const (
	awsJSONType      = "application/x-amz-json-1.1"
	awsTargetEncrypt = "TrentService.Encrypt"
	awsTargetDecrypt = "TrentService.Decrypt"
	awsService       = "kms"
	stsVersion       = "2011-06-15"
	stsDuration      = 3600
)

// awsKMS is the AWS KMS backend: the Encrypt and Decrypt actions of the
// JSON API, signed with Signature Version 4. The credentials come from
// AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN, or,
// without them, from EKS web identity: AWS_ROLE_ARN and the token in
// AWS_WEB_IDENTITY_TOKEN_FILE exchanged with STS's
// AssumeRoleWithWebIdentity, cached until shortly before they expire, and
// dropped at once when KMS refuses them (an expired or revoked session).
// The Binding is the encryption context. A key id is the key ARN KMS
// reports. Unwrap uses only keys the operator chose (see allowed): with
// key_id a key ARN or key id, that key or one of previous_key_ids; with
// key_id an alias, any key of the alias's account and region, since
// re-pointing the alias (AWS's manual rotation) must keep the
// credentials under its previous key working, or one of
// previous_key_ids.
type awsKMS struct {
	h             *httpCaller
	keyID, region string
	endpoint, sts string
	previous      []string
	getenv        func(string) string
	readFile      func(string) ([]byte, error)
	now           func() time.Time
	secrets       *secretSeen
	// alias is set when key_id names an alias (alias/name or its ARN).
	alias bool

	mu                sync.Mutex
	cached            awsCredentials
	stsFailedUntil    time.Time
	stsFailure        error
	webIdentitySerial int
	// account is the AWS account of the alias: from its ARN, else learned
	// from an Encrypt's answer (the key ARN it reports).
	account string
	// probing is the alias probe in progress, which concurrent callers
	// wait for (see probeAlias).
	probing *awsProbe
	// deniedReassume is when a permission error last made the backend
	// assume the role again (see post).
	deniedReassume time.Time
}

// deniedReassumeEvery bounds how often a permission error makes the
// backend assume its role again (P16 review A32).
const deniedReassumeEvery = time.Minute

// awsProbe is an Encrypt made to learn the key an alias names.
type awsProbe struct {
	done chan struct{}
	arn  string
	err  error
}

// awsProbeContext is the encryption context of the alias probe: values
// are non-empty, which KMS may require.
var awsProbeContext = map[string]string{"switchyard": "key-probe"}

func newAWS(cfg config.AWSKMS, h *httpCaller, o Options) *awsKMS {
	a := &awsKMS{
		h: h, keyID: cfg.KeyID, region: cfg.Region,
		endpoint: strings.TrimRight(cfg.Endpoint, "/") + "/", sts: strings.TrimRight(cfg.STSEndpoint, "/") + "/",
		previous: cfg.PreviousKeyIDs, getenv: o.Getenv, readFile: o.ReadFile, now: o.Now, secrets: &secretSeen{on: o.OnSecret},
	}
	if strings.HasPrefix(cfg.KeyID, "alias/") {
		a.alias = true
	} else if arn, ok := parseKMSARN(cfg.KeyID); ok && strings.HasPrefix(arn.resource, "alias/") {
		a.alias, a.account = true, arn.account
	}
	return a
}

// Name implements KMS.
func (a *awsKMS) Name() string { return config.KMSAWS }

// ActiveKeyID implements KMS: key_id as configured.
func (a *awsKMS) ActiveKeyID() string { return a.keyID }

// credentials returns the credentials to sign with. refused, when set, is
// the access key id KMS just refused: cached temporary credentials with
// that id are dropped and assumed again.
func (a *awsKMS) credentials(ctx context.Context, refused string) (awsCredentials, bool, error) {
	if id, secret := a.getenv("AWS_ACCESS_KEY_ID"), a.getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" {
		tok := a.getenv("AWS_SESSION_TOKEN")
		a.secrets.tell(secret)
		a.secrets.tell(tok)
		return awsCredentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: tok}, false, nil
	}
	role, file := a.getenv("AWS_ROLE_ARN"), a.getenv("AWS_WEB_IDENTITY_TOKEN_FILE")
	if role == "" || file == "" {
		return awsCredentials{}, false, a.h.failed(OpToken, "no AWS credentials: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or AWS_ROLE_ARN and AWS_WEB_IDENTITY_TOKEN_FILE")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if refused != "" && a.cached.AccessKeyID == refused {
		a.cached = awsCredentials{}
		a.stsFailedUntil = time.Time{}
	}
	if a.cached.AccessKeyID != "" && now.Before(a.cached.Expires.Add(-credentialMargin)) {
		return a.cached, true, nil
	}
	if now.Before(a.stsFailedUntil) {
		return awsCredentials{}, true, a.stsFailure
	}
	c, err := a.assumeRole(ctx, role, file)
	if err != nil {
		// A failure is remembered briefly, so a burst does not hammer STS;
		// not one caused by the caller's own context, which says nothing
		// of STS.
		if !callerGone(ctx, err) {
			a.stsFailedUntil, a.stsFailure = now.Add(time.Second), err
		}
		return awsCredentials{}, true, err
	}
	a.cached = c
	return c, true, nil
}

// assumeRole exchanges the web identity token for temporary credentials.
// The call is not signed: the token authenticates it.
func (a *awsKMS) assumeRole(ctx context.Context, role, file string) (awsCredentials, error) {
	tok, err := a.readFile(file)
	if err != nil || len(tok) == 0 {
		return awsCredentials{}, a.h.failed(OpToken, "could not read AWS_WEB_IDENTITY_TOKEN_FILE")
	}
	a.webIdentitySerial++
	form := url.Values{
		"Action": {"AssumeRoleWithWebIdentity"}, "Version": {stsVersion}, "RoleArn": {role},
		"RoleSessionName":  {"switchyard-" + strconv.FormatInt(a.now().Unix(), 10) + "-" + strconv.Itoa(a.webIdentitySerial)},
		"WebIdentityToken": {strings.TrimSpace(string(tok))}, "DurationSeconds": {strconv.Itoa(stsDuration)},
	}
	clear(tok)
	body := []byte(form.Encode())
	defer clear(body)
	var c awsCredentials
	err = a.h.do(ctx, call{op: OpToken, method: http.MethodPost, url: a.sts, body: body,
		header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/xml"}}}, nil, func(data []byte) bool {
		var out struct {
			Result struct {
				Credentials struct {
					AccessKeyID     string    `xml:"AccessKeyId"`
					SecretAccessKey string    `xml:"SecretAccessKey"`
					SessionToken    string    `xml:"SessionToken"`
					Expiration      time.Time `xml:"Expiration"`
				} `xml:"Credentials"`
			} `xml:"AssumeRoleWithWebIdentityResult"`
		}
		if xml.Unmarshal(data, &out) != nil || out.Result.Credentials.AccessKeyID == "" || out.Result.Credentials.SecretAccessKey == "" {
			return false
		}
		r := out.Result.Credentials
		c = awsCredentials{AccessKeyID: r.AccessKeyID, SecretAccessKey: r.SecretAccessKey, SessionToken: r.SessionToken, Expires: r.Expiration}
		return true
	})
	return c, err
}

// awsRefused reports whether a KMS error says the credentials themselves
// are bad (an expired or unknown session, a signature by an unknown key):
// such credentials are dropped and the call retried once with fresh ones.
// A permission error (AccessDeniedException, another 403) is not one: the
// session is usually sound and the role may not use that key, so it
// makes the backend assume the role again at most once a minute
// (mayReassume; P16 reviews A24, A32).
func awsRefused(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Reason {
	case "ExpiredTokenException", "ExpiredToken", "UnrecognizedClientException", "InvalidSignatureException",
		"IncompleteSignature", "IncompleteSignatureException", "InvalidClientTokenId":
		return true
	}
	return e.Status == http.StatusUnauthorized
}

// post calls the KMS action target with body and hands the answer to
// decode. When KMS refuses temporary credentials, they are assumed again
// and the call is retried once.
func (a *awsKMS) post(ctx context.Context, op, target string, body []byte, decode func([]byte) bool) error {
	refused := ""
	for attempt := 0; ; attempt++ {
		creds, temporary, err := a.credentials(ctx, refused)
		if err != nil {
			return err
		}
		now := a.now()
		err = a.h.do(ctx, call{
			op: op, method: http.MethodPost, url: a.endpoint, body: body,
			header: http.Header{"Content-Type": {awsJSONType}, "X-Amz-Target": {target}},
			sign: func(req *http.Request, body []byte) error {
				signV4(req, body, creds, a.region, awsService, now)
				return nil
			},
		}, awsReason, decode)
		if err != nil && temporary && attempt == 0 && (awsRefused(err) || awsDenied(err) && a.mayReassume()) {
			refused = creds.AccessKeyID
			continue
		}
		return err
	}
}

// awsDenied reports whether a KMS error is a permission error
// (AccessDeniedException, another 403).
func awsDenied(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Reason == "AccessDeniedException" || e.Status == http.StatusForbidden)
}

// mayReassume reports whether a permission error may make the backend
// assume its role again now, and if so records it: at most once a
// deniedReassumeEvery (P16 review A32). A permission error is usually the
// key policy or IAM, which a new session does not change, so it must not
// cost an STS call per KMS call; but IAM's "revoke active sessions"
// answers AccessDeniedException to calls signed with an older session,
// and only a new session recovers from it, within a minute.
func (a *awsKMS) mayReassume() bool {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.deniedReassume.IsZero() && now.Sub(a.deniedReassume) < deniedReassumeEvery {
		return false
	}
	a.deniedReassume = now
	return true
}

// awsReason is the AWS error type of a failed answer ("AccessDeniedException"),
// when it is a safe identifier.
func awsReason(_ int, body []byte) string {
	var e struct {
		Type string `json:"__type"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	t := e.Type
	if i := strings.LastIndexByte(t, '#'); i >= 0 {
		t = t[i+1:]
	}
	return safeCode(t)
}

// awsEncryptRequest is an Encrypt request: Plaintext marshals as base64
// into the request body only, which is cleared.
type awsEncryptRequest struct {
	KeyID             string            `json:"KeyId"`
	Plaintext         []byte            `json:"Plaintext"`
	EncryptionContext map[string]string `json:"EncryptionContext"`
}

// encrypt calls Encrypt with the encryption context ec and returns the
// blob and the key ARN KMS reports. With key_id an alias, that ARN also
// tells the alias's account, when its ARN did not.
func (a *awsKMS) encrypt(ctx context.Context, op string, dek []byte, ec map[string]string) ([]byte, string, error) {
	raw, err := json.Marshal(awsEncryptRequest{KeyID: a.keyID, Plaintext: dek, EncryptionContext: ec})
	if err != nil {
		return nil, "", a.h.failed(op, "could not encode the request")
	}
	defer clear(raw)
	var out struct {
		CiphertextBlob []byte `json:"CiphertextBlob"`
		KeyID          string `json:"KeyId"`
	}
	err = a.post(ctx, op, awsTargetEncrypt, raw, func(data []byte) bool {
		return json.Unmarshal(data, &out) == nil && len(out.CiphertextBlob) > 0 && out.KeyID != ""
	})
	if err != nil {
		return nil, "", err
	}
	if arn, ok := parseKMSARN(out.KeyID); ok && a.alias {
		a.mu.Lock()
		if a.account == "" {
			a.account = arn.account
		}
		a.mu.Unlock()
	}
	return out.CiphertextBlob, out.KeyID, nil
}

// Wrap implements KMS: Encrypt with the Binding as encryption context.
func (a *awsKMS) Wrap(ctx context.Context, dek []byte, b Binding) ([]byte, string, error) {
	return a.encrypt(ctx, OpWrap, dek, b.Context())
}

// probeAlias learns the key ARN the alias names now, with an Encrypt of a
// throwaway key (AWS KMS has no cheaper call that resolves an alias with
// only the Encrypt and Decrypt permissions). Concurrent callers share one
// probe. Its failure is the KMS's (unavailable, throttled), returned as
// such: never an unknown key.
func (a *awsKMS) probeAlias(ctx context.Context) (string, error) {
	a.mu.Lock()
	if p := a.probing; p != nil {
		a.mu.Unlock()
		select {
		case <-p.done:
			return p.arn, p.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	p := &awsProbe{done: make(chan struct{})}
	a.probing = p
	a.mu.Unlock()
	// Shared, so it does not end with the caller that started it; the
	// KMS timeout bounds it.
	dek := make([]byte, DEKBytes)
	_, p.arn, p.err = a.encrypt(context.WithoutCancel(ctx), OpWrap, dek, awsProbeContext)
	a.mu.Lock()
	a.probing = nil
	a.mu.Unlock()
	close(p.done)
	return p.arn, p.err
}

// ResolveActiveKey returns the key ARN that new data keys are wrapped
// under now: key_id itself when it names a key, or, for an alias, the key
// it names at this moment (a fresh probe, so that a rewrap compares
// against the alias's current target, re-pointed or not).
func (a *awsKMS) ResolveActiveKey(ctx context.Context) (string, error) {
	if !a.alias {
		return a.keyID, nil
	}
	return a.probeAlias(ctx)
}

// kmsARN is a parsed KMS ARN, arn:PARTITION:kms:REGION:ACCOUNT:RESOURCE.
type kmsARN struct{ partition, region, account, resource string }

// parseKMSARN parses s as a KMS key or alias ARN.
func parseKMSARN(s string) (kmsARN, bool) {
	parts := strings.SplitN(s, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "kms" || parts[3] == "" || parts[4] == "" || parts[5] == "" {
		return kmsARN{}, false
	}
	return kmsARN{partition: parts[1], region: parts[3], account: parts[4], resource: parts[5]}, true
}

// sameKey reports whether stored, a key ARN from a Sealed, is the key
// that ref names: the same ARN, or, for a bare key id, the key of that id
// in the configured region.
func (a *awsKMS) sameKey(stored, ref string) bool {
	if stored == ref {
		return true
	}
	if strings.HasPrefix(ref, "arn:") || strings.HasPrefix(ref, "alias/") {
		return false
	}
	arn, ok := parseKMSARN(stored)
	return ok && arn.region == a.region && arn.resource == "key/"+ref
}

// allowed reports whether keyID, a Sealed's key ARN, is a key Unwrap may
// use (P16 review A21): one of previous_key_ids; with key_id a key ARN or
// key id, that key; with key_id an alias, any key of the alias's account
// in the configured region. When the alias's ARN does not say its account
// and no Encrypt told it yet, a probe learns it; the probe's failure is
// returned (the KMS's, not an unknown key). Anything else fails closed: a
// row pointing at a key of someone else's choosing is refused.
func (a *awsKMS) allowed(ctx context.Context, keyID string) (bool, error) {
	for _, p := range a.previous {
		if a.sameKey(keyID, p) {
			return true, nil
		}
	}
	if !a.alias {
		return a.sameKey(keyID, a.keyID), nil
	}
	arn, ok := parseKMSARN(keyID)
	if !ok || arn.region != a.region || !strings.HasPrefix(arn.resource, "key/") {
		return false, nil
	}
	a.mu.Lock()
	account := a.account
	a.mu.Unlock()
	if account == "" {
		learned, err := a.probeAlias(ctx)
		if err != nil {
			return false, err
		}
		target, ok := parseKMSARN(learned)
		if !ok {
			return false, a.h.failed(OpUnwrap, "the alias probe reported no key ARN")
		}
		account = target.account
	}
	return arn.account == account, nil
}

// Unwrap implements KMS: Decrypt with the Binding as encryption context,
// and keyID, which KMS checks the ciphertext against.
func (a *awsKMS) Unwrap(ctx context.Context, wrapped []byte, keyID string, b Binding) ([]byte, error) {
	ok, err := a.allowed(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &Error{Backend: config.KMSAWS, Op: OpUnwrap, Reason: "the key id is not key_id, a key of its alias's account, or one of previous_key_ids", err: ErrUnknownKey}
	}
	raw, err := json.Marshal(map[string]any{"CiphertextBlob": wrapped, "KeyId": keyID, "EncryptionContext": b.Context()})
	if err != nil {
		return nil, a.h.failed(OpUnwrap, "could not encode the request")
	}
	var dek []byte
	err = a.post(ctx, OpUnwrap, awsTargetDecrypt, raw, func(data []byte) bool {
		var out struct {
			Plaintext []byte `json:"Plaintext"`
		}
		ok := json.Unmarshal(data, &out) == nil && len(out.Plaintext) > 0
		dek = out.Plaintext
		return ok
	})
	if err != nil {
		clear(dek)
		return nil, err
	}
	return dek, nil
}
