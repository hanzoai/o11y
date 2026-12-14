package otelschema

// Canonical datastore column names and path separators for structured log body
// storage.
const (
	BodyV2Column             = "body_v2"
	BodyV2ColumnPrefix       = "body_v2."
	BodyPromotedColumn       = "body_promoted"
	BodyPromotedColumnPrefix = "body_promoted."

	ArraySeparator = "[]."
)

// ToPointer returns a pointer to a copy of v.
func ToPointer[T any](v T) *T {
	return &v
}
