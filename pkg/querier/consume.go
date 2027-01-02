package querier

import (
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/hanzo-ds/go/lib/driver"
	"hanzo.ai/o11y/pkg/errors"
	qbtypes "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/types/spantypes"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
)

var (
	aggRe = regexp.MustCompile(`^__result_(\d+)$`)
	// legacyReservedColumnTargetAliases identifies result value from a user
	// written datastore query. The column alias indcate which value is
	// to be considered as final result (or target).
	legacyReservedColumnTargetAliases = []string{"__result", "__value", "result", "res", "value"}

	CodeFailUnmarshalJSONColumn = errors.MustNewCode("fail_unmarshal_json_column")
)

// consume reads every row and shapes it into the payload expected for the
// given request type.
//
// * Time-series - *qbtypes.TimeSeriesData
// * Scalar      - *qbtypes.ScalarData
// * Raw         - *qbtypes.RawData
// * Distribution- *qbtypes.DistributionData.
func consume(rows driver.Rows, kind qbtypes.RequestType, queryWindow *qbtypes.TimeRange, step qbtypes.Step, queryName string) (any, error) {
	var (
		payload any
		err     error
	)

	switch kind {
	case qbtypes.RequestTypeTimeSeries:
		payload, err = readAsTimeSeries(rows, queryWindow, step, queryName)
	case qbtypes.RequestTypeScalar:
		payload, err = readAsScalar(rows, queryName)
	case qbtypes.RequestTypeRaw, qbtypes.RequestTypeTrace, qbtypes.RequestTypeRawStream:
		payload, err = readAsRaw(rows, queryName)
		// TODO: add support for other request types
	}

	return payload, err
}

func readAsTimeSeries(rows driver.Rows, queryWindow *qbtypes.TimeRange, step qbtypes.Step, queryName string) (*qbtypes.TimeSeriesData, error) {
	colTypes := rows.ColumnTypes()
	colNames := rows.Columns()

	slots := make([]any, len(colTypes))
	numericColsCount := 0
	for i, ct := range colTypes {
		slots[i] = reflect.New(ct.ScanType()).Interface()
		if isNumericKind(ct.ScanType()) {
			numericColsCount++
		}
	}

	// Pre-classify each column once before scanning rows so we never run
	// regexes, slice scans, or reflection per row.
	type tsColKind uint8
	const (
		tsColIgnore tsColKind = iota
		tsColTime
		tsColAgg
		tsColFallback
		tsColNumLabel
		tsColStrLabel
		tsColStrPtrLabel
	)
	type tsColSpec struct {
		kind     tsColKind
		aggIdx   int
		fieldKey telemetrytypes.TelemetryFieldKey
	}

	colSpecs := make([]tsColSpec, len(colTypes))
	labelColCount := 0
	aggColCount := 0
	for i, ptr := range slots {
		name := colNames[i]
		spec := tsColSpec{
			fieldKey: telemetrytypes.TelemetryFieldKey{Name: name},
		}
		switch ptr.(type) {
		case *time.Time:
			spec.kind = tsColTime
		case *float64, *float32, *int64, *int32, *uint64, *uint32,
			**float64, **float32, **int64, **int32, **uint64, **uint32:
			if m := aggRe.FindStringSubmatch(name); m != nil {
				spec.aggIdx, _ = strconv.Atoi(m[1])
				spec.kind = tsColAgg
				aggColCount++
			} else if numericColsCount == 1 || slices.Contains(legacyReservedColumnTargetAliases, name) {
				spec.kind = tsColFallback
			} else {
				spec.kind = tsColNumLabel
				labelColCount++
			}
		case *string:
			spec.kind = tsColStrLabel
			labelColCount++
		case **string:
			spec.kind = tsColStrPtrLabel
			labelColCount++
		default:
			spec.kind = tsColIgnore
		}
		colSpecs[i] = spec
	}

	type sKey struct {
		agg int
		key string // deterministic join of label values
	}
	type aggEntry struct {
		idx int
		val float64
	}
	seriesMap := map[sKey]*qbtypes.TimeSeries{}

	stepMs := uint64(step.Milliseconds())

	// Helper function to check if a timestamp represents a partial value
	isPartialValue := func(timestamp int64) bool {
		if stepMs == 0 || queryWindow == nil {
			return false
		}

		timestampMs := uint64(timestamp)

		// For the first interval, check if query start is misaligned
		// The first complete interval starts at the first timestamp >= queryWindow.From that is aligned to step
		firstCompleteInterval := queryWindow.From
		if queryWindow.From%stepMs != 0 {
			// Round up to next step boundary
			firstCompleteInterval = ((queryWindow.From / stepMs) + 1) * stepMs
		}

		// If timestamp is before the first complete interval, it's partial
		if timestampMs < firstCompleteInterval {
			return true
		}

		// For the last interval, check if it would extend beyond query end
		if timestampMs+stepMs > queryWindow.To {
			return queryWindow.To%stepMs != 0
		}

		return false
	}

	// Reusable per-row scratch buffers to avoid per-row heap allocations.
	lblVals := make([]string, 0, labelColCount)
	rowAggs := make([]aggEntry, 0, max(aggColCount, 1))

	for rows.Next() {
		if err := rows.Scan(slots...); err != nil {
			return nil, err
		}

		var (
			ts            int64
			fallbackValue float64 // value when NO __result_N columns exist
			fallbackSeen  bool
		)
		lblVals = lblVals[:0]
		rowAggs = rowAggs[:0]

		for idx, ptr := range slots {
			spec := &colSpecs[idx]
			switch spec.kind {
			case tsColTime:
				ts = ptr.(*time.Time).UnixMilli()

			case tsColAgg:
				if val, ok := extractFloat64(ptr); ok {
					rowAggs = append(rowAggs, aggEntry{idx: spec.aggIdx, val: val})
				}

			case tsColFallback:
				if val, ok := extractFloat64(ptr); ok {
					fallbackValue = val
					fallbackSeen = true
				}

			case tsColNumLabel:
				if val, ok := extractFloat64(ptr); ok {
					lblVals = append(lblVals, strconv.FormatFloat(val, 'g', -1, 64))
				}

			case tsColStrLabel:
				lblVals = append(lblVals, *ptr.(*string))

			case tsColStrPtrLabel:
				if sp := *ptr.(**string); sp != nil {
					lblVals = append(lblVals, *sp)
				} else {
					lblVals = append(lblVals, "")
				}
			}
		}

		// Edge-case: no __result_N columns, but a single numeric column present
		if len(rowAggs) == 0 && fallbackSeen {
			rowAggs = append(rowAggs, aggEntry{idx: 0, val: fallbackValue})
		}

		if ts == 0 || len(rowAggs) == 0 {
			continue // nothing useful
		}

		var labelsKey string
		switch len(lblVals) {
		case 0:
		case 1:
			labelsKey = lblVals[0]
		default:
			sort.Strings(lblVals)
			labelsKey = strings.Join(lblVals, ",")
		}

		partial := isPartialValue(ts)
		var builtLblObjs []*qbtypes.Label

		// one point per aggregation in this row
		for _, ae := range rowAggs {
			val := ae.val
			if math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}

			key := sKey{agg: ae.idx, key: labelsKey}

			series, ok := seriesMap[key]
			if !ok {
				if builtLblObjs == nil {
					builtLblObjs = make([]*qbtypes.Label, 0, labelColCount)
					for idx, ptr := range slots {
						spec := &colSpecs[idx]
						switch spec.kind {
						case tsColNumLabel:
							if numVal, ok := extractFloat64(ptr); ok {
								builtLblObjs = append(builtLblObjs, &qbtypes.Label{
									Key:   spec.fieldKey,
									Value: numVal,
								})
							}
						case tsColStrLabel:
							builtLblObjs = append(builtLblObjs, &qbtypes.Label{
								Key:   spec.fieldKey,
								Value: *ptr.(*string),
							})
						case tsColStrPtrLabel:
							s := ""
							if sp := *ptr.(**string); sp != nil {
								s = *sp
							}
							builtLblObjs = append(builtLblObjs, &qbtypes.Label{
								Key:   spec.fieldKey,
								Value: s,
							})
						}
					}
				}
				series = &qbtypes.TimeSeries{Labels: builtLblObjs}
				seriesMap[key] = series
			}
			series.Values = append(series.Values, &qbtypes.TimeSeriesValue{
				Timestamp: ts,
				Value:     val,
				Partial:   partial,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	maxAgg := -1
	for k := range seriesMap {
		if k.agg > maxAgg {
			maxAgg = k.agg
		}
	}
	if maxAgg < 0 {
		return &qbtypes.TimeSeriesData{
			QueryName: queryName,
		}, nil
	}

	buckets := make([]*qbtypes.AggregationBucket, maxAgg+1)
	for i := range buckets {
		buckets[i] = &qbtypes.AggregationBucket{
			Index: i,
			Alias: "__result_" + strconv.Itoa(i),
		}
	}
	for k, s := range seriesMap {
		buckets[k.agg].Series = append(buckets[k.agg].Series, s)
	}

	var nonEmpty []*qbtypes.AggregationBucket
	for _, b := range buckets {
		if len(b.Series) > 0 {
			nonEmpty = append(nonEmpty, b)
		}
	}

	return &qbtypes.TimeSeriesData{
		QueryName:    queryName,
		Aggregations: nonEmpty,
	}, nil
}

func isNumericKind(t reflect.Type) bool {
	if t == nil {
		return false
	}
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.UnsafePointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

func readAsScalar(rows driver.Rows, queryName string) (*qbtypes.ScalarData, error) {
	colNames := rows.Columns()
	colTypes := rows.ColumnTypes()

	cd := make([]*qbtypes.ColumnDescriptor, len(colNames))

	var aggIndex int64
	for i, name := range colNames {
		colType := qbtypes.ColumnTypeGroup
		// Builder queries aliases aggregation columns as __result_N (always numeric) and wraps group-by keys with toString (always string);
		// Raw Datastore queries may use any aliases.
		// Handling Builder queries, If name like __result_N -> aggregation, otherwise group-by column
		// Handling Raw Datastore queries, If type is numeric -> aggregation, otherwise group-by column
		// NOTE: For datastore queries, its wrong to assume that numeric columns are always aggregations, user might be grouping by on integer status_code.
		// However, we are fine with this for now. If need arises, simplest way would be to solve this on the frontend side by asking user a mapping of column names to column types.
		if aggRe.MatchString(name) || isNumericKind(colTypes[i].ScanType()) {
			colType = qbtypes.ColumnTypeAggregation
		}
		cd[i] = &qbtypes.ColumnDescriptor{
			TelemetryFieldKey: telemetrytypes.TelemetryFieldKey{Name: name},
			QueryName:         queryName,
			AggregationIndex:  aggIndex,
			Type:              colType,
		}
		if colType == qbtypes.ColumnTypeAggregation {
			aggIndex++
		}
	}

	// Pre-allocate scan slots once
	scan := make([]any, len(colTypes))
	for i := range scan {
		scan[i] = reflect.New(colTypes[i].ScanType()).Interface()
	}

	var data [][]any

	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return nil, err
		}

		// 2. deref each slot into the output row
		row := make([]any, len(scan))
		for i, cell := range scan {
			row[i] = derefValue(cell)
		}
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &qbtypes.ScalarData{
		QueryName: queryName,
		Columns:   cd,
		Data:      data,
	}, nil
}

func extractFloat64(ptr any) (float64, bool) {
	switch v := ptr.(type) {
	case *float64:
		return *v, true
	case *float32:
		return float64(*v), true
	case *int64:
		return float64(*v), true
	case *int32:
		return float64(*v), true
	case *uint64:
		return float64(*v), true
	case *uint32:
		return float64(*v), true
	case **float64:
		if v != nil && *v != nil {
			return **v, true
		}
	case **float32:
		if v != nil && *v != nil {
			return float64(**v), true
		}
	case **int64:
		if v != nil && *v != nil {
			return float64(**v), true
		}
	case **int32:
		if v != nil && *v != nil {
			return float64(**v), true
		}
	case **uint64:
		if v != nil && *v != nil {
			return float64(**v), true
		}
	case **uint32:
		if v != nil && *v != nil {
			return float64(**v), true
		}
	}
	return 0, false
}

func derefValue(v any) any {
	if v == nil {
		return nil
	}

	switch x := v.(type) {
	case *string:
		return *x
	case *float64:
		return *x
	case *float32:
		return *x
	case *int64:
		return *x
	case *int32:
		return *x
	case *uint64:
		return *x
	case *uint32:
		return *x
	case *bool:
		return *x
	case *time.Time:
		return *x
	case **string:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **float64:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **float32:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **int64:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **int32:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **uint64:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **uint32:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **bool:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	case **time.Time:
		if x == nil || *x == nil {
			return nil
		}
		return **x
	}

	val := reflect.ValueOf(v)

	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil
		}
		val = val.Elem()
	}

	return val.Interface()
}

func derefRawCell(cellPtr any) any {
	switch x := cellPtr.(type) {
	case *string:
		return *x
	case *time.Time:
		return *x
	case *uint64:
		return *x
	case *int64:
		return *x
	case *float64:
		return *x
	case *float32:
		return *x
	case *uint32:
		return *x
	case *int32:
		return *x
	case *uint16:
		return *x
	case *int16:
		return *x
	case *uint8:
		return *x
	case *int8:
		return *x
	case *bool:
		return *x
	case *[]byte:
		return *x
	case *[]string:
		return *x
	case *map[string]string:
		return *x
	case *map[string]float64:
		return *x
	case *map[string]bool:
		return *x
	}
	return reflect.ValueOf(cellPtr).Elem().Interface()
}

func readAsRaw(rows driver.Rows, queryName string) (*qbtypes.RawData, error) {
	colNames := rows.Columns()
	colTypes := rows.ColumnTypes()
	colCnt := len(colNames)

	// Precompute per-column metadata once instead of uppercasing DB types per cell.
	isJSON := make([]bool, colCnt)
	isTimestamp := make([]bool, colCnt)
	scanTypes := make([]reflect.Type, colCnt)
	for i := range colTypes {
		isJSON[i] = strings.HasPrefix(strings.ToUpper(colTypes[i].DatabaseTypeName()), "JSON")
		isTimestamp[i] = colNames[i] == "timestamp" || colNames[i] == "timestamp_datetime"
		scanTypes[i] = colTypes[i].ScanType()
	}

	var outRows []*qbtypes.RawRow

	for rows.Next() {
		// fresh copy of the scan slice (otherwise the driver reuses pointers)
		scan := make([]any, colCnt)
		for i := range scan {
			if isJSON[i] {
				// Since the driver fails to decode JSON/Dynamic into native Go values, we read it as raw bytes
				// TODO: check in future if fixed in the driver
				var v []byte
				scan[i] = &v
			} else {
				scan[i] = reflect.New(scanTypes[i]).Interface()
			}
		}

		if err := rows.Scan(scan...); err != nil {
			return nil, err
		}

		rr := qbtypes.RawRow{
			Data: make(map[string]any, colCnt),
		}

		for i, cellPtr := range scan {
			name := colNames[i]

			// de-reference the typed pointer to any
			val := derefRawCell(cellPtr)
			// Post-process JSON columns: unmarshal bytes into map[string]any
			if isJSON[i] {
				switch x := val.(type) {
				case []byte:
					var m map[string]any
					err := sonic.Unmarshal(x, &m)
					if err != nil {
						return nil, errors.WrapInternalf(err, CodeFailUnmarshalJSONColumn, "failed to unmarshal JSON column %s", name)
					}
					val = m
				default:
					// already a structured type (map[string]any, []any, etc.)
				}
			}

			// special-case: timestamp column
			if isTimestamp[i] {
				switch t := val.(type) {
				case time.Time:
					rr.Timestamp = t
				case uint64: // epoch-ns stored as integer
					rr.Timestamp = time.Unix(0, int64(t))
				case int64:
					rr.Timestamp = time.Unix(0, t)
				default:
					// leave zero time if unrecognised
				}
			}

			rr.Data[name] = val
		}
		outRows = append(outRows, &rr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &qbtypes.RawData{
		QueryName: queryName,
		Rows:      outRows,
	}, nil
}

// mergeSpanAttributeColumns merges (attributes_string, attributes_number, attributes_bool, resources_string) into
// unified "attributes" and "resource" keys, and parses the stringified `events`
// and `links` columns into structured slices. Raw DB columns are removed.
func mergeSpanAttributeColumns(data map[string]any) {
	attrStr, hasStr := data["attributes_string"]
	attrNum, hasNum := data["attributes_number"]
	attrBool, hasBool := data["attributes_bool"]
	// todo(nitya): move to resource json
	resStr, hasRes := data["resources_string"]
	if hasStr || hasNum || hasBool || hasRes {
		attributes := make(map[string]any)
		if m, ok := attrStr.(map[string]string); ok {
			for k, v := range m {
				attributes[k] = v
			}
		}
		if m, ok := attrNum.(map[string]float64); ok {
			for k, v := range m {
				attributes[k] = v
			}
		}
		if m, ok := attrBool.(map[string]bool); ok {
			for k, v := range m {
				attributes[k] = v
			}
		}
		delete(data, "attributes_string")
		delete(data, "attributes_number")
		delete(data, "attributes_bool")
		data["attributes"] = attributes

		resource := map[string]string{}
		if m, ok := resStr.(map[string]string); ok {
			resource = m
		}
		data["resource"] = resource
		delete(data, "resources_string")
	}

	if raw, ok := data["events"]; ok {
		data["events"] = spantypes.ParseEvents(raw)
	}
	if raw, ok := data["links"]; ok {
		data["links"] = spantypes.ParseLinks(raw)
	}
}

// numericAsFloat converts numeric types to float64 efficiently.
func numericAsFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case float32:
		return float64(x)
	case int32:
		return float64(x)
	case uint64:
		return float64(x)
	case uint32:
		return float64(x)
	case int:
		return float64(x)
	case uint:
		return float64(x)
	case int16:
		return float64(x)
	case int8:
		return float64(x)
	case uint16:
		return float64(x)
	case uint8:
		return float64(x)
	default:
		return math.NaN()
	}
}
