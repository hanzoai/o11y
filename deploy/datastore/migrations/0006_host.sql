-- Host samples are complete at insert. No join against another tenant's
-- anonymous series, no extra metadata write, and no hourly rounding.
-- Keep the primary index small. A retry replaces only an exact series at
-- the same millisecond in the same org. Retention follows event policy.
CREATE TABLE IF NOT EXISTS event.host
(
    org LowCardinality(String),
    unix_milli Int64 CODEC(DoubleDelta, ZSTD(1)),
    metric_name LowCardinality(String),
    labels String CODEC(ZSTD(3)),
    value Float64 CODEC(Gorilla, ZSTD(1)),
    CONSTRAINT owned CHECK notEmpty(org),
    CONSTRAINT named CHECK notEmpty(JSONExtractString(labels, 'host.name')),
    CONSTRAINT valid CHECK unix_milli > 0 AND isFinite(value) AND value >= 0
)
ENGINE = ReplacingMergeTree
PARTITION BY toDate(unix_milli / 1000)
PRIMARY KEY (org, unix_milli)
ORDER BY (org, unix_milli, metric_name, labels);
