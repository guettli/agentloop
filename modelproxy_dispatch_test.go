package main

import (
	"testing"

	"github.com/guettli/agentloop/internal/k8s"
)

func TestDispatchesToModelProxy(t *testing.T) {
	if dispatchesToModelProxy(nil) {
		t.Error("nil dispatcher reported as using the proxy")
	}
	if dispatchesToModelProxy(&k8s.JobDispatcher{GRPC: &k8s.GRPCWorkerConfig{}}) {
		t.Error("dispatcher without a proxy URL reported as using the proxy")
	}
	if !dispatchesToModelProxy(&k8s.JobDispatcher{GRPC: &k8s.GRPCWorkerConfig{ModelProxyURL: "http://p:8091"}}) {
		t.Error("dispatcher with a proxy URL not reported")
	}
}
