package model

import (
	"context"
	"net"

	"hanzo.ai/o11y/pkg/types/opamptypes"
)

// Native Go OpAMP JSON/WebSocket types (zero protobuf, zero zap2pb).

type Connection interface {
	Send(ctx context.Context, msg *ServerToAgent) error
	Disconnect() error
	RemoteAddr() net.Addr
	Connection() net.Conn
}

type AgentCapabilities uint64

const (
	AgentCapabilitiesReportsStatus          AgentCapabilities = 1 << 0
	AgentCapabilitiesAcceptsRemoteConfig    AgentCapabilities = 1 << 1
	AgentCapabilitiesReportsEffectiveConfig AgentCapabilities = 1 << 2
	AgentCapabilitiesReportsRemoteConfig    AgentCapabilities = 1 << 6
	AgentCapabilitiesReportsHealth          AgentCapabilities = 1 << 7
)

type ServerCapabilities uint64

const (
	ServerCapabilitiesAcceptsStatus          ServerCapabilities = 1 << 0
	ServerCapabilitiesOffersRemoteConfig     ServerCapabilities = 1 << 1
	ServerCapabilitiesAcceptsEffectiveConfig ServerCapabilities = 1 << 2
)

type ServerToAgentFlags uint64

const (
	ServerToAgentFlagsReportFullState ServerToAgentFlags = 1 << 0
)

type ServerErrorResponseType int32

const (
	ServerErrorResponseTypeUnknown     ServerErrorResponseType = 0
	ServerErrorResponseTypeBadRequest  ServerErrorResponseType = 1
	ServerErrorResponseTypeUnavailable ServerErrorResponseType = 2
)

type AnyValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	IntValue    *int64   `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

type KeyValue struct {
	Key   string    `json:"key"`
	Value *AnyValue `json:"value,omitempty"`
}

type AgentDescription struct {
	IdentifyingAttributes    []*KeyValue `json:"identifyingAttributes,omitempty"`
	NonIdentifyingAttributes []*KeyValue `json:"nonIdentifyingAttributes,omitempty"`
}

type AgentConfigFile struct {
	Body        []byte `json:"body,omitempty"`
	ContentType string `json:"contentType,omitempty"`
}

type AgentConfigMap struct {
	ConfigMap map[string]*AgentConfigFile `json:"configMap,omitempty"`
}

type AgentRemoteConfig struct {
	Config     *AgentConfigMap `json:"config,omitempty"`
	ConfigHash []byte          `json:"configHash,omitempty"`
}

type EffectiveConfig struct {
	ConfigMap *AgentConfigMap `json:"configMap,omitempty"`
}

type RemoteConfigStatus struct {
	LastRemoteConfigHash []byte                        `json:"lastRemoteConfigHash,omitempty"`
	Status               opamptypes.RemoteConfigStatus `json:"status,omitempty"`
	ErrorMessage         string                        `json:"errorMessage,omitempty"`
}

type ComponentHealth struct {
	Healthy           bool   `json:"healthy,omitempty"`
	StartTimeUnixNano uint64 `json:"startTimeUnixNano,omitempty"`
	LastError         string `json:"lastError,omitempty"`
}

type RetryInfo struct {
	RetryAfterNanoseconds uint64 `json:"retryAfterNanoseconds,omitempty"`
}

type ServerErrorResponse struct {
	Type         ServerErrorResponseType `json:"type,omitempty"`
	ErrorMessage string                  `json:"errorMessage,omitempty"`
	RetryInfo    *RetryInfo              `json:"retryInfo,omitempty"`
}

type AgentToServer struct {
	InstanceUid        []byte              `json:"instanceUid,omitempty"`
	SequenceNum        uint64              `json:"sequenceNum,omitempty"`
	AgentDescription   *AgentDescription   `json:"agentDescription,omitempty"`
	Capabilities       uint64              `json:"capabilities,omitempty"`
	Health             *ComponentHealth    `json:"health,omitempty"`
	EffectiveConfig    *EffectiveConfig    `json:"effectiveConfig,omitempty"`
	RemoteConfigStatus *RemoteConfigStatus `json:"remoteConfigStatus,omitempty"`
}

func (m *AgentToServer) GetInstanceUid() []byte {
	if m == nil {
		return nil
	}
	return m.InstanceUid
}

type ServerToAgent struct {
	InstanceUid   []byte               `json:"instanceUid,omitempty"`
	ErrorResponse *ServerErrorResponse `json:"errorResponse,omitempty"`
	RemoteConfig  *AgentRemoteConfig   `json:"remoteConfig,omitempty"`
	Capabilities  uint64               `json:"capabilities,omitempty"`
	Flags         uint64               `json:"flags,omitempty"`
}
