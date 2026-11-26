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
