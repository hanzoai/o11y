# Native request logs v1

Use type 0x83 for ZIP request logs and type 3 for legacy JSON. Both feed the same handler after decoding. The binary receiver is registered only on Unix sockets or Pure-PQ TCP. Set RequirePurePQ for strict TCP, including loopback. Set BinaryOnly only after migrating all producers. The standalone o11y-agent and lux.network/log can still send legacy type 3.

Each offset is in bytes. Strings and repeated fields use ZAP text and relative object-pointer lists. The header holds version 1 at uint32 offset 0, app name at 8, version string at 16, resource pairs at 24 and records at 32. A resource pair holds key and value at 0 and 8.

Each 72-byte record carries signed 64-bit time, observed time and severity at 0, 8 and 16. Severity text, body, trace ID, span ID, event name and attributes occupy offsets 24 to 64 at eight-byte intervals. Attributes are 24-byte objects with a text key at 0, uint32 value tag at 8, uint32 key ID at 12 and value at 16. Tags 0 through 5 name null, text, bool, int64, uint64 and float64 respectively. ID 0 carries a literal key. Nonzero IDs carry no literal and use the immutable requestKeys table in typed.go. Never reinterpret a rejected frame as JSON.

The opt-in logwire build tag runs a ZIP HTTP request through both transports. It needs a matching ZIP build with Telemetry.BinaryLogs. In a private checkout, use a temporary main-module replacement and run the following.

```sh
cp go.mod /tmp/log-peer.mod
cp go.sum /tmp/log-peer.sum
go mod edit -modfile=/tmp/log-peer.mod -replace=zap-proto.io/zip=/tmp/log-zip-cloud
go test -modfile=/tmp/log-peer.mod -mod=mod -tags logwire ./pkg/zaplogreceiver
```
