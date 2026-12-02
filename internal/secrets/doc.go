// Package secrets protects the tenants' own provider API keys (bring your
// own key, DESIGN §16.2) with envelope encryption, and turns a stored
// credential back into its key when a request needs it.
//
// Each credential is sealed under a fresh 256-bit data key (DEK) with
// AES-256-GCM and a random 96-bit nonce; the additional authenticated
// data binds the ciphertext to its tenant, credential id and provider
// (Binding), so a ciphertext copied to another row does not open. The DEK
// is then wrapped by a key-encryption key (KEK) held in a KMS, and only
// the ciphertext, the nonce, the wrapped DEK, the KMS backend and the
// KEK's id are stored (Sealed). The plaintext key never leaves the
// process: it lives in a CredentialResolver's cache, per replica, for a
// TTL.
//
// Four KMS backends implement KMS, all over net/http with the standard
// library's crypto and no cloud SDK (DESIGN §17.1): local (KEKs from the
// configuration, with several ids for rotation), vault (HashiCorp Vault's
// Transit engine), aws (AWS KMS, signed with Signature Version 4, with
// credentials from the environment or EKS web identity) and gcp (Cloud
// KMS, with tokens from the metadata server or a service-account key
// file). Every call has a timeout and a bounded response, follows no
// redirect, and fails with an *Error that names the backend, the
// operation and the HTTP status only: never a token, a key, a signed
// header or a response body.
//
// Go cannot guarantee that a secret is wiped from memory: strings are
// immutable and the garbage collector may copy values. Data keys are
// zeroed after use where the code holds the only copy, which narrows the
// window but is not a guarantee.
package secrets
