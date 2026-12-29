package dialect

import "strings"

// Binder numbers placeholders in the order its values are bound: no
// placeholder is ever reused (go-ora binds positional arguments by occurrence).
type Binder struct {
	D    Dialect
	Args []any
}

// Bind adds v to the arguments and returns its placeholder.
func (b *Binder) Bind(v any) string {
	b.Args = append(b.Args, v)
	return b.D.Placeholder(len(b.Args))
}

// In binds ids and returns them as the list of an IN condition, parentheses
// included.
func (b *Binder) In(ids []int64) string {
	marks := make([]string, len(ids))
	for i, id := range ids {
		marks[i] = b.Bind(id)
	}
	return "(" + strings.Join(marks, ", ") + ")"
}
