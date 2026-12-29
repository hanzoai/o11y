package zaplogreceiver

import (
	"math"

	"hanzo.ai/o11y/pkg/internal/zapwire"
	"lux.network/zap"
)

// MsgLogBatchBinary is the typed request-log message produced by ZIP.
// V1 uses a 40-byte header and lists of resource pairs, records and facts.
const MsgLogBatchBinary uint16 = 0x83

func decodeBinary(msg *zap.Message) (LogBatch, error) {
	root := msg.Root()
	if root.IsNull() || root.Offset() > msg.Size()-40 || root.Uint32(0) != 1 {
		return LogBatch{}, zapwire.ErrFrame
	}
	d := zapwire.Decoder{Budget: msg.Size() - zap.HeaderSize - 40}
	out := LogBatch{AppName: d.Text(root, 8), Version: d.Text(root, 16), Resource: d.Pairs(root, 24)}
	rows := d.List(root, 32, 72)
	if d.Err != nil {
		return LogBatch{}, d.Err
	}
	out.Records = make([]LogRecord, rows.Len())
	for i := range out.Records {
		row := d.Row(rows, i, 72)
		if d.Err != nil {
			return LogBatch{}, d.Err
		}
		r := &out.Records[i]
		r.TimeUnixNs = row.Int64(0)
		r.ObservedTimeUnixNs = row.Int64(8)
		r.Severity = int(row.Int64(16))
		if int64(r.Severity) != row.Int64(16) {
			return LogBatch{}, zapwire.ErrFrame
		}
		r.SeverityText = d.Text(row, 24)
		r.Body = d.Text(row, 32)
		r.TraceID = d.Text(row, 40)
		r.SpanID = d.Text(row, 48)
		r.EventName = d.Text(row, 56)
		attrs := d.List(row, 64, 24)
		if attrs.Len() > 0 {
			r.Attributes = make(map[string]any, attrs.Len())
		}
		for j := range attrs.Len() {
			a := d.Row(attrs, j, 24)
			if d.Err != nil {
				return LogBatch{}, d.Err
			}
			key := d.Text(a, 0)
			if id := a.Uint32(12); id != 0 {
				if id >= uint32(len(requestKeys)) || a.Uint64(0) != 0 {
					return LogBatch{}, zapwire.ErrFrame
				}
				key = requestKeys[id]
			}
			if _, duplicate := r.Attributes[key]; duplicate {
				return LogBatch{}, zapwire.ErrFrame
			}
			var v any
			switch a.Uint32(8) {
			case 0:
			case 1:
				v = d.Text(a, 16)
			case 2:
				if a.Uint64(16) > 1 {
					return LogBatch{}, zapwire.ErrFrame
				}
				v = a.Uint64(16) == 1
			case 3:
				v = a.Int64(16)
			case 4:
				v = a.Uint64(16)
			case 5:
				f := a.Float64(16)
				if math.IsInf(f, 0) || math.IsNaN(f) {
					return LogBatch{}, zapwire.ErrFrame
				}
				v = f
			default:
				return LogBatch{}, zapwire.ErrFrame
			}
			r.Attributes[key] = v
		}
		if d.Err != nil {
			return LogBatch{}, d.Err
		}
	}
	return out, nil
}

// V1 field IDs match ZIP. New keys are encoded inline with ID zero.
var requestKeys = [...]string{
	"", "http.request.method", "url.path", "http.response.status_code", "http.route",
	"hanzo.org", "hanzo.user", "hanzo.request", "client.address", "duration_ms", "error",
}
