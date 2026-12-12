package reqjson

import "reflect"

// Merge applies patch to stored as RFC 7396 and api-04 state it: an omitted
// key keeps its value, null removes it, a map merges key by key, and any
// other value (an array included) replaces the old one whole; an empty
// array removes it. stored is not changed. changed reports whether the
// result differs from stored.
//
// No operation of parts 1 and 2 calls it: its first caller arrives with
// tasks and memories (kept on purpose).
func Merge(stored, patch map[string]any) (merged map[string]any, changed bool) {
	merged = mergeInto(stored, patch)
	return merged, !reflect.DeepEqual(stored, merged)
}

func mergeInto(stored, patch map[string]any) map[string]any {
	out := make(map[string]any, len(stored)+len(patch))
	for k, v := range stored {
		out[k] = v
	}
	for k, v := range patch {
		switch x := v.(type) {
		case nil:
			delete(out, k)
		case []any:
			if len(x) == 0 {
				delete(out, k)
			} else {
				out[k] = x
			}
		case map[string]any:
			old, _ := out[k].(map[string]any)
			out[k] = mergeInto(old, x)
		default:
			out[k] = x
		}
	}
	return out
}
