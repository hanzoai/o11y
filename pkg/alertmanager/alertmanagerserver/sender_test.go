package alertmanagerserver

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/alertmanager/nflog"
	"github.com/prometheus/alertmanager/nflog/nflogpb"
	"github.com/prometheus/alertmanager/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"hanzo.ai/o11y/pkg/types/alertmanagertypes/alertmanagertypestest"
)

// lease is a gate over one holder name shared by the replicas of a test.
type lease struct {
	holder *atomic.Value
	me     string
}

func (l lease) Holds(context.Context) bool { return l.holder.Load().(string) == l.me }

func replica(t *testing.T, name string, holder *atomic.Value, shared *alertmanagertypestest.StateStore) (*Server, *sender, saving) {
	t.Helper()
	srv := &Server{logger: slog.New(slog.DiscardHandler), orgID: "org", stateStore: shared}
	log, err := nflog.New(nflog.Options{Retention: time.Hour, Metrics: prometheus.NewRegistry(), Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	srv.nflog = log
	g := lease{holder: holder, me: name}
	return srv, &sender{gate: g, srv: srv}, saving{NotificationLog: log, srv: srv}
}

func recv() *nflogpb.Receiver { return &nflogpb.Receiver{GroupName: "g", Integration: "webhook"} }

var alert = []*types.Alert{{}}

func pass(t *testing.T, s *sender) int {
	_, out, err := s.Exec(context.Background(), nil, alert...)
	require.NoError(t, err)
	return len(out)
}

func sent(t *testing.T, srv *Server) int {
	es, err := srv.nflog.Query(nflog.QReceiver(recv()), nflog.QGroupKey("k"))
	if err == nflog.ErrNotFound {
		return 0
	}
	require.NoError(t, err)
	return len(es)
}

// Two replicas holding the same alerts: one sends.
func TestOneReplicaSendsAtATime(t *testing.T) {
	var holder atomic.Value
	holder.Store("a")
	shared := alertmanagertypestest.NewStateStore()
	_, a, _ := replica(t, "a", &holder, shared)
	_, b, _ := replica(t, "b", &holder, shared)
	if pass(t, a) != 1 || pass(t, b) != 0 {
		t.Fatal("exactly the holder passes the group on to send")
	}
}

// A replica that takes over knows what the last one sent, so it does not send it again.
func TestTakeoverDoesNotResend(t *testing.T) {
	var holder atomic.Value
	holder.Store("a")
	shared := alertmanagertypestest.NewStateStore()
	_, a, alog := replica(t, "a", &holder, shared)
	bsrv, b, _ := replica(t, "b", &holder, shared)
	require.Equal(t, 1, pass(t, a))
	require.NoError(t, alog.Log(recv(), "k", []uint64{1}, nil, nil, time.Hour))
	holder.Store("b")
	require.Equal(t, 1, pass(t, b))
	require.Equal(t, 1, sent(t, bsrv), "the new holder starts from the old holder's log")
}

// A holder that dies between deciding to send and recording it leaves nothing saved,
// so the next holder sends: delivery is at least once.
func TestHolderDyingMidSendStillDelivers(t *testing.T) {
	var holder atomic.Value
	holder.Store("a")
	shared := alertmanagertypestest.NewStateStore()
	_, a, _ := replica(t, "a", &holder, shared)
	bsrv, b, _ := replica(t, "b", &holder, shared)
	require.Equal(t, 1, pass(t, a)) // a starts to send, and is gone before it records
	holder.Store("b")
	require.Equal(t, 1, pass(t, b))
	require.Equal(t, 0, sent(t, bsrv), "nothing was recorded, so the dedup stage lets b send")
}
