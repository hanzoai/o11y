package opamp

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/instrumentation"
	model "hanzo.ai/o11y/pkg/query-service/app/opamp/model"
	"hanzo.ai/o11y/pkg/valuer"
)

var opAmpServer *Server

type Server struct {
	httpServer *http.Server
	agents     *model.Agents
	logger     *slog.Logger

	agentConfigProvider AgentConfigProvider

	// cleanups to be run when stopping the server
	cleanups []func()
	mu       sync.Mutex
}

const capabilities = model.ServerCapabilitiesAcceptsEffectiveConfig |
	model.ServerCapabilitiesOffersRemoteConfig |
	model.ServerCapabilitiesAcceptsStatus

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

type wsConnection struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (c *wsConnection) Send(_ context.Context, msg *model.ServerToAgent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteJSON(msg)
}

func (c *wsConnection) Disconnect() error {
	return c.conn.Close()
}

func (c *wsConnection) RemoteAddr() net.Addr {
	return c.conn.RemoteAddr()
}

func (c *wsConnection) Connection() net.Conn {
	return c.conn.UnderlyingConn()
}

func InitializeServer(
	agents *model.Agents,
	agentConfigProvider AgentConfigProvider,
	instrumentation instrumentation.Instrumentation,
) *Server {
	if agents == nil {
		agents = &model.AllAgents
	}

	opAmpServer = &Server{
		agents:              agents,
		agentConfigProvider: agentConfigProvider,
		logger:              instrumentation.Logger(),
	}
	return opAmpServer
}

func (srv *Server) Start(listener string) error {
	unsubscribe := srv.agentConfigProvider.SubscribeToConfigUpdates(func() {
		err := srv.agents.RecommendLatestConfigToAll(srv.agentConfigProvider)
		if err != nil {
			srv.logger.Error(
				"could not roll out latest config recommendation to connected agents", errors.Attr(err),
			)
		}
	})
	srv.mu.Lock()
	srv.cleanups = append(srv.cleanups, unsubscribe)
	mux := http.NewServeMux()
	mux.HandleFunc("/", srv.handleWS)
	httpSrv := &http.Server{
		Addr:              listener,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	srv.httpServer = httpSrv
	srv.mu.Unlock()

	ln, err := net.Listen("tcp", listener)
	if err != nil {
		return err
	}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			srv.logger.Error("opamp ws server stopped unexpectedly", errors.Attr(err))
		}
	}()
	return nil
}

func (srv *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		srv.logger.Error("opamp websocket upgrade failed", errors.Attr(err))
		return
	}
	wsc := &wsConnection{conn: conn}
	defer func() {
		srv.onDisconnect(wsc)
		_ = conn.Close()
	}()

	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg model.AgentToServer
		if err := json.Unmarshal(payload, &msg); err != nil {
			srv.logger.Warn("opamp invalid JSON message", errors.Attr(err))
			continue
		}
		resp := srv.OnMessage(r.Context(), wsc, &msg)
		if resp != nil {
			if err := wsc.Send(r.Context(), resp); err != nil {
				return
			}
		}
	}
}

func (srv *Server) Stop() {
	srv.mu.Lock()
	cleanups := srv.cleanups
	srv.cleanups = nil
	httpSrv := srv.httpServer
	srv.mu.Unlock()

	for _, cleanup := range cleanups {
		defer cleanup()
	}

	if httpSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}
}

func (srv *Server) onDisconnect(conn model.Connection) {
	srv.agents.RemoveConnection(conn)
}

func (srv *Server) OnMessage(ctx context.Context, conn model.Connection, msg *model.AgentToServer) *model.ServerToAgent {
	agentID, _ := valuer.NewUUIDFromBytes(msg.GetInstanceUid())

	var orgID valuer.UUID
	orgIDs, err := srv.agents.OrgGetter.ListByOwnedKeyRange(context.Background())
	if err == nil && len(orgIDs) == 1 {
		orgID = orgIDs[0].ID
	}

	agent, created, err := srv.agents.FindOrCreateAgent(agentID.String(), conn, orgID)
	if err != nil {
		srv.logger.Error("failed to find or create agent", "agent_id", agentID.String(), errors.Attr(err))

		return &model.ServerToAgent{
			InstanceUid: msg.GetInstanceUid(),
			ErrorResponse: &model.ServerErrorResponse{
				Type: model.ServerErrorResponseTypeUnavailable,
				RetryInfo: &model.RetryInfo{
					RetryAfterNanoseconds: uint64(5 * time.Second),
				},
			},
		}
	}

	if created {
		agent.CanLB = model.ExtractLbFlag(msg.AgentDescription)
		srv.logger.Debug(
			"new agent added", "can_lb", agent.CanLB,
			"agent_id", agent.AgentID,
			"status", agent.Status,
		)
	}

	response := &model.ServerToAgent{
		InstanceUid:  msg.GetInstanceUid(),
		Capabilities: uint64(capabilities),
	}

	agent.UpdateStatus(msg, response, srv.agentConfigProvider)

	return response
}

func Ready() bool {
	if opAmpServer == nil {
		return false
	}
	if opAmpServer.agents.Count() == 0 {
		slog.Warn("no agents available, all agent config requests will be rejected")
		return false
	}
	return true
}

func Subscribe(orgId valuer.UUID, agentId string, hash string, f model.OnChangeCallback) {
	model.ListenToConfigUpdate(orgId, agentId, hash, f)
}
