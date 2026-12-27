package datastoreprometheus

import (
	"encoding/json"
	"strconv"

	"github.com/prometheus/prometheus/model/labels"
	"hanzo.ai/o11y/pkg/prometheus"
)

// Unmarshals JSON into Prometheus labels. It does not preserve order.
func unmarshalLabels(s string, fingerprint uint64) ([]labels.Label, string, error) {
	var metricName string
	m := make(map[string]string)
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, metricName, err
	}
	res := make([]labels.Label, 0, len(m)+1)
	for n, v := range m {
		if n == "__name__" {
			metricName = v
		}

		res = append(res, labels.Label{
			Name:  n,
			Value: v,
		})
	}
	res = append(res, labels.Label{
		Name:  prometheus.FingerprintAsPromLabelName,
		Value: strconv.FormatUint(fingerprint, 10),
	})
	return res, metricName, nil
}
