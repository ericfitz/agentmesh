package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// KeepEmpty lists, by operationId, the member paths where an empty array is
// kept rather than made absent (api-04, access-23).
var KeepEmpty = map[string][]string{
	"createChannel": {"acl"},
	"changeAcl":     {"entries[].permissions"},
}

// Fixed details and members of the checks.
const (
	detailBodyRequired  = "The request body is required."
	detailBodyMediaType = "The request body's media type is not one the operation accepts."
	detailBodyNotObject = "The request body is not a JSON object."
	detailBodyUTF8      = "The request body is not valid UTF-8 text."
	detailNoBody        = "The operation takes no request body."

	// MemberQuery names a query string that does not parse.
	MemberQuery = "(query)"
	// MemberBody names an error of the body that has no member.
	MemberBody = "(body)"
	// MemberInvalidName replaces an echoed name that is empty, longer than
	// MaxEchoedName bytes, or holds a control or bidi character.
	MemberInvalidName = "(invalid name)"
	// MaxEchoedName bounds an echoed name. It is reqjson's path bound, so a
	// cut path is never echoed.
	MaxEchoedName = reqjson.MaxPathBytes
	// MaxErrors bounds a validation problem's errors.
	MaxErrors = 32
)

// patchCreates maps each merge-patch operation to the create operation
// whose required members a patch may not remove (api-04).
var patchCreates = map[string]string{
	"updateTask": "createTask",
	"editMemory": "createMemory",
}

// refuse answers validation with errs: each name made safe to echo, sorted,
// deduplicated and capped at MaxErrors. It is the one place errors are capped.
func refuse(w http.ResponseWriter, r *http.Request, errs []problem.MemberError) {
	for i := range errs {
		errs[i].Member = echoable(errs[i].Member)
	}
	errs = reqjson.Sorted(errs)
	if len(errs) > MaxErrors {
		errs = errs[:MaxErrors]
	}
	problem.Write(w, r, problem.Validation(errs...))
}

func echoable(name string) string {
	if name == "" || len(name) > MaxEchoedName || !utf8.ValidString(name) {
		return MemberInvalidName
	}
	for _, c := range name {
		if unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c) || unicode.Is(unicode.Cf, c) || c == '\u2028' || c == '\u2029' {
			return MemberInvalidName
		}
	}
	return name
}

// Validate checks and normalizes the request of an implemented operation
// that is not an authentication endpoint, on a body the body read has bounded, in
// one order; the first step that fails answers with every error of that
// step (at most MaxErrors): (0) a declared body on an operation that takes
// none, refused unread; (1) the query string parses, is UTF-8, and names
// only parameters the operation defines; (2) the body is UTF-8, has no
// repeated name, is a JSON object, and was sent with a media type the
// operation defines; (3) member names as sent (api-05, api-07);
// (4) unsupported inputs, as sent (api-13: not_implemented);
// (5) normalization (api-04); (6) the body's shape (Shape), then schema
// validation of the path, query and header parameters and the normalized
// body, with the byte bounds of parameters; (7) the body's byte bounds
// (api-08). The normalized body then replaces the request body.
func Validate(doc *openapi3.T, table *opmeta.Table, unsupported *Unsupported) func(http.Handler) http.Handler {
	required := map[string][]string{}
	for patch, create := range patchCreates {
		if op, ok := table.ByID(create); ok {
			if s := jsonBodySchema(op); s != nil {
				required[patch] = s.Required
			}
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			op := OpFrom(r.Context())
			if op == nil || op.AuthEndpoint {
				next.ServeHTTP(w, r)
				return
			}
			item := doc.Paths.Value(op.Path)
			params := operationParams(item, op.Spec)

			// (0) A body sent to an operation that takes none (api-05), unread.
			if op.Spec.RequestBody == nil && hasBody(r) {
				problem.Write(w, r, problem.New(problem.ValidationFailed, detailNoBody))
				return
			}

			// (1) The query string.
			query, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil {
				refuse(w, r, []problem.MemberError{{Member: MemberQuery, Reason: "malformed"}})
				return
			}
			var errs []problem.MemberError
			for name, vals := range query {
				if !utf8.ValidString(name) || slices.ContainsFunc(vals, func(v string) bool { return !utf8.ValidString(v) }) {
					errs = append(errs, problem.MemberError{Member: name, Reason: "invalid_utf8"})
				}
			}
			if errs != nil {
				refuse(w, r, errs)
				return
			}
			for name := range query {
				if !hasParam(params, openapi3.ParameterInQuery, name) {
					errs = append(errs, problem.MemberError{Member: name, Reason: reqjson.ReasonUnknown})
				}
			}
			if errs != nil {
				refuse(w, r, errs)
				return
			}

			// (2) The body.
			var raw []byte
			var schema *openapi3.Schema
			var sent map[string]any
			if rb := op.Spec.RequestBody; rb != nil && rb.Value != nil {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					problem.Write(w, r, problem.New(problem.ValidationFailed, DetailBodyUnreadable))
					return
				}
				if len(bytes.TrimSpace(b)) == 0 {
					if rb.Value.Required {
						problem.Write(w, r, problem.New(problem.ValidationFailed, detailBodyRequired))
						return
					}
				} else {
					mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
					content := rb.Value.Content[mt]
					if err != nil || !utf8Params(params) || content == nil || content.Schema == nil || content.Schema.Value == nil {
						problem.Write(w, r, problem.New(problem.ValidationFailed, detailBodyMediaType))
						return
					}
					if !utf8.Valid(b) || !reqjson.ValidText(b) {
						problem.Write(w, r, problem.New(problem.ValidationFailed, detailBodyUTF8))
						return
					}
					if errs := reqjson.CheckDuplicates(b); errs != nil {
						refuse(w, r, errs)
						return
					}
					if sent, err = reqjson.Decode(b); err != nil {
						problem.Write(w, r, problem.New(problem.ValidationFailed, detailBodyNotObject))
						return
					}
					// The generated wrapper matches the media type by prefix: hand it the canonical one.
					r.Header.Set("Content-Type", mt)
					raw, schema = b, content.Schema.Value
				}
			}

			// (3) Member names, as sent.
			if raw != nil {
				if errs := reqjson.CheckNames(schema, raw); errs != nil {
					refuse(w, r, errs)
					return
				}
			}

			// (4) Unsupported inputs, as sent.
			if p := unsupported.check(op.ID, query, sent); p != nil {
				problem.Write(w, r, p)
				return
			}

			// (5) Normalization.
			if raw != nil {
				norm, err := reqjson.Normalize(schema, raw, op.MergePatch, KeepEmpty[op.ID])
				if err != nil {
					problem.Write(w, r, problem.New(problem.ValidationFailed, detailBodyNotObject))
					return
				}
				raw = norm
				// (6) The body's shape bounds what the schema validator visits.
				if errs := reqjson.Shape(schema, raw); errs != nil {
					refuse(w, r, errs)
					return
				}
			}

			// (6) Schema validation of the parameters and the normalized body.
			var removable []string
			if op.MergePatch {
				req, known := required[op.ID]
				removable = removableNulls(raw, req, known)
				r = r.WithContext(context.WithValue(r.Context(), patchNullsKey{}, removable))
			}
			if errs := validateSchema(r.Context(), doc, item, op, params, r, query, raw, schema, removable); errs != nil {
				refuse(w, r, errs)
				return
			}

			// (7) Byte bounds.
			if raw != nil {
				if errs := reqjson.ByteBounds(schema, raw); errs != nil {
					refuse(w, r, errs)
					return
				}
				// (8) The normalized body replaces the request body.
				r.Body = io.NopCloser(bytes.NewReader(raw))
				r.ContentLength = int64(len(raw))
			}
			next.ServeHTTP(w, r)
		})
	}
}

type patchNullsKey struct{}

// PatchNulls returns the top-level members a merge-patch body sent as null
// (api-04), sorted; nil for any other request. A member the create operation
// requires is not listed: validation refuses its null. Any other member is,
// removable or not (status, before), so a handler names the ones it removes.
func PatchNulls(ctx context.Context) []string {
	s, _ := ctx.Value(patchNullsKey{}).([]string)
	return s
}

// removableNulls lists the top-level members of a merge patch set to null
// that the create operation does not require: in an update null removes
// such a member (api-04), so it is not validated as a value. Without a
// known create operation (known false) no null is removable.
func removableNulls(raw []byte, required []string, known bool) []string {
	if raw == nil || !known {
		return nil
	}
	m, err := reqjson.Decode(raw)
	if err != nil {
		return nil
	}
	var out []string
	for k, v := range m {
		if v == nil && !slices.Contains(required, k) {
			out = append(out, k)
		}
	}
	return out
}

// jsonBodySchema is the schema of op's application/json body, or nil.
func jsonBodySchema(op *opmeta.Op) *openapi3.Schema {
	if op.Spec.RequestBody == nil || op.Spec.RequestBody.Value == nil {
		return nil
	}
	if mt := op.Spec.RequestBody.Value.Content.Get("application/json"); mt != nil && mt.Schema != nil {
		return mt.Schema.Value
	}
	return nil
}

// operationParams are the path item's parameters overridden by the operation's.
func operationParams(item *openapi3.PathItem, spec *openapi3.Operation) []*openapi3.Parameter {
	var out []*openapi3.Parameter
	for _, p := range spec.Parameters {
		if p.Value != nil {
			out = append(out, p.Value)
		}
	}
	if item != nil {
		for _, p := range item.Parameters {
			if p.Value != nil && spec.Parameters.GetByInAndName(p.Value.In, p.Value.Name) == nil {
				out = append(out, p.Value)
			}
		}
	}
	return out
}

func hasParam(params []*openapi3.Parameter, in, name string) bool {
	for _, p := range params {
		if p.In == in && p.Name == name {
			return true
		}
	}
	return false
}

// pathParams matches path against template ("/v1/channels/{channel_id}").
func pathParams(template, path string) map[string]string {
	out := map[string]string{}
	ts, ps := strings.Split(template, "/"), strings.Split(path, "/")
	if len(ts) != len(ps) {
		return out
	}
	for i, t := range ts {
		if name, ok := strings.CutPrefix(t, "{"); ok {
			out[strings.TrimSuffix(name, "}")] = ps[i]
		}
	}
	return out
}

// validateSchema validates the path, query and header parameters and the
// body (raw, nil when there is none) with openapi3filter, adds the byte
// bounds of the parameters (api-08), and names each error. The members in
// removable are left out of the body it validates.
func validateSchema(ctx context.Context, doc *openapi3.T, item *openapi3.PathItem, op *opmeta.Op,
	params []*openapi3.Parameter, r *http.Request, query url.Values, raw []byte, schema *openapi3.Schema, removable []string,
) []problem.MemberError {
	in := &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: pathParams(op.Path, r.URL.Path),
		Route:      &routers.Route{Spec: doc, Path: op.Path, PathItem: item, Method: op.Method, Operation: op.Spec},
		Options:    &openapi3filter.Options{MultiError: true, SkipSettingDefaults: true},
	}
	var errs []problem.MemberError
	for _, p := range params {
		var values []string
		switch p.In {
		case openapi3.ParameterInPath:
		case openapi3.ParameterInQuery:
			values = query[p.Name]
		case openapi3.ParameterInHeader:
			values = r.Header.Values(p.Name)
		default:
			continue
		}
		if err := openapi3filter.ValidateParameter(ctx, in, p); err != nil {
			errs = append(errs, paramErrors(p.Name, err)...)
		} else if p.In == openapi3.ParameterInPath && oddInteger(p, []string{in.PathParams[p.Name]}) {
			errs = append(errs, problem.MemberError{Member: p.Name, Reason: "invalid"})
		} else if oddInteger(p, values) {
			errs = append(errs, problem.MemberError{Member: p.Name, Reason: "invalid"})
		}
		if paramOverBound(p, values) {
			errs = append(errs, problem.MemberError{Member: p.Name, Reason: reqjson.ReasonTooLong})
		}
	}
	if raw != nil {
		body := raw
		if len(removable) > 0 {
			m, _ := reqjson.Decode(raw)
			for _, k := range removable {
				delete(m, k)
			}
			body, _ = json.Marshal(m)
		}
		br := r.Clone(ctx)
		br.Body = io.NopCloser(bytes.NewReader(body))
		br.ContentLength = int64(len(body))
		bin := *in
		bin.Request = br
		if err := openapi3filter.ValidateRequestBody(ctx, &bin, op.Spec.RequestBody.Value); err != nil {
			root, _ := reqjson.Decode(body)
			errs = append(errs, bodyErrors(schema, root, err)...)
		}
	}
	return reqjson.Sorted(errs)
}

// oddInteger reports whether a value of an integer parameter, or an item of
// an integer array parameter, is not in its one spelling (api-02): the
// parsers also read +1 and 0003.
func oddInteger(p *openapi3.Parameter, values []string) bool {
	if p.Schema == nil || p.Schema.Value == nil {
		return false
	}
	s := p.Schema.Value
	if s.Items != nil && s.Items.Value != nil {
		s = s.Items.Value
	}
	return s.Type.Is(openapi3.TypeInteger) && slices.ContainsFunc(values, func(v string) bool {
		n, err := strconv.ParseInt(v, 10, 64)
		return err == nil && strconv.FormatInt(n, 10) != v
	})
}

// paramOverBound reports whether a value of a string parameter, or an item
// of a string array parameter, holds more bytes than its maxLength (api-08).
func paramOverBound(p *openapi3.Parameter, values []string) bool {
	if p.Schema == nil || p.Schema.Value == nil {
		return false
	}
	s := p.Schema.Value
	if s.Items != nil && s.Items.Value != nil {
		s = s.Items.Value
	}
	if s.MaxLength == nil {
		return false
	}
	for _, v := range values {
		if uint64(len(v)) > *s.MaxLength {
			return true
		}
	}
	return false
}

func paramErrors(name string, err error) []problem.MemberError {
	var out []problem.MemberError
	for _, se := range schemaErrors(err) {
		out = append(out, problem.MemberError{Member: name, Reason: reason(se.SchemaField)})
	}
	if out == nil {
		out = []problem.MemberError{{Member: name, Reason: "invalid"}}
	}
	return out
}

// bodyErrors names each schema error of the body by its member path; a
// missing required member is named from the schema's required list.
func bodyErrors(schema *openapi3.Schema, root map[string]any, err error) []problem.MemberError {
	var out []problem.MemberError
	for _, se := range schemaErrors(err) {
		ptr := se.pointer
		if se.SchemaField == "required" && se.Schema != nil {
			obj, prefix := objectAt(root, ptr)
			for _, name := range se.Schema.Required {
				if _, ok := obj[name]; !ok && obj != nil {
					out = append(out, problem.MemberError{Member: reqjson.MemberPath(schema, slices.Concat(prefix, []string{name})), Reason: reason("required")})
				}
			}
			continue
		}
		member := reqjson.MemberPath(schema, ptr)
		if member == "" {
			member = MemberBody
		}
		out = append(out, problem.MemberError{Member: member, Reason: reason(se.SchemaField)})
	}
	if out == nil {
		out = []problem.MemberError{{Member: MemberBody, Reason: "invalid"}}
	}
	return out
}

// objectAt is the object at ptr inside root, or, when the value there is
// not an object, the nearest object holding it; with that object's pointer.
func objectAt(root map[string]any, ptr []string) (map[string]any, []string) {
	obj, at := root, 0
	var v any = root
	for i, tok := range ptr {
		switch x := v.(type) {
		case map[string]any:
			v = x[tok]
		case []any:
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(x) {
				return obj, ptr[:at]
			}
			v = x[idx]
		default:
			return obj, ptr[:at]
		}
		if m, ok := v.(map[string]any); ok {
			obj, at = m, i+1
		}
	}
	return obj, ptr[:at]
}

// schemaError is a schema error and the JSON pointer of the value it is about.
type schemaError struct {
	*openapi3.SchemaError
	pointer []string
}

// schemaErrors flattens err into its innermost schema errors. An error with
// no pointer of its own (a refused key of a map, which is no value of the
// body) takes the one of the error around it: the map's.
func schemaErrors(err error) []schemaError {
	var out []schemaError
	var walk func(err error, around []string)
	walk = func(err error, around []string) {
		// One layer at a time: errors.As would reach through a schema error
		// into the errors inside it and lose its pointer.
		for ; err != nil; err = errors.Unwrap(err) {
			switch e := err.(type) { //nolint:errorlint // walks the chain itself
			case openapi3.MultiError:
				for _, sub := range e {
					walk(sub, around)
				}
				return
			case *openapi3.SchemaError:
				ptr := e.JSONPointer()
				if len(ptr) == 0 {
					ptr = around
				}
				var sub openapi3.MultiError
				if e.Origin != nil && errors.As(e.Origin, &sub) && len(sub) > 0 && e.SchemaField != "oneOf" && e.SchemaField != "anyOf" {
					walk(sub, ptr)
					return
				}
				out = append(out, schemaError{e, ptr})
				return
			}
		}
	}
	walk(err, nil)
	return out
}

// reasons maps a failing schema keyword to a fixed reason: no schema text
// and no value reaches the answer (api-12).
var reasons = map[string]string{
	"type":          "wrong_type",
	"required":      "missing",
	"enum":          "not_allowed",
	"const":         "not_allowed",
	"minLength":     "too_short",
	"maxLength":     "too_long",
	"pattern":       "bad_format",
	"format":        "bad_format",
	"minItems":      "too_few",
	"maxItems":      "too_many",
	"uniqueItems":   "not_unique",
	"minimum":       "too_small",
	"maximum":       "too_large",
	"minProperties": "too_few",
	"maxProperties": "too_many",
	"propertyNames": "bad_format",
}

func reason(keyword string) string {
	if r, ok := reasons[keyword]; ok {
		return r
	}
	return "invalid"
}

// utf8Params reports whether a media type's parameters are at most
// charset=utf-8 (any case): api-01 bodies are UTF-8, so another charset, or
// any other parameter, is refused like a wrong media type.
func utf8Params(params map[string]string) bool {
	for k, v := range params {
		if !strings.EqualFold(k, "charset") || !strings.EqualFold(v, "utf-8") {
			return false
		}
	}
	return true
}
