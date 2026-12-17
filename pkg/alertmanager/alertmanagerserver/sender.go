package alertmanagerserver

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/nflog"
	"github.com/prometheus/alertmanager/nflog/nflogpb"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/types"

	)

// Gate says whether this replica sends notifications now. The host that runs several
// replicas implements it over its lease; one that runs a single replica passes none and
// every replica sends, as before. An answer must be true when the lease cannot be read:
// a duplicate is better than silence.
type Gate interface {
	Holds(ctx context.Context) bool
}

// sender lets one replica at a time notify. A replica that does not hold the gate
// drops the group (its alerts stay in memory and the holder sends them); one that has
// just taken the gate first loads the notification log the previous holder saved, so
// nothing already sent is sent again.
type sender struct {
	gate Gate
	srv  *Server

	mu      sync.Mutex
	holding bool
}

// Exec is the pipeline's first stage.
func (s *sender) Exec(ctx context.Context, _ *slog.Logger, alerts ...*types.Alert) (context.Context, []*types.Alert, error) {
	if !s.gate.Holds(ctx) {
		s.mu.Lock()
		s.holding = false
		s.mu.Unlock()
		return ctx, nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.holding {
		if err := s.srv.loadNFLog(ctx); err != nil {
			s.srv.logger.WarnContext(ctx, "notification log not loaded on takeover", "err", err)
		}
		s.holding = true
	}
	return ctx, alerts, nil
}

// saving records each send in the shared state as it happens, so a successor sees it.
type saving struct {
	notify.NotificationLog
	srv *Server
}

func (l saving) Log(r *nflogpb.Receiver, gkey string, firing, resolved []uint64, store *nflog.Store, expiry time.Duration) error {
	if err := l.NotificationLog.Log(r, gkey, firing, resolved, store, expiry); err != nil {
		return err
	}
	if err := l.srv.saveNFLog(context.Background()); err != nil {
		l.srv.logger.Warn("notification log not saved", "err", err)
	}
	return nil
}
