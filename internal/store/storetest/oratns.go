package storetest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveAlias reads tnsnames.ora in walletDir (outside tests always a wallet
// snapshot that CheckTarget verified) and returns the connect descriptor of
// the entry named alias, compared whole and without regard to case. An entry
// written over several lines is returned whole, on one line. An absent alias,
// an alias defined twice, unbalanced parentheses and a missing file are
// refused, naming the alias or the file and never a host. go-ora v2.9.0 reads
// no tnsnames.ora itself: it dials the descriptor through its connStr option.
func ResolveAlias(walletDir, alias string) (string, error) {
	path := filepath.Join(walletDir, "tnsnames.ora")
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed name under a verified wallet snapshot
	if err != nil {
		return "", fmt.Errorf("storetest: read %s: %w", path, errors.Unwrap(err))
	}
	entries, err := parseTNS(string(raw))
	if err != nil {
		return "", fmt.Errorf("storetest: %s: %w", path, err)
	}
	var found []string
	for _, e := range entries {
		for _, n := range e.names {
			if strings.EqualFold(n, alias) {
				found = append(found, e.descriptor)
			}
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("storetest: %s has no entry %s", path, alias)
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("storetest: %s defines the entry %s %d times", path, alias, len(found))
	}
}

type tnsEntry struct {
	names      []string
	descriptor string
}

// parseTNS splits tnsnames.ora into its entries: one or more names, separated
// by commas, then "=" and one balanced parenthesized descriptor. A "#" starts
// a comment that runs to the end of its line. Errors never quote the text.
func parseTNS(text string) ([]tnsEntry, error) {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if i := strings.IndexByte(l, '#'); i >= 0 {
			l = l[:i]
		}
		lines = append(lines, strings.TrimSpace(l))
	}
	// Each line is trimmed and the lines are joined, so a descriptor written
	// over several lines becomes one line.
	s := strings.Join(lines, "\n")
	var out []tnsEntry
	i := 0
	for {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			return out, nil
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			return nil, errors.New("an entry has no \"=\"")
		}
		var names []string
		for _, n := range strings.Split(s[i:i+eq], ",") {
			n = strings.TrimSpace(n)
			if n == "" || strings.ContainsAny(n, "()\n") {
				return nil, errors.New("an entry has a malformed name")
			}
			names = append(names, n)
		}
		i += eq + 1
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) || s[i] != '(' {
			return nil, errors.New("an entry's descriptor does not begin with \"(\"")
		}
		start, depth := i, 0
		for ; i < len(s); i++ {
			switch s[i] {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth == 0 {
				break
			}
		}
		if depth != 0 {
			return nil, errors.New("an entry has unbalanced parentheses")
		}
		i++
		out = append(out, tnsEntry{names: names, descriptor: strings.ReplaceAll(s[start:i], "\n", "")})
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
