package k8s

import "testing"

// TestRunstoreEnvModelProxy: a worker learns the model proxy URL only when
// the daemon runs every worker through it (#1585).
func TestRunstoreEnvModelProxy(t *testing.T) {
	has := func(env []any) (string, bool) {
		for _, e := range env {
			m := e.(map[string]any)
			if m["name"] == ModelProxyURLEnv {
				return m["value"].(string), true
			}
		}
		return "", false
	}
	if v, ok := has(runstoreEnv(&GRPCWorkerConfig{Endpoint: "rs:8090"})); ok {
		t.Fatalf("proxy off, but %s=%q", ModelProxyURLEnv, v)
	}
	v, ok := has(runstoreEnv(&GRPCWorkerConfig{Endpoint: "rs:8090", ModelProxyURL: "http://rs:8091"}))
	if !ok || v != "http://rs:8091" {
		t.Fatalf("%s = %q, %v", ModelProxyURLEnv, v, ok)
	}
}
