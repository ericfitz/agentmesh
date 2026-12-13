package pg

import (
	"crypto/tls"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// allowedKeys is every key a db_connect string may set. It is the allow-list
// handed to pgx (ConnStringAllowedKeys). Keys are case-sensitive, as pgx's are.
// connect_timeout is not here: the connector's timeout is set from
// configuration, never from the string.
var allowedKeys = []string{"host", "port", "dbname", "sslmode", "sslrootcert", "application_name"}

// plainKey is the shape of a key an error may name. Anything else is not
// echoed, so an error never repeats text an attacker could shape.
var plainKey = regexp.MustCompile(`^[a-z_]{1,32}$`)

const errNoParse = "config: db_connect does not parse"

var errUnquotedEquals = errors.New("unquoted '=' in value")

// kv is one key and its decoded value, in the order written.
type kv struct{ key, val string }

// keyName renders a key for an error: the key when it is plain, else "".
func keyName(k string) string {
	if plainKey.MatchString(k) {
		return k
	}
	return ""
}

// checkKeys is the raw key policy (steps 0 and 1 of CheckConnect). It reads
// the keys from the string itself, so a repeated key survives, and returns
// each key's decoded value. It can only refuse: a string it cannot tokenize is
// refused, so it and pgx never read one string two ways. NewConnector calls it
// too, so a direct caller gets the same refusals.
func checkKeys(connect string) (map[string]string, error) {
	for i := 0; i < len(connect); i++ {
		if connect[i] < 0x20 || connect[i] == 0x7f {
			return nil, errors.New("config: db_connect must hold no control characters")
		}
	}
	var pairs []kv
	var err error
	if rest, ok := urlRest(connect); ok {
		// Go's URL parser drops a fragment; pgx reads it as part of the query.
		if strings.Contains(connect, "#") {
			return nil, errors.New("config: db_connect must hold no '#'")
		}
		pairs, err = urlPairs(rest)
	} else {
		pairs, err = keyValuePairs(connect)
	}
	if err != nil {
		if errors.Is(err, errUnquotedEquals) {
			return nil, errors.New("config: db_connect value must not contain an unquoted '=' (quote the value, or check for an empty key=)")
		}
		return nil, errors.New(errNoParse)
	}

	for _, p := range pairs {
		switch p.key {
		case "passfile", "service", "servicefile":
			return nil, errors.New("config: db_connect must not set " + p.key + ": the password comes only from db_password_file")
		}
	}
	for _, p := range pairs {
		if p.key == "ssl" {
			return nil, errors.New("config: db_connect must not use ssl; set sslmode")
		}
	}
	allowed := make(map[string]bool, len(allowedKeys))
	for _, k := range allowedKeys {
		allowed[k] = true
	}
	for _, p := range pairs {
		if !allowed[p.key] {
			if n := keyName(p.key); n != "" {
				return nil, errors.New("config: db_connect key " + n + " is not allowed")
			}
			return nil, errors.New("config: db_connect holds a key that is not allowed")
		}
	}
	keys := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if _, dup := keys[p.key]; dup {
			return nil, errors.New("config: db_connect sets " + p.key + " more than once")
		}
		keys[p.key] = p.val
	}
	host, ok := keys["host"]
	if !ok || host == "" {
		return nil, errors.New("config: db_connect must name host")
	}
	// urlPairs already stripped valid URL-authority brackets; any remaining
	// bracket on a non-socket host comes from key=value, a URL query host=,
	// percent-encoded authority brackets, or malformed nesting, which pgx
	// keeps verbatim and fails to dial.
	for _, h := range strings.Split(host, ",") {
		if strings.Trim(h, wsChars) == "" {
			return nil, errors.New("config: db_connect must name host")
		}
		if !strings.HasPrefix(h, "/") && strings.ContainsAny(h, "[]") {
			return nil, errors.New("config: db_connect host must not be bracketed outside URL authority; write host=::1")
		}
	}
	return keys, nil
}

// CheckConnect judges a Postgres db_connect string. Its errors begin
// "config: db_connect", name a key only when it is plain, and never quote a
// value. allowPlaintext (the development setting) relaxes only the sslmode and
// plaintext rules.
func CheckConnect(connect string, allowPlaintext bool) error {
	keys, err := checkKeys(connect)
	if err != nil {
		return err
	}
	if !allowPlaintext && keys["sslmode"] != "verify-full" {
		return errors.New("config: db_connect must set sslmode=verify-full (see docs/deployment.md)")
	}
	cfg, err := parse(connect)
	if err != nil {
		return parseFailure(keys)
	}
	if allowPlaintext {
		return nil
	}
	good := verifies(cfg.Host, cfg.Port, cfg.TLSConfig)
	for _, f := range cfg.Fallbacks {
		good = good && verifies(f.Host, f.Port, f.TLSConfig)
	}
	if !good {
		return errors.New("config: db_connect must verify TLS (chain and host name) for every host; a Unix-socket host needs db_allow_plaintext")
	}
	return nil
}

// verifies reports whether one host is reached over TCP with TLS that checks
// the chain and the host name.
func verifies(host string, port uint16, tc *tls.Config) bool {
	network, _ := pgconn.NetworkAddress(host, port)
	return network == "tcp" && tc != nil && !tc.InsecureSkipVerify && tc.ServerName != ""
}

// parseFailure is the refusal for a string pgx will not parse. It never quotes
// the pgx error or the path; with a readable-file key it says so.
func parseFailure(keys map[string]string) error {
	if v, ok := keys["sslrootcert"]; ok && v != "system" {
		return errors.New("config: db_connect does not parse, or its sslrootcert file cannot be read")
	}
	return errors.New(errNoParse)
}

// parse reads connect with pgx, restricted to allowedKeys.
func parse(connect string) (*pgx.ConnConfig, error) {
	return pgx.ParseConfigWithOptions(connect, pgx.ParseConfigOptions{
		ParseConfigOptions: pgconn.ParseConfigOptions{ConnStringAllowedKeys: allowedKeys},
	})
}

// urlRest returns what follows the scheme, using pgx's own (case-sensitive)
// scheme test.
func urlRest(s string) (string, bool) {
	if r, ok := strings.CutPrefix(s, "postgresql://"); ok {
		return r, true
	}
	return strings.CutPrefix(s, "postgres://")
}

const wsChars = " \t\n\r\v\f"

// keyValuePairs tokenizes a libpq key=value string the way pgx v5.13.0
// (pgconn parseKeywordValueSettings) does: backslash escapes in quoted and
// unquoted values, and the same whitespace set. Keys keep their case. Errors
// name nothing.
func keyValuePairs(s string) ([]kv, error) {
	bad := errors.New("invalid keyword/value")
	var out []kv
	s = strings.TrimLeft(s, wsChars)
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, bad
		}
		key := strings.Trim(s[:eq], wsChars)
		if strings.ContainsAny(key, wsChars) || key == "" {
			return nil, bad
		}
		s = strings.TrimLeft(s[eq+1:], wsChars)
		var val string
		switch {
		case len(s) == 0:
		case s[0] != '\'':
			end := 0
			for ; end < len(s); end++ {
				if strings.IndexByte(wsChars, s[end]) >= 0 {
					break
				}
				if s[end] == '\\' {
					end++
					if end == len(s) {
						break
					}
					continue
				}
				if s[end] == '=' {
					return nil, errUnquotedEquals
				}
			}
			val = unescape(s[:end])
			s = strings.TrimLeft(s[end:], wsChars)
		default:
			s = s[1:]
			end := 0
			for ; end < len(s); end++ {
				if s[end] == '\'' {
					break
				}
				if s[end] == '\\' {
					end++
					if end == len(s) {
						return nil, bad
					}
				}
			}
			if end == len(s) {
				return nil, bad
			}
			val = unescape(s[:end])
			s = strings.TrimLeft(s[end+1:], wsChars)
		}
		out = append(out, kv{key, val})
	}
	return out, nil
}

// unescape drops each backslash and keeps the byte after it.
func unescape(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			if i == len(s) {
				break
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// urlPairs reads the keys of a postgres:// URL (after the scheme) the way
// pgx's parseURLSettings does for the parts the policy cares about: userinfo
// (as user and password keys), the host list and port list, the path as
// dbname, and the raw query. A non-empty authority host counts as a host key,
// so ?host= beside it is a repeat.
func urlPairs(p string) ([]kv, error) {
	bad := errors.New("bad url")
	var out []kv
	if i := strings.IndexAny(p, "@/"); i >= 0 && p[i] == '@' {
		user, pw, hasPw := strings.Cut(p[:i], ":")
		p = p[i+1:]
		if user != "" {
			out = append(out, kv{"user", ""})
		}
		if hasPw && pw != "" {
			out = append(out, kv{"password", ""})
		}
	}
	var hostBuf, portBuf strings.Builder
	for {
		if peek(p) == '[' {
			end := strings.IndexByte(p, ']')
			if end < 2 {
				return nil, bad
			}
			hostBuf.WriteString(p[1:end])
			p = p[end+1:]
			if c := peek(p); c != 0 && c != ':' && c != '/' && c != '?' && c != ',' {
				return nil, bad
			}
		} else {
			i := strings.IndexAny(p, ":/?,")
			if i < 0 {
				i = len(p)
			}
			hostBuf.WriteString(p[:i])
			p = p[i:]
		}
		if peek(p) == ':' {
			p = p[1:]
			i := strings.IndexAny(p, "/?,")
			if i < 0 {
				i = len(p)
			}
			portBuf.WriteString(p[:i])
			p = p[i:]
		}
		if peek(p) != ',' {
			break
		}
		p = p[1:]
		hostBuf.WriteByte(',')
		portBuf.WriteByte(',')
	}
	if hostBuf.Len() > 0 {
		h, err := uriDecode(hostBuf.String())
		if err != nil {
			return nil, err
		}
		out = append(out, kv{"host", h})
	}
	if strings.Trim(portBuf.String(), ",") != "" {
		po, err := uriDecode(portBuf.String())
		if err != nil {
			return nil, err
		}
		out = append(out, kv{"port", po})
	}
	if peek(p) == '/' {
		p = p[1:]
		db := p
		p = ""
		if i := strings.IndexByte(db, '?'); i >= 0 {
			p, db = db[i:], db[:i]
		}
		if db != "" {
			dec, err := uriDecode(db)
			if err != nil {
				return nil, err
			}
			out = append(out, kv{"dbname", dec})
		}
	}
	if peek(p) == '?' {
		q, err := queryPairs(p[1:])
		if err != nil {
			return nil, err
		}
		out = append(out, q...)
	} else if p != "" {
		return nil, bad
	}
	return out, nil
}

func peek(s string) byte {
	if s == "" {
		return 0
	}
	return s[0]
}

// uriDecode percent-decodes as pgx does: '%' plus two hex digits, %00
// refused, ASCII spaces around the text skipped, interior spaces refused.
func uriDecode(raw string) (string, error) {
	bad := errors.New("bad escape")
	var b strings.Builder
	i := 0
	for i < len(raw) && raw[i] == ' ' {
		i++
	}
	for i < len(raw) && raw[i] != ' ' {
		if raw[i] != '%' {
			b.WriteByte(raw[i])
			i++
			continue
		}
		if i+2 >= len(raw) {
			return "", bad
		}
		hi, ok1 := hexVal(raw[i+1])
		lo, ok2 := hexVal(raw[i+2])
		if !ok1 || !ok2 || hi<<4|lo == 0 {
			return "", bad
		}
		b.WriteByte(hi<<4 | lo)
		i += 3
	}
	for i < len(raw) && raw[i] == ' ' {
		i++
	}
	if i < len(raw) {
		return "", bad
	}
	return b.String(), nil
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

// queryPairs reads a URL query the way pgx's parseURLQueryParams does: pairs
// split on '&', exactly one '=' per pair, key and value each read with
// uriDecode ('+' stays a plus; raw spaces around a part are skipped).
func queryPairs(params string) ([]kv, error) {
	bad := errors.New("bad query")
	var out []kv
	for params != "" {
		pair := params
		if i := strings.IndexByte(params, '&'); i >= 0 {
			pair, params = params[:i], params[i+1:]
		} else {
			params = ""
		}
		rk, rv, found := strings.Cut(pair, "=")
		if !found || strings.IndexByte(rv, '=') >= 0 {
			return nil, bad
		}
		k, err := uriDecode(rk)
		if err != nil {
			return nil, err
		}
		v, err := uriDecode(rv)
		if err != nil {
			return nil, err
		}
		out = append(out, kv{k, v})
	}
	return out, nil
}
