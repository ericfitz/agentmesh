package dialect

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
