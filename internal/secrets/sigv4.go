package secrets

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// AWS Signature Version 4, in-house (no SDK), as AWS documents it: a
// canonical request of the method, path, query, signed headers and
// payload hash; a string to sign over its hash and the credential scope;
// and an HMAC-SHA256 chain from the secret key down to the scope.

// sigV4Algorithm names the signing algorithm.
const sigV4Algorithm = "AWS4-HMAC-SHA256"

// awsCredentials are AWS access credentials.
type awsCredentials struct {
	AccessKeyID, SecretAccessKey, SessionToken string
	// Expires is when temporary credentials expire, or zero for never.
	Expires time.Time
}

// signV4 signs req, whose body is body, for service in region at now: it
// sets X-Amz-Date, X-Amz-Security-Token for temporary credentials, and
// Authorization. Every header already on req is signed, with the host.
func signV4(req *http.Request, body []byte, c awsCredentials, region, service string, now time.Time) {
	amzDate := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", amzDate)
	if c.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.SessionToken)
	}
	canonical, signed := canonicalRequest(req, body)
	scope := amzDate[:8] + "/" + region + "/" + service + "/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := sigV4Algorithm + "\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := signingKey(c.SecretAccessKey, amzDate[:8], region, service)
	sig := hex.EncodeToString(hmacSHA256(key, toSign))
	req.Header.Set("Authorization", sigV4Algorithm+" Credential="+c.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

// canonicalRequest returns the canonical request of req and its signed
// headers: the host and every header on req but Authorization, lowercased
// and sorted, each value trimmed with its inner runs of spaces collapsed.
func canonicalRequest(req *http.Request, body []byte) (canonical, signed string) {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" {
			continue
		}
		vals := make([]string, len(vs))
		for i, v := range vs {
			vals[i] = strings.Join(strings.Fields(v), " ")
		}
		headers[lk] = strings.Join(vals, ",")
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	slices.Sort(names)
	var hb strings.Builder
	for _, k := range names {
		hb.WriteString(k + ":" + headers[k] + "\n")
	}
	signed = strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	payload := sha256.Sum256(body)
	canonical = req.Method + "\n" + path + "\n" + canonicalQuery(req.URL.Query()) + "\n" + hb.String() + "\n" + signed + "\n" + hex.EncodeToString(payload[:])
	return canonical, signed
}

// canonicalQuery encodes q sorted by name, then value, with RFC 3986
// escaping.
func canonicalQuery(q url.Values) string {
	var parts []string
	for k, vs := range q {
		for _, v := range vs {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, "&")
}

// awsEscape escapes s as SigV4 wants: everything but A-Z, a-z, 0-9, '-',
// '.', '_' and '~'.
func awsEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(s), "+", "%20"), "%7E", "~")
}

// signingKey derives the SigV4 signing key of secret for date (YYYYMMDD),
// region and service.
func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
