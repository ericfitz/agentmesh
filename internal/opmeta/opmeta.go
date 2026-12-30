// Package opmeta is the one table of the API's operations, built from the
// embedded OpenAPI document: each operation's exact operationId, its
// snake_case name (api-06), its bearer requirement and its flags.
package opmeta

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
)

// Bearer is whether an operation takes a server token (bearerAuth).
type Bearer int

// The bearer requirements.
const (
	BearerNone Bearer = iota
	BearerOptional
	BearerRequired
)

func (b Bearer) String() string {
	switch b {
	case BearerNone:
		return "none"
	case BearerOptional:
		return "optional"
	case BearerRequired:
		return "required"
	}
	return fmt.Sprintf("Bearer(%d)", int(b))
}

// Op is one operation.
type Op struct {
	ID, Name, Method, Path string
	Bearer                 Bearer
	OAuth                  bool
	AuthEndpoint           bool
	ContentWrite           bool
	RateExempt             bool
	MergePatch             bool
	Spec                   *openapi3.Operation
}

// The document's security schemes; any other name refuses the document.
var knownSchemes = []string{"bearerAuth", "oauth2", "clientBasic", "enrollmentToken", "registrationToken", "inspectorKey"}

// Flag lists, by exact operationId.
var (
	authEndpointIDs = []string{"registerClient", "updateClient", "issueToken", "revokeToken"}
	oauthIDs        = []string{"registerClient", "updateClient", "issueToken", "revokeToken", "getAuthorizationServerMetadata"}
	contentWriteIDs = []string{"sendMessage", "createMemory", "editMemory", "createTask", "updateTask"} // inspect-01
	rateExemptIDs   = []string{"getLiveness", "getHealth"}                                              // api-30
)

// Table holds every operation of the document.
type Table struct {
	all  []*Op
	byID map[string]*Op
}

// Load builds the table. The embedded document carries rewritten
// operationIds, so each id is the contract's, found by method and path; an
// operation the contract does not name, or one naming an unknown security
// scheme, fails Load.
func Load(doc *openapi3.T) (*Table, error) {
	if doc == nil || doc.Paths == nil {
		return nil, fmt.Errorf("opmeta: no document")
	}
	t := &Table{byID: map[string]*Op{}}
	for _, path := range doc.Paths.InMatchingOrder() {
		for method, spec := range doc.Paths.Value(path).Operations() {
			id, ok := api.OperationID(method, path)
			if !ok {
				return nil, fmt.Errorf("opmeta: operation %s %s is not in the contract's operationIds", method, path)
			}
			sec := doc.Security
			if spec.Security != nil {
				sec = *spec.Security
			} else if len(doc.Security) == 0 {
				return nil, fmt.Errorf("opmeta: operation %s declares no security and the document has none to inherit", id)
			}
			bearer, err := bearerOf(sec)
			if err != nil {
				return nil, fmt.Errorf("opmeta: operation %s: %w", id, err)
			}
			op := &Op{
				ID:           id,
				Name:         SnakeName(id),
				Method:       method,
				Path:         path,
				Bearer:       bearer,
				OAuth:        slices.Contains(oauthIDs, id),
				AuthEndpoint: slices.Contains(authEndpointIDs, id),
				ContentWrite: slices.Contains(contentWriteIDs, id),
				RateExempt:   slices.Contains(rateExemptIDs, id),
				MergePatch:   spec.RequestBody != nil && spec.RequestBody.Value != nil && spec.RequestBody.Value.Content.Get("application/merge-patch+json") != nil,
				Spec:         spec,
			}
			if _, dup := t.byID[id]; dup {
				return nil, fmt.Errorf("opmeta: operationId %s used twice", id)
			}
			t.byID[id] = op
			t.all = append(t.all, op)
		}
	}
	for _, list := range [][]string{authEndpointIDs, oauthIDs, contentWriteIDs, rateExemptIDs} {
		for _, id := range list {
			if _, ok := t.byID[id]; !ok {
				return nil, fmt.Errorf("opmeta: flag list names %s, which is no operation", id)
			}
		}
	}
	slices.SortFunc(t.all, func(a, b *Op) int { return strings.Compare(a.ID, b.ID) })
	return t, nil
}

func bearerOf(reqs openapi3.SecurityRequirements) (Bearer, error) {
	var bearer, anonymous bool
	for _, req := range reqs {
		if len(req) == 0 {
			anonymous = true
		}
		for name := range req {
			if !slices.Contains(knownSchemes, name) {
				return 0, fmt.Errorf("unknown security scheme %s", name)
			}
			if name == "bearerAuth" {
				bearer = true
			}
		}
	}
	switch {
	case bearer && anonymous:
		return BearerOptional, nil
	case bearer:
		return BearerRequired, nil
	}
	return BearerNone, nil
}

// All returns every operation, sorted by operationId.
func (t *Table) All() []*Op { return slices.Clone(t.all) }

// ByID returns the operation with an exact operationId.
func (t *Table) ByID(id string) (*Op, bool) {
	op, ok := t.byID[id]
	return op, ok
}

// SnakeName is an operationId in snake_case (api-06): getHistory is get_history.
func SnakeName(operationID string) string {
	var b strings.Builder
	for i, r := range operationID {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Input names an input of an implemented operation that belongs to a feature
// the server does not implement (api-13). In is "body" or "query"; Name is a
// top-level body member or a query parameter. Without Values the entry means
// the member or parameter itself, whatever its value; with them only those
// values, each one the schema's enum lists.
type Input struct {
	Operation, In, Name string
	Values              []string
}

// LocksIdentity identifies requests that lock the caller's identity row.
// The handlers guard verifies this against the lock sites.
func LocksIdentity(id string) bool {
	switch id {
	case "createChannel", "sendMessage", "openSession", "closeSession", "subscribe", "unsubscribe",
		"createEnrollmentToken", "revokeEnrollmentToken", "createIdentity", "createScope", "resetCredential", "retireIdentity",
		"issueToken", "updateClient", "revokeToken", "registerClient", "touchSession", "receive", "watch",
		"createTask", "updateTask", "claimTask", "releaseTask",
		"deferTask", "undeferTask", "deleteTask",
		"createMemory", "editMemory", "deleteMemory",
		"memoryFeedback", "restoreMemory", "clearMemoryFlag",
		"changeAcl", "renameChannel", "deleteChannel", "setChannelCatchupBound", "setChannelRetention", "redactMessage",
		"markScopeDone", "retireScope":
		return true
	}
	return false
}

// InFlightLimited identifies requests counted by the per-identity concurrent
// request limiter (ADR 0005 Decisions 55 and 59): every operation that locks
// the caller's identity row, plus getHistory, the four task reads, the two memory reads and search (api-30).
func InFlightLimited(id string) bool {
	switch id {
	case "getHistory", "getTask", "listTasks", "listTaskComments", "getTaskHistory", "getMemory", "getMemoryHistory", "search":
		return true
	}
	return LocksIdentity(id)
}
