package main

import (
	"testing"

	"github.com/guettli/agentloop/internal/modelproxy"
)

func TestModelProxyFlagsValidate(t *testing.T) {
	cases := []struct {
		name   string
		f      modelProxyFlags
		key    string
		wantOK bool
	}{
		{"off", modelProxyFlags{}, "", true},
		{"complete", modelProxyFlags{addr: ":8091", upstream: "https://api.anthropic.com"}, "sk", true},
		{"addr only", modelProxyFlags{addr: ":8091"}, "sk", false},
		{"upstream only", modelProxyFlags{upstream: "https://api.anthropic.com"}, "sk", false},
		{"no key", modelProxyFlags{addr: ":8091", upstream: "https://api.anthropic.com"}, "", false},
		{"bad upstream", modelProxyFlags{addr: ":8091", upstream: "http://api.anthropic.com"}, "sk", false},
		{"all workers", modelProxyFlags{addr: ":8091", upstream: "https://api.anthropic.com", workerURL: "http://agentloop-runstore.agentloop.svc:8091"}, "sk", true},
		{"worker url without proxy", modelProxyFlags{workerURL: "http://x:8091"}, "sk", false},
		{"relative worker url", modelProxyFlags{addr: ":8091", upstream: "https://api.anthropic.com", workerURL: "agentloop-runstore:8091"}, "sk", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(modelproxy.APIKeyEnv, c.key)
			err := c.f.validate()
			if (err == nil) != c.wantOK {
				t.Fatalf("validate() = %v, want ok=%v", err, c.wantOK)
			}
		})
	}
}
