package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/sqlstore"
	"hanzo.ai/o11y/pkg/types/opamptypes"
	"hanzo.ai/o11y/pkg/valuer"
)

type Agent struct {
	opamptypes.StorableAgent
	remoteConfig *AgentRemoteConfig
	Status       *AgentToServer

	// can this agent be load balancer
	CanLB bool

	// is this agent setup as load balancer
	IsLb bool

	conn      Connection
	connMutex sync.Mutex
	mux       sync.RWMutex
	store     sqlstore.SQLStore
	logger    *slog.Logger
}

// set in agent description when agent is capable of supporting
// lb exporter configuration. values: 1 (true) or 0 (false)
const lbExporterFlag = "capabilities.lbexporter"

func New(store sqlstore.SQLStore, logger *slog.Logger, orgID valuer.UUID, agentID string, conn Connection) *Agent {
	return &Agent{
		StorableAgent: opamptypes.NewStorableAgent(store, orgID, agentID, opamptypes.AgentStatusConnected),
		conn:          conn,
		store:         store,
		logger:        logger,
	}
}

// Upsert inserts or updates the agent in the database.
func (agent *Agent) Upsert() error {
	agent.mux.Lock()
	defer agent.mux.Unlock()

	_, err := agent.store.BunDB().NewInsert().
		Model(&agent.StorableAgent).
		On("CONFLICT (agent_id) DO UPDATE").
		Set("updated_at = EXCLUDED.updated_at").
		Set("config = EXCLUDED.config").
		Set("status = EXCLUDED.status").
		Exec(context.Background())
	if err != nil {
		return err
	}

	return nil
}

// keep only the last 50 agents in the database
func (agent *Agent) KeepOnlyLast50Agents(ctx context.Context) {
	_, err := agent.store.BunDB().
		NewDelete().
		Model(new(opamptypes.StorableAgent)).
		Where("org_id = ?", agent.OrgID).
		Where("agent_id NOT IN (?)",
			agent.store.BunDB().
				NewSelect().
				ColumnExpr("distinct(agent_id)").
				Model(new(opamptypes.StorableAgent)).
				Where("org_id = ?", agent.OrgID).
				OrderExpr("created_at DESC").
				Limit(50)).
		Exec(ctx)
	if err != nil {
		agent.logger.Error("failed to delete old agents", errors.Attr(err))
	}
}

// ExtractLbFlag extracts lb exporter support flag from agent description.
func ExtractLbFlag(agentDescr *AgentDescription) bool {
	if agentDescr == nil {
		return false
	}

	for _, kv := range agentDescr.NonIdentifyingAttributes {
		if kv == nil || kv.Value == nil || kv.Value.StringValue == nil {
			continue
		}
		if kv.Key == lbExporterFlag && *kv.Value.StringValue == "1" {
			return true
		}
	}
	return false
}

func (agent *Agent) agentDescriptionChanged(newStatus *AgentToServer) bool {
	if newStatus.AgentDescription == nil {
		return false
	}
	if reflect.DeepEqual(agent.Status.AgentDescription, newStatus.AgentDescription) {
		return false
	}
	agent.CanLB = ExtractLbFlag(newStatus.AgentDescription)
	return true
}

func (agent *Agent) updateRemoteConfigStatus(newStatus *AgentToServer) {
	if newStatus.RemoteConfigStatus == nil ||
		reflect.DeepEqual(agent.Status.RemoteConfigStatus, newStatus.RemoteConfigStatus) {
		return
	}

	hash := string(newStatus.RemoteConfigStatus.LastRemoteConfigHash)
	switch newStatus.RemoteConfigStatus.Status {
	case opamptypes.RemoteConfigStatusApplied:
		onConfigSuccess(agent.OrgID, agent.AgentID, hash)
	case opamptypes.RemoteConfigStatusFailed:
		onConfigFailure(agent.OrgID, agent.AgentID, hash, newStatus.RemoteConfigStatus.ErrorMessage)
	}
}

func (agent *Agent) handleFirstStatus(newStatus *AgentToServer, configProvider AgentConfigProvider) {
	if agent.Status != nil {
		return
	}

	agent.Status = &AgentToServer{
		RemoteConfigStatus: &RemoteConfigStatus{
			Status: opamptypes.RemoteConfigStatusUnset,
		},
	}

	if newStatus.RemoteConfigStatus == nil ||
		newStatus.RemoteConfigStatus.Status == opamptypes.RemoteConfigStatusUnset {
		return
	}

	agent.Status.AgentDescription = newStatus.AgentDescription

	rawHash := string(newStatus.RemoteConfigStatus.LastRemoteConfigHash)
	deployStatus, err := configProvider.GetDeployStatusByHash(context.Background(), agent.OrgID, agent.OrgID.String()+rawHash)
	if err != nil {
		return
	}

	agent.Status.RemoteConfigStatus.Status = opamptypes.DeployStatusToRemoteConfigStatus[deployStatus]

	if deployStatus != opamptypes.Deployed && deployStatus != opamptypes.DeployFailed {
		ListenToConfigUpdate(agent.OrgID, agent.AgentID, rawHash, configProvider.ReportConfigDeploymentStatus)
	}
}

func (agent *Agent) updateStatusField(newStatus *AgentToServer, configProvider AgentConfigProvider) bool {
	agent.handleFirstStatus(newStatus, configProvider)
	agentDescrChanged := agent.agentDescriptionChanged(newStatus)
	if newStatus.Health != nil && newStatus.Health.Healthy {
		agent.TimeAuditable.UpdatedAt = time.Unix(0, int64(newStatus.Health.StartTimeUnixNano)).UTC()
	}
	agent.updateRemoteConfigStatus(newStatus)
	agent.Status = newStatus
	return agentDescrChanged
}

func (agent *Agent) updateEffectiveConfig(newStatus *AgentToServer, response *ServerToAgent) {
	if newStatus.EffectiveConfig != nil {
		if newStatus.EffectiveConfig.ConfigMap != nil {
			agent.Status.EffectiveConfig = newStatus.EffectiveConfig

			agent.Config = ""
			for _, cfg := range newStatus.EffectiveConfig.ConfigMap.ConfigMap {
				agent.Config = string(cfg.Body)
			}
		}
	}
}

func (agent *Agent) hasCapability(capability AgentCapabilities) bool {
	return agent.Status.Capabilities&uint64(capability) != 0
}

func (agent *Agent) UpdateStatus(
	statusMsg *AgentToServer,
	response *ServerToAgent,
	configProvider AgentConfigProvider,
) {
	agent.mux.Lock()
	defer agent.mux.Unlock()
	agent.processStatusUpdate(statusMsg, response, configProvider)
}

func (agent *Agent) processStatusUpdate(
	newStatus *AgentToServer,
	response *ServerToAgent,
	configProvider AgentConfigProvider,
) {
	lostPreviousUpdate := (agent.Status == nil) || (agent.Status != nil && agent.Status.SequenceNum+1 != newStatus.SequenceNum)

	agentDescrChanged := agent.updateStatusField(newStatus, configProvider)

	effectiveConfigOmitted := newStatus.EffectiveConfig == nil &&
		agent.hasCapability(AgentCapabilitiesReportsEffectiveConfig)

	remoteConfigStatusOmitted := newStatus.RemoteConfigStatus == nil &&
		agent.hasCapability(AgentCapabilitiesReportsRemoteConfig)

	healthOmitted := newStatus.Health == nil &&
		agent.hasCapability(AgentCapabilitiesReportsHealth)

	statusIsCompressed := effectiveConfigOmitted || remoteConfigStatusOmitted || healthOmitted

	if statusIsCompressed && lostPreviousUpdate {
		response.Flags |= uint64(ServerToAgentFlagsReportFullState)
	}

	agent.updateEffectiveConfig(newStatus, response)

	configChanged := false
	if agentDescrChanged {
		if newStatus.EffectiveConfig == nil || newStatus.EffectiveConfig.ConfigMap == nil {
			response.Flags = uint64(ServerToAgentFlagsReportFullState)
			return
		}

		configChanged = agent.updateRemoteConfig(configProvider)
	}

	if configChanged ||
		(agent.Status.RemoteConfigStatus != nil && agent.remoteConfig != nil &&
			!bytes.Equal(agent.Status.RemoteConfigStatus.LastRemoteConfigHash, agent.remoteConfig.ConfigHash)) {
		response.RemoteConfig = agent.remoteConfig
		agent.SendToAgent(response)

		ListenToConfigUpdate(
			agent.OrgID,
			agent.AgentID,
			string(response.RemoteConfig.ConfigHash),
			configProvider.ReportConfigDeploymentStatus,
		)
	}
}

func (agent *Agent) updateRemoteConfig(configProvider AgentConfigProvider) bool {
	recommendedConfig, confId, err := configProvider.RecommendAgentConfig(agent.OrgID, []byte(agent.Config))
	if err != nil {
		agent.logger.Error("could not generate config recommendation for agent", "agent_id", agent.AgentID, errors.Attr(err))
		return false
	}

	cfg := AgentRemoteConfig{
		Config: &AgentConfigMap{
			ConfigMap: map[string]*AgentConfigFile{},
		},
	}

	cfg.Config.ConfigMap[CollectorConfigFilename] = &AgentConfigFile{
		Body:        recommendedConfig,
		ContentType: "application/x-yaml",
	}

	if len(confId) < 1 {
		agent.logger.Error("config provider recommended a config with empty conf_id, using content hash for config_id")

		hash := sha256.New()
		for k, v := range cfg.Config.ConfigMap {
			hash.Write([]byte(k))
			hash.Write(v.Body)
			hash.Write([]byte(v.ContentType))
		}
		cfg.ConfigHash = hash.Sum(nil)
	} else {
		cfg.ConfigHash = []byte(confId)
	}

	configChanged := !isEqualRemoteConfig(agent.remoteConfig, &cfg)

	agent.remoteConfig = &cfg

	return configChanged
}

func isEqualRemoteConfig(c1, c2 *AgentRemoteConfig) bool {
	if c1 == c2 {
		return true
	}
	if c1 == nil || c2 == nil {
		return false
	}
	return isEqualConfigSet(c1.Config, c2.Config)
}

func isEqualConfigSet(c1, c2 *AgentConfigMap) bool {
	if c1 == c2 {
		return true
	}
	if c1 == nil || c2 == nil {
		return false
	}
	if len(c1.ConfigMap) != len(c2.ConfigMap) {
		return false
	}
	for k, v1 := range c1.ConfigMap {
		v2, ok := c2.ConfigMap[k]
		if !ok {
			return false
		}
		if !isEqualConfigFile(v1, v2) {
			return false
		}
	}
	return true
}

func isEqualConfigFile(f1, f2 *AgentConfigFile) bool {
	if f1 == f2 {
		return true
	}
	if f1 == nil || f2 == nil {
		return false
	}
	return bytes.Equal(f1.Body, f2.Body) && f1.ContentType == f2.ContentType
}

func (agent *Agent) SendToAgent(msg *ServerToAgent) {
	agent.connMutex.Lock()
	defer agent.connMutex.Unlock()

	_ = agent.conn.Send(context.Background(), msg)
}
