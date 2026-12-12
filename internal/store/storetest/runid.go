package storetest

import (
	"crypto/rand"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NamePrefix starts every name the harness creates in a test database.
const NamePrefix = "amtest_"

const base36 = "0123456789abcdefghijklmnopqrstuvwxyz"

// NewRunID returns "r", the creation second in 7 base-36 digits and 4 random
// base-36 digits: 12 bytes. The time is carried in the id because Postgres
// records none for a schema or a role, and Oracle none for a role.
func NewRunID(now time.Time) string {
	secs := strconv.FormatInt(now.Unix(), 36)
	if len(secs) < 7 {
		secs = strings.Repeat("0", 7-len(secs)) + secs
	}
	var b strings.Builder
	b.WriteString("r")
	b.WriteString(secs[len(secs)-7:])
	limit := big.NewInt(int64(len(base36)))
	for range 4 {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic("storetest: crypto/rand failed: " + err.Error())
		}
		b.WriteByte(base36[n.Int64()])
	}
	return b.String()
}

var runName = regexp.MustCompile(`^amtest_(r[0-9a-z]{11})_(o|u|g|a[1-9][0-9]?o)$`)

// oraRunName is the run-name grammar as Oracle stores the names: upper-case
// ASCII only. Catalog bytes are folded to lower case only when they match it
// exactly, so no Unicode case mapping (U+212A KELVIN SIGN to k) can make a
// name ours.
var oraRunName = regexp.MustCompile(`^AMTEST_R[0-9A-Z]{11}_(O|U|G|A[1-9][0-9]?O)$`)

// foldOracleName returns the run name of an Oracle catalog name, and false
// when the bytes are not the upper-case ASCII grammar exactly.
func foldOracleName(stored string) (string, bool) {
	if !oraRunName.MatchString(stored) {
		return "", false
	}
	return strings.ToLower(stored), true
}

// FoldOracleName is foldOracleName for tools outside the package.
func FoldOracleName(stored string) (string, bool) { return foldOracleName(stored) }

// ParseRunName splits a name the harness created into its run id and suffix
// and reads the creation time from the id. Only lower-case names are
// accepted: callers lowercase Oracle's upper-case catalog names first.
func ParseRunName(name string) (runID, suffix string, created time.Time, ok bool) {
	m := runName.FindStringSubmatch(name)
	if m == nil {
		return "", "", time.Time{}, false
	}
	secs, err := strconv.ParseInt(m[1][1:8], 36, 64)
	if err != nil {
		return "", "", time.Time{}, false
	}
	return m[1], m[2], time.Unix(secs, 0).UTC(), true
}

// RunName is the name of a run's object with the given suffix.
func RunName(runID, suffix string) string { return NamePrefix + runID + "_" + suffix }
