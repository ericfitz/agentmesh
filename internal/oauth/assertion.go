package oauth

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/secret"
)

const (
	// AssertionTypeJWTBearer is the RFC 7523 client_assertion_type URN.
	AssertionTypeJWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" //nolint:gosec // RFC 7523 URN, not a credential

	// AssertionSkew is the allowed forward clock skew for iat and nbf (identity-28).
	AssertionSkew = 60 * time.Second

	authMethodJWT        = "private_key_jwt" //nolint:gosec // OAuth 2.0 auth method name, not a secret
	maxAssertionBytes    = 8192
	maxAssertionLifetime = 5 * time.Minute
	maxJTIBytes          = 256
	maxAssertionKidBytes = 128

	// maxUnixTimestamp caps numeric date claims to 9999-12-31T23:59:59Z so
	// values like 1e30 or out-of-range int64s are rejected cleanly.
	maxUnixTimestamp = int64(253402300799)
)

// Claims holds the verified claims of a private_key_jwt client assertion
// (identity-28, RFC 7523).
type Claims struct {
	Iss, Sub string
	Aud      string     // the single accepted audience value
	Exp, Iat time.Time  // UTC integer seconds
	Nbf      *time.Time // nil when absent
	Jti      string
}

// VerifyAssertion verifies a compact-serialized JWS client assertion against
// keys and checks every claim required by identity-28 against now (the
// database clock), issuer, and tokenEndpoint.
//
// Per ADR 0006, go-jose v4 is used solely via ParseSignedCompact and Verify
// with validated standard-library public keys built by credential.ParsePublicKey;
// every parse, header, signature, and claim failure returns ErrClient without
// echoing go-jose error strings.
func VerifyAssertion(raw secret.String, clientID string, keys []credential.JWK, now time.Time, issuer, tokenEndpoint string) (Claims, error) {
	if clientID == "" || len(keys) == 0 {
		return Claims{}, ErrClient
	}
	s := raw.Reveal()
	if len(s) == 0 || len(s) > maxAssertionBytes {
		return Claims{}, ErrClient
	}

	// 1. Pre-check compact framing, strict base64url alphabet (no \r/\n), and
	//    canonical base64url encoding on all three segments before calling go-jose.
	dot1 := strings.IndexByte(s, '.')
	if dot1 <= 0 {
		return Claims{}, ErrClient
	}
	rest := s[dot1+1:]
	dot2 := strings.IndexByte(rest, '.')
	if dot2 <= 0 || dot2 == len(rest)-1 {
		return Claims{}, ErrClient
	}
	hdrB64 := s[:dot1]
	payB64 := rest[:dot2]
	sigB64 := rest[dot2+1:]
	if strings.IndexByte(sigB64, '.') >= 0 {
		return Claims{}, ErrClient
	}

	hdrBytes, ok := decodeStrictB64URL(hdrB64)
	if !ok {
		return Claims{}, ErrClient
	}
	if _, ok := decodeStrictB64URL(payB64); !ok {
		return Claims{}, ErrClient
	}
	sigBytes, ok := decodeStrictB64URL(sigB64)
	if !ok {
		return Claims{}, ErrClient
	}

	// 2. Strict protected header validation (ADR 0006 condition 2): valid UTF-8,
	//    strict JSON object with no duplicate keys or trailing bytes, exact
	//    case-sensitive allow-list of {alg, kid, typ} only.
	alg, kid, hasKid, ok := parseProtectedHeader(hdrBytes)
	if !ok {
		return Claims{}, ErrClient
	}

	// Both EdDSA (Ed25519) and ES256 (P-256 r||s) require exactly 64-byte raw signatures.
	if len(sigBytes) != 64 {
		return Claims{}, ErrClient
	}

	// 3. Parse compact JWS with explicit two-algorithm allow-list (ADR 0006).
	jws, err := jose.ParseSignedCompact(s, []jose.SignatureAlgorithm{jose.EdDSA, jose.ES256})
	if err != nil {
		return Claims{}, ErrClient
	}

	// 4. Verify signature strictly against matching registered key(s).
	var verifiedPayload []byte
	verified, tried := false, false
	for _, k := range keys {
		if k.Alg != alg {
			continue
		}
		if hasKid && k.Kid != kid {
			continue
		}
		pub, perr := credential.ParsePublicKey(k)
		if perr != nil {
			continue
		}
		tried = true
		payload, verr := verifyJWS(jws, pub)
		if verr == nil {
			verifiedPayload = payload
			verified = true
			break
		}
	}
	if !verified {
		if !tried {
			dummyVerify(jws, alg)
		}
		return Claims{}, ErrClient
	}

	// 5. Decode and validate claims strictly (ADR 0006 condition 5, identity-28).
	claims, ok := parseAndCheckClaims(verifiedPayload, clientID, now.UTC(), issuer, tokenEndpoint)
	if !ok {
		return Claims{}, ErrClient
	}
	return claims, nil
}

// verifyJWS is the signature verification; a test replaces it to count calls.
var verifyJWS = func(jws *jose.JSONWebSignature, key any) ([]byte, error) { return jws.Verify(key) }

// dummyVerify spends one verification when no registered key matched the
// header's alg and kid, so that failure costs what a wrong signature costs.
// Its result is discarded.
func dummyVerify(jws *jose.JSONWebSignature, alg string) {
	for _, k := range dummyKeys {
		if k.Alg != alg {
			continue
		}
		if pub, err := credential.ParsePublicKey(k); err == nil {
			_, _ = verifyJWS(jws, pub)
		}
	}
}

func decodeStrictB64URL(seg string) ([]byte, bool) {
	if len(seg) == 0 {
		return nil, false
	}
	if !credential.Base64URL(seg) {
		return nil, false
	}
	out, err := base64.RawURLEncoding.Strict().DecodeString(seg)
	if err != nil {
		return nil, false
	}
	return out, true
}

func parseProtectedHeader(raw []byte) (alg, kid string, hasKid, ok bool) {
	members, ok := parseAssertionObject(raw)
	if !ok {
		return "", "", false, false
	}
	var hasAlg bool
	for k, val := range members {
		switch k {
		case "alg":
			s, isStr := val.(string)
			if !isStr || (s != string(jose.EdDSA) && s != string(jose.ES256)) {
				return "", "", false, false
			}
			alg = s
			hasAlg = true
		case "kid":
			s, isStr := val.(string)
			if !isStr || len(s) == 0 || len(s) > maxAssertionKidBytes {
				return "", "", false, false
			}
			kid = s
			hasKid = true
		case "typ":
			if _, isStr := val.(string); !isStr {
				return "", "", false, false
			}
		default:
			// Refuse any other header parameter (jwk, jku, x5c, x5u, crit, b64,
			// zip, nonce, case-variants such as "ALG", etc.) regardless of value.
			return "", "", false, false
		}
	}
	if !hasAlg {
		return "", "", false, false
	}
	return alg, kid, hasKid, true
}

func parseAndCheckClaims(raw []byte, clientID string, now time.Time, issuer, tokenEndpoint string) (Claims, bool) {
	members, ok := parseAssertionObject(raw)
	if !ok {
		return Claims{}, false
	}

	iss, ok := members["iss"].(string)
	if !ok || iss != clientID {
		return Claims{}, false
	}
	sub, ok := members["sub"].(string)
	if !ok || sub != clientID {
		return Claims{}, false
	}

	audVal, hasAud := members["aud"]
	if !hasAud {
		return Claims{}, false
	}
	var aud string
	switch v := audVal.(type) {
	case string:
		aud = v
	case []any:
		if len(v) != 1 {
			return Claims{}, false
		}
		s, isStr := v[0].(string)
		if !isStr {
			return Claims{}, false
		}
		aud = s
	default:
		return Claims{}, false
	}
	audMatched := (issuer != "" && aud == issuer) || (tokenEndpoint != "" && aud == tokenEndpoint)
	if !audMatched {
		return Claims{}, false
	}

	exp, ok := parseNumericDate(members["exp"])
	if !ok {
		return Claims{}, false
	}
	iat, ok := parseNumericDate(members["iat"])
	if !ok {
		return Claims{}, false
	}

	var nbfPtr *time.Time
	if nbfRaw, hasNbf := members["nbf"]; hasNbf {
		nbf, nok := parseNumericDate(nbfRaw)
		if !nok {
			return Claims{}, false
		}
		if nbf.After(now.Add(AssertionSkew)) {
			return Claims{}, false
		}
		nbfPtr = &nbf
	}

	jti, ok := members["jti"].(string)
	if !ok || len(jti) == 0 || len(jti) > maxJTIBytes || strings.IndexByte(jti, 0) >= 0 {
		return Claims{}, false
	}

	if !exp.After(now) {
		return Claims{}, false
	}
	if exp.After(iat.Add(maxAssertionLifetime)) {
		return Claims{}, false
	}
	if iat.After(now.Add(AssertionSkew)) {
		return Claims{}, false
	}

	return Claims{
		Iss: iss,
		Sub: sub,
		Aud: aud,
		Exp: exp,
		Iat: iat,
		Nbf: nbfPtr,
		Jti: jti,
	}, true
}

func parseNumericDate(v any) (time.Time, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	s := num.String()
	if len(s) == 0 || strings.ContainsAny(s, ".eE") {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil || sec < 0 || sec > maxUnixTimestamp {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).UTC(), true
}

const maxAssertionJSONDepth = 16

// parseAssertionObject is parseJSONObject with a nesting limit.
func parseAssertionObject(raw []byte) (map[string]any, bool) {
	m, ok := parseJSONObject(raw)
	if !ok || !withinDepth(m, maxAssertionJSONDepth) {
		return nil, false
	}
	return m, true
}

func withinDepth(v any, left int) bool {
	if left < 0 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			if !withinDepth(e, left-1) {
				return false
			}
		}
	case []any:
		for _, e := range x {
			if !withinDepth(e, left-1) {
				return false
			}
		}
	}
	return true
}
