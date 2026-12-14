package otelschema

import (
	"fmt"
	"regexp"
	"strings"
)

// ColumnTypeEnum identifies the ClickHouse/datastore column type family.
type ColumnTypeEnum string

const (
	ColumnTypeEnumString         ColumnTypeEnum = "String"
	ColumnTypeEnumBool           ColumnTypeEnum = "Bool"
	ColumnTypeEnumInt8           ColumnTypeEnum = "Int8"
	ColumnTypeEnumInt16          ColumnTypeEnum = "Int16"
	ColumnTypeEnumInt32          ColumnTypeEnum = "Int32"
	ColumnTypeEnumInt64          ColumnTypeEnum = "Int64"
	ColumnTypeEnumUInt8          ColumnTypeEnum = "UInt8"
	ColumnTypeEnumUInt16         ColumnTypeEnum = "UInt16"
	ColumnTypeEnumUInt32         ColumnTypeEnum = "UInt32"
	ColumnTypeEnumUInt64         ColumnTypeEnum = "UInt64"
	ColumnTypeEnumFloat32        ColumnTypeEnum = "Float32"
	ColumnTypeEnumFloat64        ColumnTypeEnum = "Float64"
	ColumnTypeEnumDateTime64     ColumnTypeEnum = "DateTime64"
	ColumnTypeEnumFixedString    ColumnTypeEnum = "FixedString"
	ColumnTypeEnumLowCardinality ColumnTypeEnum = "LowCardinality"
	ColumnTypeEnumMap            ColumnTypeEnum = "Map"
	ColumnTypeEnumArray          ColumnTypeEnum = "Array"
	ColumnTypeEnumJSON           ColumnTypeEnum = "JSON"
)

// ColumnType describes a ClickHouse/datastore column type.
type ColumnType interface {
	String() string
	GetType() ColumnTypeEnum
}

// SimpleColumnType represents a scalar ClickHouse column type.
type SimpleColumnType struct {
	Type ColumnTypeEnum
}

func (s SimpleColumnType) String() string          { return string(s.Type) }
func (s SimpleColumnType) GetType() ColumnTypeEnum { return s.Type }

var (
	ColumnTypeString  ColumnType = SimpleColumnType{Type: ColumnTypeEnumString}
	ColumnTypeBool    ColumnType = SimpleColumnType{Type: ColumnTypeEnumBool}
	ColumnTypeInt8    ColumnType = SimpleColumnType{Type: ColumnTypeEnumInt8}
	ColumnTypeInt16   ColumnType = SimpleColumnType{Type: ColumnTypeEnumInt16}
	ColumnTypeInt32   ColumnType = SimpleColumnType{Type: ColumnTypeEnumInt32}
	ColumnTypeInt64   ColumnType = SimpleColumnType{Type: ColumnTypeEnumInt64}
	ColumnTypeUInt8   ColumnType = SimpleColumnType{Type: ColumnTypeEnumUInt8}
	ColumnTypeUInt16  ColumnType = SimpleColumnType{Type: ColumnTypeEnumUInt16}
	ColumnTypeUInt32  ColumnType = SimpleColumnType{Type: ColumnTypeEnumUInt32}
	ColumnTypeUInt64  ColumnType = SimpleColumnType{Type: ColumnTypeEnumUInt64}
	ColumnTypeFloat32 ColumnType = SimpleColumnType{Type: ColumnTypeEnumFloat32}
	ColumnTypeFloat64 ColumnType = SimpleColumnType{Type: ColumnTypeEnumFloat64}
)

// LowCardinalityColumnType wraps an element type in LowCardinality(...).
type LowCardinalityColumnType struct {
	ElementType ColumnType
}

func (l LowCardinalityColumnType) String() string {
	return fmt.Sprintf("LowCardinality(%s)", l.ElementType.String())
}

func (l LowCardinalityColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumLowCardinality
}

// MapColumnType represents Map(KeyType, ValueType).
type MapColumnType struct {
	KeyType   ColumnType
	ValueType ColumnType
}

func (m MapColumnType) String() string {
	return fmt.Sprintf("Map(%s, %s)", m.KeyType.String(), m.ValueType.String())
}

func (m MapColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumMap
}

// ArrayColumnType represents Array(ElementType).
type ArrayColumnType struct {
	ElementType ColumnType
}

func (a ArrayColumnType) String() string {
	return fmt.Sprintf("Array(%s)", a.ElementType.String())
}

func (a ArrayColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumArray
}

// DateTime64ColumnType represents DateTime64(Precision[, Timezone]).
type DateTime64ColumnType struct {
	Precision uint
	Timezone  string
}

func (d DateTime64ColumnType) String() string {
	if d.Timezone != "" {
		return fmt.Sprintf("DateTime64(%d, '%s')", d.Precision, d.Timezone)
	}
	return fmt.Sprintf("DateTime64(%d)", d.Precision)
}

func (d DateTime64ColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumDateTime64
}

// FixedStringColumnType represents FixedString(Length).
type FixedStringColumnType struct {
	Length uint
}

func (f FixedStringColumnType) String() string {
	return fmt.Sprintf("FixedString(%d)", f.Length)
}

func (f FixedStringColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumFixedString
}

// JSONColumnType represents ClickHouse JSON(...) columns.
type JSONColumnType struct {
	MaxDynamicTypes *uint
	MaxDynamicPaths *uint
}

func (j JSONColumnType) String() string {
	var params []string
	if j.MaxDynamicTypes != nil {
		params = append(params, fmt.Sprintf("max_dynamic_types=%d", *j.MaxDynamicTypes))
	}
	if j.MaxDynamicPaths != nil {
		params = append(params, fmt.Sprintf("max_dynamic_paths=%d", *j.MaxDynamicPaths))
	}
	if len(params) == 0 {
		return "JSON()"
	}
	return fmt.Sprintf("JSON(%s)", strings.Join(params, ", "))
}

func (j JSONColumnType) GetType() ColumnTypeEnum {
	return ColumnTypeEnumJSON
}

// Column describes a single physical or virtual datastore column.
type Column struct {
	Name string
	Type ColumnType
}

// IndexType identifies a ClickHouse data-skipping index kind.
type IndexType string

const (
	IndexTypeNGramBF IndexType = "ngrambf_v1"
	IndexTypeTokenBF IndexType = "tokenbf_v1"
	IndexTypeMinMax  IndexType = "minmax"
)

// Index describes a ClickHouse data-skipping index definition.
type Index struct {
	Name        string
	Expression  string
	Type        string
	Granularity int
}

// AlterTableAddIndex builds an ALTER TABLE ... ADD INDEX DDL statement.
type AlterTableAddIndex struct {
	Database string
	Table    string
	Cluster  string
	Index    Index
}

// OnCluster returns a copy targeting the given ClickHouse cluster.
func (a AlterTableAddIndex) OnCluster(cluster string) AlterTableAddIndex {
	a.Cluster = cluster
	return a
}

// ToSQL renders the ClickHouse ALTER TABLE ADD INDEX statement.
func (a AlterTableAddIndex) ToSQL() string {
	var b strings.Builder
	b.WriteString("ALTER TABLE ")
	if a.Database != "" {
		b.WriteString(a.Database)
		b.WriteByte('.')
	}
	b.WriteString(a.Table)
	if a.Cluster != "" {
		b.WriteString(" ON CLUSTER ")
		b.WriteString(a.Cluster)
	}
	fmt.Fprintf(&b, " ADD INDEX IF NOT EXISTS %s %s TYPE %s GRANULARITY %d",
		a.Index.Name,
		a.Index.Expression,
		a.Index.Type,
		a.Index.Granularity,
	)
	return b.String()
}

var (
	simpleIdentRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	indexNameSanitize  = regexp.MustCompile(`[^A-Za-z0-9_]+`)
	dynamicElementRe   = regexp.MustCompile(`^dynamicElement\((.+),\s*'([^']+)'\)$`)
)

func formatJSONPath(baseColumn, path string) string {
	segments := strings.Split(path, ".")
	parts := make([]string, 0, len(segments)+1)
	parts = append(parts, baseColumn)
	for _, seg := range segments {
		if simpleIdentRe.MatchString(seg) {
			parts = append(parts, seg)
		} else {
			parts = append(parts, "`"+strings.ReplaceAll(seg, "`", "\\`")+"`")
		}
	}
	return strings.Join(parts, ".")
}

// JSONPathsIndexExpr returns the ClickHouse expression listing all paths in a JSON column.
func JSONPathsIndexExpr(column string) string {
	return fmt.Sprintf("JSONAllPaths(%s)", column)
}

// JSONSubColumnIndexExpr builds the ClickHouse data-skipping index expression for
// a JSON sub-column. String sub-columns are lowercased for case-insensitive lookup.
func JSONSubColumnIndexExpr(baseColumn, path, dataType string) string {
	colExpr := formatJSONPath(baseColumn, path)
	expr := fmt.Sprintf("assumeNotNull(dynamicElement(%s, '%s'))", colExpr, dataType)
	if dataType == string(ColumnTypeEnumString) {
		return fmt.Sprintf("lower(%s)", expr)
	}
	return expr
}

// UnfoldJSONSubColumnIndexExpr extracts the column path expression and ClickHouse
// data type from an index expression produced by JSONSubColumnIndexExpr.
func UnfoldJSONSubColumnIndexExpr(expr string) (string, string, error) {
	s := strings.TrimSpace(expr)
	if strings.HasPrefix(s, "lower(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[len("lower(") : len(s)-1])
	}
	if strings.HasPrefix(s, "assumeNotNull(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[len("assumeNotNull(") : len(s)-1])
	}
	matches := dynamicElementRe.FindStringSubmatch(s)
	if len(matches) != 3 {
		return "", "", fmt.Errorf("unexpected JSON sub-column index expression: %q", expr)
	}
	return strings.TrimSpace(matches[1]), matches[2], nil
}

// JSONSubColumnIndexName produces a deterministic ClickHouse index identifier for
// a JSON sub-column index.
func JSONSubColumnIndexName(baseColumn, path, dataType string, indexType IndexType) string {
	raw := fmt.Sprintf("%s_%s_%s_%s_idx",
		baseColumn,
		path,
		strings.ToLower(dataType),
		string(indexType),
	)
	return indexNameSanitize.ReplaceAllString(raw, "_")
}
