package querybuildertypesv5

import (
	"bytes"
	"encoding/json"
	"maps"

	"hanzo.ai/o11y/pkg/types/cachetypes"
)

var _ cachetypes.Cacheable = (*CachedData)(nil)

type CachedBucket struct {
	StartMs uint64          `json:"startMs"`
	EndMs   uint64          `json:"endMs"`
	Type    RequestType     `json:"type"`
	Value   json.RawMessage `json:"value"`
	Stats   ExecStats       `json:"stats"`
}

func (c *CachedBucket) Clone() *CachedBucket {
	return &CachedBucket{
		StartMs: c.StartMs,
		EndMs:   c.EndMs,
		Type:    c.Type,
		Value:   bytes.Clone(c.Value),
		Stats: ExecStats{
			RowsScanned:   c.Stats.RowsScanned,
			BytesScanned:  c.Stats.BytesScanned,
			DurationMS:    c.Stats.DurationMS,
			StepIntervals: maps.Clone(c.Stats.StepIntervals),
		},
	}
}

// CachedData represents the full cached data for a query.
type CachedData struct {
	Buckets  []*CachedBucket `json:"buckets"`
	Warnings []string        `json:"warnings"`
}

func (c *CachedData) UnmarshalBinary(data []byte) error {
	return json.Unmarshal(data, c)
}

func (c *CachedData) MarshalBinary() ([]byte, error) {
	return json.Marshal(c)
}

func (c *CachedData) Clone() cachetypes.Cacheable {
	clonedCachedData := new(CachedData)
	n := len(c.Buckets)
	clonedCachedData.Buckets = make([]*CachedBucket, n)

	if n > 0 {
		totalValueBytes := 0
		for _, b := range c.Buckets {
			if b != nil {
				totalValueBytes += len(b.Value)
			}
		}

		backing := make([]CachedBucket, n)
		var valueSlab []byte
		if totalValueBytes > 0 {
			valueSlab = make([]byte, totalValueBytes)
		}

		off := 0
		for i, b := range c.Buckets {
			if b == nil {
				continue
			}
			dst := &backing[i]
			dst.StartMs = b.StartMs
			dst.EndMs = b.EndMs
			dst.Type = b.Type
			if b.Value != nil {
				vLen := len(b.Value)
				if vLen == 0 {
					dst.Value = json.RawMessage{}
				} else {
					slice := valueSlab[off : off+vLen : off+vLen]
					copy(slice, b.Value)
					dst.Value = slice
					off += vLen
				}
			}
			dst.Stats = ExecStats{
				RowsScanned:   b.Stats.RowsScanned,
				BytesScanned:  b.Stats.BytesScanned,
				DurationMS:    b.Stats.DurationMS,
				StepIntervals: maps.Clone(b.Stats.StepIntervals),
			}
			clonedCachedData.Buckets[i] = dst
		}
	}

	clonedCachedData.Warnings = make([]string, len(c.Warnings))
	copy(clonedCachedData.Warnings, c.Warnings)

	return clonedCachedData
}

// Cost approximates the retained bytes of this CachedData for use as the
// ristretto cache cost. The dominant contributor is the serialized bucket
// values (json.RawMessage); other fields are fixed-size or small strings.
func (c *CachedData) Cost() int64 {
	var size int64
	for _, b := range c.Buckets {
		if b == nil {
			continue
		}
		// Value is the bulk of the payload
		size += int64(len(b.Value))
	}
	for _, w := range c.Warnings {
		size += int64(len(w))
	}
	return size
}
