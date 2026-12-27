package model

import (
	"testing"

	"hanzo.ai/o11y/pkg/types/opamptypes"
)

func TestExtractLbFlagAndNativeEquality(t *testing.T) {
	one := "1"
	zero := "0"

	if ExtractLbFlag(nil) {
		t.Fatal("expected nil description to return false")
	}

	d1 := &AgentDescription{
		NonIdentifyingAttributes: []*KeyValue{
			{Key: lbExporterFlag, Value: &AnyValue{StringValue: &one}},
		},
	}
	d1Copy := &AgentDescription{
		NonIdentifyingAttributes: []*KeyValue{
			{Key: lbExporterFlag, Value: &AnyValue{StringValue: &one}},
		},
	}
	d0 := &AgentDescription{
		NonIdentifyingAttributes: []*KeyValue{
			{Key: lbExporterFlag, Value: &AnyValue{StringValue: &zero}},
		},
	}

	if !ExtractLbFlag(d1) {
		t.Fatal("expected capabilities.lbexporter=1 to return true")
	}
	if ExtractLbFlag(d0) {
		t.Fatal("expected capabilities.lbexporter=0 to return false")
	}

	a := &Agent{
		Status: &AgentToServer{
			AgentDescription: d1,
			RemoteConfigStatus: &RemoteConfigStatus{
				LastRemoteConfigHash: []byte("h1"),
				Status:               opamptypes.RemoteConfigStatusApplied,
			},
		},
	}

	if a.agentDescriptionChanged(&AgentToServer{AgentDescription: d1Copy}) {
		t.Fatal("identical agent descriptions must not trigger change")
	}
	if !a.agentDescriptionChanged(&AgentToServer{AgentDescription: d0}) {
		t.Fatal("changed agent description must trigger change")
	}
	if a.CanLB {
		t.Fatal("expected CanLB to update to false after d0")
	}
}
