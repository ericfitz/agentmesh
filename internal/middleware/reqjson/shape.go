package reqjson

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/problem"
)

// Reasons of the structural checks.
const (
	ReasonDuplicate = "duplicate"
	ReasonTooMany   = "too_many"
	ReasonWrongType = "wrong_type"
)

// maxScanDepth bounds CheckDuplicates' stack; past it the scan stops and
// Decode, whose own limit is the same, refuses the body.
const maxScanDepth = 10000

// MaxPathBytes bounds a duplicate's reported path. A path longer than it is
// cut just past it: such a name is over the echo limit (middleware's
// MaxEchoedName, which is this constant) and is answered with the
// invalid-name marker.
const MaxPathBytes = 128

// Shape walks a body of schema s once, following the schema, and returns
// the first structural violation: an array over maxItems, a map over
// maxProperties, or a container (object or array) where the schema allows
// none, which also bounds nesting to the schema's own depth. The schema
// validator then only ever sees a body whose shape is bounded. Scalars are
// left to the validator. A body that is not a JSON object yields nothing.
func Shape(s *openapi3.Schema, raw []byte) []problem.MemberError {
	m, err := Decode(raw)
	if err != nil {
		return nil
	}
	if e := shape(s, m, ""); e != nil {
		return []problem.MemberError{*e}
	}
	return nil
}

// sortedKeys returns m's keys in order, so the reported violation is the same on every run.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// allows reports whether s, or one of its oneOf or anyOf branches, has typ.
func allows(s *openapi3.Schema, typ string) bool {
	if s == nil {
		return false
	}
	if s.Type != nil && s.Type.Includes(typ) {
		return true
	}
	for _, xs := range []openapi3.SchemaRefs{s.OneOf, s.AnyOf} {
		for _, x := range xs {
			if x != nil && allows(x.Value, typ) {
				return true
			}
		}
	}
	return false
}

func shape(s *openapi3.Schema, v any, path string) *problem.MemberError {
	switch v := v.(type) {
	case map[string]any:
		if !allows(s, "object") {
			return &problem.MemberError{Member: path, Reason: ReasonWrongType}
		}
		if isMap(s) {
			if s.MaxProps != nil && uint64(len(v)) > *s.MaxProps {
				return &problem.MemberError{Member: path, Reason: ReasonTooMany}
			}
			var values *openapi3.Schema
			if s.AdditionalProperties.Schema != nil {
				values = s.AdditionalProperties.Schema.Value
			}
			for _, k := range sortedKeys(v) {
				if e := shape(values, v[k], path); e != nil {
					return e
				}
			}
			return nil
		}
		for _, k := range sortedKeys(v) {
			p := prop(s, k)
			if p == nil {
				continue // an unknown name: CheckNames refuses it
			}
			if e := shape(p, v[k], join(path, k)); e != nil {
				return e
			}
		}
	case []any:
		if !allows(s, "array") {
			return &problem.MemberError{Member: path, Reason: ReasonWrongType}
		}
		if s.MaxItems != nil && uint64(len(v)) > *s.MaxItems {
			return &problem.MemberError{Member: path, Reason: ReasonTooMany}
		}
		for i, x := range v {
			if e := shape(items(s), x, path+"["+strconv.Itoa(i)+"]"); e != nil {
				return e
			}
		}
	}
	return nil
}

// CheckDuplicates returns the first name repeated within one object of raw,
// at any depth, read from the token stream before any map collapses the
// two. Each open container keeps only its current key or index; the path is
// built only for a duplicate, so the scan's cost is linear in the body. A
// body that is not well-formed JSON yields nothing: the body check refuses it.
func CheckDuplicates(raw []byte) []problem.MemberError {
	type frame struct {
		obj     bool
		keys    map[string]struct{}
		key     string
		wantKey bool
		idx     int
	}
	var st []frame
	afterValue := func() {
		if len(st) == 0 {
			return
		}
		top := &st[len(st)-1]
		if top.obj {
			top.wantKey = true
		} else {
			top.idx++
		}
	}
	// pathTo builds the duplicate's path in one buffer and stops just past
	// MaxPathBytes, so its cost is bounded whatever the depth.
	pathTo := func(name string) string {
		var b strings.Builder
		add := func(key string, obj bool, idx int) bool {
			if obj {
				if b.Len() > 0 {
					b.WriteByte('.')
				}
				b.WriteString(key[:min(len(key), MaxPathBytes+1)])
			} else {
				b.WriteByte('[')
				b.WriteString(strconv.Itoa(idx))
				b.WriteByte(']')
			}
			return b.Len() <= MaxPathBytes
		}
		for _, f := range st[:len(st)-1] {
			if !add(f.key, f.obj, f.idx) {
				return b.String()
			}
		}
		add(name, true, 0)
		return b.String()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				if len(st) >= maxScanDepth {
					return nil
				}
				st = append(st, frame{obj: t == '{', wantKey: true})
			default:
				st = st[:len(st)-1]
				afterValue()
			}
		case string:
			if len(st) > 0 && st[len(st)-1].obj && st[len(st)-1].wantKey {
				top := &st[len(st)-1]
				if _, dup := top.keys[t]; dup {
					return []problem.MemberError{{Member: pathTo(t), Reason: ReasonDuplicate}}
				}
				if top.keys == nil {
					top.keys = map[string]struct{}{}
				}
				top.keys[t] = struct{}{}
				top.key, top.wantKey = t, false
				continue
			}
			afterValue()
		default:
			afterValue()
		}
	}
}

// ValidText reports whether every \u escape of raw, a JSON text, is either
// outside the surrogate range or a high surrogate followed at once by an
// escaped low one: an unpaired surrogate is not text (api-01), though the
// decoder would turn it into U+FFFD. A \u not followed by four hex digits is
// not judged here: the JSON parser refuses the body as malformed.
func ValidText(raw []byte) bool {
	hex4 := func(i int) (rune, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		return rune(v), err == nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] != 'u' {
			i++ // \\, \" and the like: skip the escaped byte
			continue
		}
		r, ok := hex4(i)
		if !ok {
			return true // malformed JSON
		}
		switch {
		case r >= 0xDC00 && r <= 0xDFFF:
			return false
		case r >= 0xD800 && r <= 0xDBFF:
			lo, ok := hex4(i + 6)
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return false
			}
			i += 11
		default:
			i += 5
		}
	}
	return true
}
