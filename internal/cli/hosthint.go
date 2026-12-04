package cli

import (
	"os"
	"strings"
	"unicode/utf8"

	"github.com/ericfitz/agentmesh/internal/names"
)

// osHostname is os.Hostname; tests replace it.
var osHostname = os.Hostname

// hostHint is the TUI session's hint (TUI decision 12): the host's short name,
// lowercased and cut at the first '.', so one human on two hosts shows as
// <identity>/macmini and <identity>/laptop. It returns "" (the TUI then uses
// "tui") when the hostname is unavailable or the short name fails the name
// rule the server applies to a hint.
func hostHint() string { return hostHintFrom(osHostname) }

func hostHintFrom(hostname func() (string, error)) string {
	h, err := hostname()
	if err != nil || !utf8.ValidString(h) { // ToLower would turn invalid bytes into U+FFFD
		return ""
	}
	h, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(h)), ".")
	if names.NameRule(h) != nil {
		return ""
	}
	return h
}
