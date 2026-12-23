// Package bootstrapfile parses and validates a server bootstrap YAML file
// (identity-61 to identity-68, ADR 0005 Decision 31). It performs no database
// I/O and never places a secret value in any error string.
package bootstrapfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/secret"
)

const (
	maxFileBytes        = 1 << 20 // 1 MiB
	maxPathBytes        = 4096
	maxListItems        = 1000
	maxACLEntries       = 100
	maxChannelBytes     = 256
	maxChannelSegs      = 4
	maxEnrollUses       = 1000
	minExpiresInSec     = 1
	maxExpiresInSec     = 604800 // 7 days (ADR 0005 Decision 31)
	defaultExpiresIn    = 300    // 5 minutes (ADR 0005 Decision 31)
	minSecretTail       = 43     // 256 bits in unpadded base64url
	maxSecretBytes      = 256    // matches CreateAgent & enrollTokenMaxLen
	maxEnrollTokenBytes = 256    // matches identities store enrollTokenMaxLen
	maxEchoBytes        = 64     // caps file content echoed in EntryError
)

// File is a parsed and validated bootstrap file.
type File struct {
	Label      string // the configured path; log-05's label
	Scopes     []string
	Identities []Identity
	Admins     []string // identity names declared in Identities
	Tokens     []Token
	Channels   []Channel
}

// Identity is an agent identity declared in the bootstrap file.
type Identity struct {
	Name, Scope string
	Secret      secret.String // read from secret_file
	Keys        []credential.JWK
}

// Token is an enrollment token declared in the bootstrap file.
type Token struct {
	Label               string
	Value               secret.String
	Uses                int
	Lifetime            time.Duration // ADR 0005 Decision 31 (1s to 7d, default 5m)
	Scope, IdentityName string
}

// ACLEntry is one channel ACL entry declared in the bootstrap file.
type ACLEntry struct {
	Principal   string
	Group       bool
	Permissions access.Permissions
}

// Channel is a chat channel declared in the bootstrap file.
type Channel struct {
	Name       string
	DefaultACL bool
	ACL        []ACLEntry
}

// EntryError names the failing entry and why it was refused (identity-65).
// Its Reason never carries any secret value.
type EntryError struct{ Entry, Reason string }

func (e *EntryError) Error() string {
	if e.Entry == "" {
		return "bootstrap: " + e.Reason
	}
	return fmt.Sprintf("bootstrap: %s: %s", e.Entry, e.Reason)
}

func entryErr(entry, reason string) error { return &EntryError{Entry: entry, Reason: reason} }

// truncateEcho bounds untrusted file text included in error messages so a
// malformed key or permission cannot bloat startup errors.
func truncateEcho(s string) string {
	if len(s) <= maxEchoBytes {
		return s
	}
	cut := maxEchoBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// Load reads, parses, and validates the bootstrap YAML file at path.
// It reads at most 1 MiB, accepts one YAML document with known keys only,
// refuses anchors, aliases, merge keys, and duplicate keys, validates every
// bound in docs/contract/identity.md and ADR 0005 Decision 31, and loads
// secret_file and token_file values via secret.ReadLine.
func Load(path string) (File, error) {
	if !validPath(path) {
		return File{}, entryErr("bootstrap_file", "path must be a non-empty line of at most 4096 bytes")
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return File{}, entryErr("bootstrap_file", "cannot be read")
	}
	f, err := os.Open(path) //nolint:gosec // the operator names the bootstrap file
	if err != nil {
		return File{}, entryErr("bootstrap_file", "cannot be read")
	}
	defer func() { _ = f.Close() }()
	fi2, err := f.Stat()
	if err != nil || !fi2.Mode().IsRegular() {
		return File{}, entryErr("bootstrap_file", "cannot be read")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return File{}, entryErr("bootstrap_file", "cannot be read")
	}
	if len(data) > maxFileBytes {
		return File{}, entryErr("bootstrap_file", "exceeds 1 MiB limit")
	}
	return Parse(path, data)
}

// Parse parses bootstrap YAML bytes with label as File.Label.
func Parse(label string, data []byte) (File, error) {
	return parseWithReader(label, data, secret.ReadLine)
}

func parseWithReader(label string, data []byte, readSecret func(string) (secret.String, error)) (File, error) {
	if !validPath(label) {
		return File{}, entryErr("bootstrap_file", "path must be a non-empty line of at most 4096 bytes")
	}
	if len(data) > maxFileBytes {
		return File{}, entryErr("bootstrap_file", "exceeds 1 MiB limit")
	}
	if !utf8.Valid(data) {
		return File{}, entryErr("bootstrap_file", "not valid UTF-8")
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return File{}, entryErr("bootstrap_file", "empty YAML document")
		}
		return File{}, entryErr("bootstrap_file", "invalid YAML")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return File{}, entryErr("bootstrap_file", "multiple YAML documents are not allowed")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return File{}, entryErr("bootstrap_file", "expected one YAML document")
	}
	root := doc.Content[0]
	if err := hardenYAML(root, ""); err != nil {
		return File{}, err
	}
	if root.Kind != yaml.MappingNode {
		return File{}, entryErr("bootstrap_file", "top-level YAML value must be a mapping")
	}

	fields, err := mappingFields(root, "bootstrap_file")
	if err != nil {
		return File{}, err
	}

	allowedTop := map[string]bool{
		"version":           true,
		"users":             true,
		"admins":            true,
		"scopes":            true,
		"identities":        true,
		"enrollment_tokens": true,
		"channels":          true,
	}
	for k := range fields {
		if !allowedTop[k] {
			return File{}, entryErr("bootstrap_file", fmt.Sprintf("unknown key %q", truncateEcho(k)))
		}
	}

	verNode, ok := fields["version"]
	if !ok {
		return File{}, entryErr("version", "required")
	}
	ver, ok := strictInt(verNode)
	if !ok || ver != 1 {
		return File{}, entryErr("version", "must be integer 1")
	}

	if _, hasUsers := fields["users"]; hasUsers {
		return File{}, entryErr("users", "not implemented in this slice")
	}

	out := File{Label: label}

	if n, ok := fields["scopes"]; ok {
		scopes, err := parseScopes(n)
		if err != nil {
			return File{}, err
		}
		out.Scopes = scopes
	}

	declaredIdentities := map[string]bool{}
	declaredByName := map[string]Identity{}
	if n, ok := fields["identities"]; ok {
		ids, err := parseIdentities(n, readSecret)
		if err != nil {
			return File{}, err
		}
		for _, id := range ids {
			declaredIdentities[id.Name] = true
			declaredByName[id.Name] = id
		}
		out.Identities = ids
	}

	if n, ok := fields["admins"]; ok {
		admins, err := parseAdmins(n, declaredByName)
		if err != nil {
			return File{}, err
		}
		out.Admins = admins
	}

	if n, ok := fields["enrollment_tokens"]; ok {
		toks, err := parseTokens(n, readSecret)
		if err != nil {
			return File{}, err
		}
		out.Tokens = toks
	}

	if n, ok := fields["channels"]; ok {
		chs, err := parseChannels(n, declaredIdentities)
		if err != nil {
			return File{}, err
		}
		out.Channels = chs
	}

	return out, nil
}

// hardenYAML walks every node refusing anchors, aliases, merge keys, and
// duplicate keys inside any mapping.
func hardenYAML(n *yaml.Node, ctx string) error {
	if n == nil {
		return nil
	}
	if n.Anchor != "" {
		return entryErr(ctx, "YAML anchors are not allowed")
	}
	if n.Kind == yaml.AliasNode {
		return entryErr(ctx, "YAML aliases are not allowed")
	}
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			vn := n.Content[i+1]
			if kn.Anchor != "" || kn.Kind == yaml.AliasNode {
				return entryErr(ctx, "YAML anchors and aliases are not allowed")
			}
			if kn.Kind != yaml.ScalarNode || kn.Tag == "!!merge" || kn.Value == "<<" {
				return entryErr(ctx, "YAML merge or non-string mapping keys are not allowed")
			}
			if kn.Tag != "!!str" {
				return entryErr(ctx, fmt.Sprintf("mapping key %q must be a string", truncateEcho(kn.Value)))
			}
			if seen[kn.Value] {
				return entryErr(ctx, fmt.Sprintf("duplicate key %q", truncateEcho(kn.Value)))
			}
			seen[kn.Value] = true
			childCtx := truncateEcho(kn.Value)
			if ctx != "" {
				childCtx = ctx + "." + childCtx
			}
			if err := hardenYAML(vn, childCtx); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range n.Content {
		if err := hardenYAML(c, ctx); err != nil {
			return err
		}
	}
	return nil
}

func mappingFields(n *yaml.Node, entry string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, entryErr(entry, "must be a mapping")
	}
	m := make(map[string]*yaml.Node, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		m[n.Content[i].Value] = n.Content[i+1]
	}
	return m, nil
}

func strictInt(n *yaml.Node) (int, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!int" || len(n.Value) == 0 {
		return 0, false
	}
	for i := range len(n.Value) {
		if n.Value[i] < '0' || n.Value[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(n.Value)
	if err != nil {
		return 0, false
	}
	return v, true
}

func strictString(n *yaml.Node) (string, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", false
	}
	return n.Value, true
}

func validLine(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r <= 0x1F, r >= 0x7F && r <= 0x9F:
			return false
		case r == 0x2028, r == 0x2029:
			return false
		case r >= 0x202A && r <= 0x202E:
			return false
		case r >= 0x2066 && r <= 0x2069:
			return false
		case r == 0x200E, r == 0x200F, r == 0x061C:
			return false
		}
	}
	return true
}

func validPath(p string) bool {
	return len(p) > 0 && len(p) <= maxPathBytes && validLine(p)
}

func validPrefixedSecret(prefix, raw string, maxLen int) bool {
	if !strings.HasPrefix(raw, prefix) || len(raw) > maxLen {
		return false
	}
	tail := raw[len(prefix):]
	if len(tail) < minSecretTail {
		return false
	}
	for i := range len(tail) {
		c := tail[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func validChannelName(s string) bool {
	if len(s) == 0 || len(s) > maxChannelBytes {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) < 1 || len(parts) > maxChannelSegs {
		return false
	}
	for _, p := range parts {
		if !name.ValidComponent(p) {
			return false
		}
	}
	return true
}

func parseScopes(n *yaml.Node) ([]string, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr("scopes", "must be a list")
	}
	if len(n.Content) > maxListItems {
		return nil, entryErr("scopes", "at most 1000 entries allowed")
	}
	seen := make(map[string]bool, len(n.Content))
	out := make([]string, 0, len(n.Content))
	for i, item := range n.Content {
		entry := fmt.Sprintf("scopes[%d]", i)
		fields, err := mappingFields(item, entry)
		if err != nil {
			return nil, err
		}
		for k := range fields {
			if k != "name" {
				return nil, entryErr(entry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		nm, ok := strictString(fields["name"])
		if !ok || !name.Valid(nm) {
			return nil, entryErr(entry, "name must be a valid non-reserved name")
		}
		entry = fmt.Sprintf("scopes[%d] %q", i, nm)
		if seen[nm] {
			return nil, entryErr(entry, "duplicate scope name")
		}
		seen[nm] = true
		out = append(out, nm)
	}
	return out, nil
}

func parseIdentities(n *yaml.Node, readSecret func(string) (secret.String, error)) ([]Identity, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr("identities", "must be a list")
	}
	if len(n.Content) > maxListItems {
		return nil, entryErr("identities", "at most 1000 entries allowed")
	}
	allowed := map[string]bool{
		"name":        true,
		"kind":        true,
		"scope":       true,
		"secret_file": true,
		"jwks":        true,
		"issuer":      true,
		"email":       true,
	}
	seen := make(map[string]bool, len(n.Content))
	seenSecrets := make(map[string]bool, len(n.Content))
	out := make([]Identity, 0, len(n.Content))
	for i, item := range n.Content {
		entry := fmt.Sprintf("identities[%d]", i)
		fields, err := mappingFields(item, entry)
		if err != nil {
			return nil, err
		}
		nm, hasName := strictString(fields["name"])
		if hasName && name.ValidComponent(nm) {
			entry = fmt.Sprintf("identities[%d] %q", i, nm)
		}
		for k := range fields {
			if !allowed[k] {
				return nil, entryErr(entry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		if !hasName || !name.Valid(nm) {
			return nil, entryErr(entry, "name must be a valid non-reserved name")
		}
		if seen[nm] {
			return nil, entryErr(entry, "duplicate identity name")
		}
		seen[nm] = true

		kind, ok := strictString(fields["kind"])
		if !ok {
			return nil, entryErr(entry, "kind is required")
		}
		switch kind {
		case "agent":
		case "human":
			return nil, entryErr(entry, "human identities are not implemented in this slice")
		default:
			return nil, entryErr(entry, "kind must be agent or human")
		}
		if _, hasIssuer := fields["issuer"]; hasIssuer {
			return nil, entryErr(entry, "issuer is not allowed on an agent identity")
		}
		if _, hasEmail := fields["email"]; hasEmail {
			return nil, entryErr(entry, "email is not allowed on an agent identity")
		}

		var scope string
		if sn, ok := fields["scope"]; ok {
			sv, ok := strictString(sn)
			if !ok || !name.Valid(sv) {
				return nil, entryErr(entry, "scope must be a valid non-reserved name")
			}
			scope = sv
		}

		secNode, hasSec := fields["secret_file"]
		jwksNode, hasJWKS := fields["jwks"]
		if hasSec && hasJWKS {
			return nil, entryErr(entry, "secret_file and jwks are mutually exclusive")
		}

		id := Identity{Name: nm, Scope: scope}
		switch {
		case hasSec:
			sp, ok := strictString(secNode)
			if !ok || !validPath(sp) {
				return nil, entryErr(entry, "secret_file must be a non-empty path of at most 4096 bytes")
			}
			sv, rerr := readSecret(sp)
			if rerr != nil {
				return nil, entryErr(entry, "secret_file: "+rerr.Error())
			}
			if !validPrefixedSecret("amsec_", sv.Reveal(), maxSecretBytes) {
				return nil, entryErr(entry, "secret_file value must start with amsec_ followed by at least 43 base64url characters")
			}
			h := credential.Hash(sv.Reveal())
			if seenSecrets[h] {
				return nil, entryErr(entry, "duplicate secret_file value")
			}
			seenSecrets[h] = true
			id.Secret = sv
		case hasJWKS:
			keys, kerr := parseJWKS(jwksNode, entry)
			if kerr != nil {
				return nil, kerr
			}
			id.Keys = keys
		}
		out = append(out, id)
	}
	return out, nil
}

func parseJWKS(n *yaml.Node, entry string) ([]credential.JWK, error) {
	fields, err := mappingFields(n, entry+".jwks")
	if err != nil {
		return nil, err
	}
	for k := range fields {
		if k != "keys" {
			return nil, entryErr(entry+".jwks", fmt.Sprintf("unknown key %q", truncateEcho(k)))
		}
	}
	kn, ok := fields["keys"]
	if !ok || kn.Kind != yaml.SequenceNode {
		return nil, entryErr(entry+".jwks", "keys must be a list")
	}
	allowedKey := map[string]bool{"kty": true, "crv": true, "alg": true, "kid": true, "x": true, "y": true}
	keys := make([]credential.JWK, 0, len(kn.Content))
	for i, item := range kn.Content {
		kEntry := fmt.Sprintf("%s.jwks.keys[%d]", entry, i)
		kf, err := mappingFields(item, kEntry)
		if err != nil {
			return nil, err
		}
		for k := range kf {
			if !allowedKey[k] {
				return nil, entryErr(kEntry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		var j credential.JWK
		for field, dst := range map[string]*string{
			"kty": &j.Kty, "crv": &j.Crv, "alg": &j.Alg, "kid": &j.Kid, "x": &j.X, "y": &j.Y,
		} {
			if vn, present := kf[field]; present {
				sv, ok := strictString(vn)
				if !ok {
					return nil, entryErr(kEntry, fmt.Sprintf("%s must be a string", field))
				}
				*dst = sv
			}
		}
		keys = append(keys, j)
	}
	if err := credential.CheckJWKS(keys); err != nil {
		return nil, entryErr(entry+".jwks", "invalid key set")
	}
	return keys, nil
}

func parseAdmins(n *yaml.Node, declared map[string]Identity) ([]string, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr("admins", "must be a list")
	}
	if len(n.Content) > maxListItems {
		return nil, entryErr("admins", "at most 1000 entries allowed")
	}
	allowed := map[string]bool{"identity": true, "issuer": true, "email": true, "group": true, "subject": true}
	seen := make(map[string]bool, len(n.Content))
	out := make([]string, 0, len(n.Content))
	for i, item := range n.Content {
		entry := fmt.Sprintf("admins[%d]", i)
		fields, err := mappingFields(item, entry)
		if err != nil {
			return nil, err
		}
		for k := range fields {
			if !allowed[k] {
				return nil, entryErr(entry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		for _, unimpl := range []string{"issuer", "email", "group", "subject"} {
			if _, present := fields[unimpl]; present {
				return nil, entryErr(entry, fmt.Sprintf("%s references are not implemented in this slice", unimpl))
			}
		}
		nm, ok := strictString(fields["identity"])
		if !ok || !name.Valid(nm) {
			return nil, entryErr(entry, "identity must be a valid non-reserved name")
		}
		entry = fmt.Sprintf("admins[%d] %q", i, nm)
		ident, ok := declared[nm]
		if !ok {
			return nil, entryErr(entry, "references an identity not declared in this file")
		}
		if ident.Scope != "" {
			return nil, entryErr(entry, "scoped identity cannot be an administrator")
		}
		if seen[nm] {
			return nil, entryErr(entry, "duplicate admin reference")
		}
		seen[nm] = true
		out = append(out, nm)
	}
	return out, nil
}

func parseTokens(n *yaml.Node, readSecret func(string) (secret.String, error)) ([]Token, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr("enrollment_tokens", "must be a list")
	}
	if len(n.Content) > maxListItems {
		return nil, entryErr("enrollment_tokens", "at most 1000 entries allowed")
	}
	allowed := map[string]bool{
		"label":         true,
		"token_file":    true,
		"uses":          true,
		"expires_in":    true,
		"scope":         true,
		"identity_name": true,
	}
	seen := make(map[string]bool, len(n.Content))
	seenValues := make(map[string]bool, len(n.Content))
	out := make([]Token, 0, len(n.Content))
	for i, item := range n.Content {
		entry := fmt.Sprintf("enrollment_tokens[%d]", i)
		fields, err := mappingFields(item, entry)
		if err != nil {
			return nil, err
		}
		lbl, hasLbl := strictString(fields["label"])
		if hasLbl && name.ValidComponent(lbl) {
			entry = fmt.Sprintf("enrollment_tokens[%d] %q", i, lbl)
		}
		for k := range fields {
			if !allowed[k] {
				return nil, entryErr(entry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		if !hasLbl || !name.ValidComponent(lbl) {
			return nil, entryErr(entry, "label is required and must be a valid name")
		}
		if seen[lbl] {
			return nil, entryErr(entry, "duplicate enrollment token label")
		}
		seen[lbl] = true

		tp, ok := strictString(fields["token_file"])
		if !ok || !validPath(tp) {
			return nil, entryErr(entry, "token_file is required and must be a path of at most 4096 bytes")
		}
		val, rerr := readSecret(tp)
		if rerr != nil {
			return nil, entryErr(entry, "token_file: "+rerr.Error())
		}
		if !validPrefixedSecret("amenr_", val.Reveal(), maxEnrollTokenBytes) {
			return nil, entryErr(entry, "token_file value must start with amenr_ followed by at least 43 base64url characters")
		}
		h := credential.Hash(val.Reveal())
		if seenValues[h] {
			return nil, entryErr(entry, "duplicate token_file value")
		}
		seenValues[h] = true

		uses, ok := strictInt(fields["uses"])
		if !ok || uses < 1 || uses > maxEnrollUses {
			return nil, entryErr(entry, "uses must be an integer between 1 and 1000")
		}

		expiresIn := defaultExpiresIn
		if en, present := fields["expires_in"]; present {
			v, ok := strictInt(en)
			if !ok || v < minExpiresInSec || v > maxExpiresInSec {
				return nil, entryErr(entry, "expires_in must be an integer between 1 and 604800")
			}
			expiresIn = v
		}

		tok := Token{
			Label:    lbl,
			Value:    val,
			Uses:     uses,
			Lifetime: time.Duration(expiresIn) * time.Second,
		}
		if sn, present := fields["scope"]; present {
			sv, ok := strictString(sn)
			if !ok || !name.Valid(sv) {
				return nil, entryErr(entry, "scope must be a valid non-reserved name")
			}
			tok.Scope = sv
		}
		if in, present := fields["identity_name"]; present {
			iv, ok := strictString(in)
			if !ok || !name.Valid(iv) {
				return nil, entryErr(entry, "identity_name must be a valid non-reserved name")
			}
			tok.IdentityName = iv
		}
		out = append(out, tok)
	}
	return out, nil
}

func parseChannels(n *yaml.Node, declared map[string]bool) ([]Channel, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr("channels", "must be a list")
	}
	if len(n.Content) > maxListItems {
		return nil, entryErr("channels", "at most 1000 entries allowed")
	}
	allowed := map[string]bool{"name": true, "kind": true, "acl": true}
	seen := make(map[string]bool, len(n.Content))
	out := make([]Channel, 0, len(n.Content))
	for i, item := range n.Content {
		entry := fmt.Sprintf("channels[%d]", i)
		fields, err := mappingFields(item, entry)
		if err != nil {
			return nil, err
		}
		nm, hasName := strictString(fields["name"])
		if hasName && validChannelName(nm) {
			entry = fmt.Sprintf("channels[%d] %q", i, nm)
		}
		for k := range fields {
			if !allowed[k] {
				return nil, entryErr(entry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		if !hasName || !validChannelName(nm) {
			return nil, entryErr(entry, "name must be a valid channel name")
		}
		if nm == "general" || nm == "dm" || strings.HasPrefix(nm, "dm/") {
			return nil, entryErr(entry, "channel name is reserved")
		}
		if seen[nm] {
			return nil, entryErr(entry, "duplicate channel name")
		}
		seen[nm] = true

		kind, ok := strictString(fields["kind"])
		if !ok {
			return nil, entryErr(entry, "kind is required")
		}
		switch kind {
		case "chat":
		case "tasks", "memory":
			return nil, entryErr(entry, fmt.Sprintf("channel kind %q is not implemented in this slice", truncateEcho(kind)))
		default:
			return nil, entryErr(entry, "kind must be chat, tasks, or memory")
		}

		ch := Channel{Name: nm, DefaultACL: true}
		if aclNode, present := fields["acl"]; present {
			acl, err := parseACL(aclNode, entry, declared)
			if err != nil {
				return nil, err
			}
			ch.DefaultACL = false
			ch.ACL = acl
		}
		out = append(out, ch)
	}
	return out, nil
}

func parseACL(n *yaml.Node, entry string, declared map[string]bool) ([]ACLEntry, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, entryErr(entry+".acl", "must be a list")
	}
	if len(n.Content) > maxACLEntries {
		return nil, entryErr(entry+".acl", "at most 100 ACL entries allowed")
	}
	seenPrincipal := make(map[string]bool, len(n.Content))
	out := make([]ACLEntry, 0, len(n.Content))
	for i, item := range n.Content {
		aEntry := fmt.Sprintf("%s.acl[%d]", entry, i)
		fields, err := mappingFields(item, aEntry)
		if err != nil {
			return nil, err
		}
		for k := range fields {
			if k != "principal" && k != "permissions" {
				return nil, entryErr(aEntry, fmt.Sprintf("unknown key %q", truncateEcho(k)))
			}
		}
		princ, ok := strictString(fields["principal"])
		if !ok || princ == "" {
			return nil, entryErr(aEntry, "principal is required")
		}
		var isGroup bool
		switch princ {
		case "everyone", "admins", "humans":
			isGroup = true
		default:
			if !declared[princ] {
				return nil, entryErr(aEntry, "principal must be a group or a declared identity")
			}
		}
		if seenPrincipal[princ] {
			return nil, entryErr(aEntry, "duplicate ACL principal")
		}
		seenPrincipal[princ] = true

		pn, ok := fields["permissions"]
		if !ok || pn.Kind != yaml.SequenceNode || len(pn.Content) == 0 {
			return nil, entryErr(aEntry, "permissions must be a non-empty list")
		}
		var perms access.Permissions
		for _, permNode := range pn.Content {
			pv, ok := strictString(permNode)
			if !ok {
				return nil, entryErr(aEntry, "permission must be a string")
			}
			var bit access.Permissions
			switch pv {
			case "read":
				bit = access.Read
			case "write":
				bit = access.Write
			case "admin":
				bit = access.Admin
			case "relay":
				return nil, entryErr(aEntry, "relay permission is not implemented in this slice")
			default:
				return nil, entryErr(aEntry, fmt.Sprintf("unknown permission %q", truncateEcho(pv)))
			}
			if perms&bit != 0 {
				return nil, entryErr(aEntry, fmt.Sprintf("duplicate permission %q", truncateEcho(pv)))
			}
			perms |= bit
		}
		out = append(out, ACLEntry{Principal: princ, Group: isGroup, Permissions: perms})
	}
	return out, nil
}
