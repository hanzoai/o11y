package impllmobs

import (
	"context"
	"errors"
	"testing"

	o11yerr "hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/types/llmobstypes"
	qbtypes "hanzo.ai/o11y/pkg/types/querybuildertypes/querybuildertypesv5"
	"hanzo.ai/o11y/pkg/valuer"
)

type stubQuerier struct {
	querier.Querier
	err error
}

func (s *stubQuerier) QueryRange(_ context.Context, _ valuer.UUID, _ *qbtypes.QueryRangeRequest) (*qbtypes.QueryRangeResponse, error) {
	return nil, s.err
}

func TestListViews_ReturnEmptyOnMissingGenAIField(t *testing.T) {
	notFound := o11yerr.NewNotFoundf(o11yerr.CodeNotFound, "field `gen_ai.usage.input_tokens` not found")
	m := NewModule(&stubQuerier{err: notFound}, nil)
	ctx := context.Background()
	orgID := valuer.GenerateUUID()
	q := &llmobstypes.ViewQuery{OrgSlug: "hanzo"}

	if sessions, err := m.ListSessions(ctx, orgID, q); err != nil || len(sessions) != 0 {
		t.Fatalf("ListSessions = (%v, %v), want ([], nil)", sessions, err)
	}
	if obs, err := m.ListObservations(ctx, orgID, q); err != nil || len(obs) != 0 {
		t.Fatalf("ListObservations = (%v, %v), want ([], nil)", obs, err)
	}
	if traces, err := m.ListTraces(ctx, orgID, q); err != nil || len(traces) != 0 {
		t.Fatalf("ListTraces = (%v, %v), want ([], nil)", traces, err)
	}
	if users, err := m.ListUsers(ctx, orgID, q); err != nil || len(users) != 0 {
		t.Fatalf("ListUsers = (%v, %v), want ([], nil)", users, err)
	}
}

func TestListViews_PropagateInternalErrors(t *testing.T) {
	boom := errors.New("clickhouse down")
	m := NewModule(&stubQuerier{err: boom}, nil)
	ctx := context.Background()
	orgID := valuer.GenerateUUID()
	q := &llmobstypes.ViewQuery{OrgSlug: "hanzo"}

	if _, err := m.ListSessions(ctx, orgID, q); !errors.Is(err, boom) {
		t.Fatalf("ListSessions err = %v, want %v", err, boom)
	}
}
