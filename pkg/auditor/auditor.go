package auditor

import (
	"context"

	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/types/audittypes"
)

var (
	ErrCodeAuditExportFailed = errors.MustNewCode("audit_export_failed")
)

type Auditor interface {
	factory.ServiceWithHealthy

	// Audit emits an audit event. It is fire-and-forget: callers never block on audit outcomes.
	Audit(ctx context.Context, event audittypes.AuditEvent)
}
