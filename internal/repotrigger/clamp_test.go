package repotrigger

import (
	"strings"
	"testing"
)

func cleanPod() map[string]any {
	return map[string]any{
		"restartPolicy": "Never",
		"containers": []any{
			map[string]any{
				"name":    "run",
				"image":   "reg.example.com/dns-sync:1",
				"command": []any{"/sync"},
				"env":     []any{map[string]any{"name": "ZONE", "value": "example.com"}},
			},
		},
	}
}

func TestClampAcceptsCleanPodAndForcesIdentity(t *testing.T) {
	out, err := Clamp(cleanPod(), Policy{ServiceAccount: "restricted-sa"})
	if err != nil {
		t.Fatalf("clamp rejected clean pod: %v", err)
	}
	if out["serviceAccountName"] != "restricted-sa" {
		t.Errorf("serviceAccountName = %v", out["serviceAccountName"])
	}
	if out["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken = %v", out["automountServiceAccountToken"])
	}
}

func TestClampDefaultServiceAccount(t *testing.T) {
	out, err := Clamp(cleanPod(), Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if out["serviceAccountName"] != DefaultServiceAccount {
		t.Errorf("SA = %v want %s", out["serviceAccountName"], DefaultServiceAccount)
	}
}

func TestClampDoesNotMutateInput(t *testing.T) {
	in := cleanPod()
	if _, err := Clamp(in, Policy{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := in["serviceAccountName"]; ok {
		t.Error("Clamp mutated the caller's pod spec")
	}
}

func TestClampRejectsSecretPaths(t *testing.T) {
	cases := map[string]func(p map[string]any){
		"envFrom secretRef": func(p map[string]any) {
			c := p["containers"].([]any)[0].(map[string]any)
			c["envFrom"] = []any{map[string]any{"secretRef": map[string]any{"name": "agentloop-worker-secrets"}}}
		},
		"env secretKeyRef": func(p map[string]any) {
			c := p["containers"].([]any)[0].(map[string]any)
			c["env"] = []any{map[string]any{"name": "T", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "k"}}}}
		},
		"volumes": func(p map[string]any) {
			p["volumes"] = []any{map[string]any{"name": "v", "secret": map[string]any{"secretName": "s"}}}
		},
		"volumeMounts": func(p map[string]any) {
			c := p["containers"].([]any)[0].(map[string]any)
			c["volumeMounts"] = []any{map[string]any{"name": "v", "mountPath": "/x"}}
		},
		"serviceAccountName override": func(p map[string]any) {
			p["serviceAccountName"] = "agentloop"
		},
		"automount true": func(p map[string]any) {
			p["automountServiceAccountToken"] = true
		},
		"hostNetwork": func(p map[string]any) {
			p["hostNetwork"] = true
		},
		"privileged": func(p map[string]any) {
			c := p["containers"].([]any)[0].(map[string]any)
			c["securityContext"] = map[string]any{"privileged": true}
		},
		"imagePullSecrets": func(p map[string]any) {
			p["imagePullSecrets"] = []any{map[string]any{"name": "s"}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := cleanPod()
			mutate(p)
			if _, err := Clamp(p, Policy{ServiceAccount: "sa"}); err == nil {
				t.Fatalf("clamp accepted a pod with %s", name)
			}
		})
	}
}

func TestClampRegistryAllowlist(t *testing.T) {
	if _, err := Clamp(cleanPod(), Policy{AllowedRegistries: []string{"reg.example.com/"}}); err != nil {
		t.Fatalf("allowed image rejected: %v", err)
	}
	if _, err := Clamp(cleanPod(), Policy{AllowedRegistries: []string{"other.io/"}}); err == nil {
		t.Fatal("disallowed registry accepted")
	}
}

func TestClampReportsAllViolationsAtOnce(t *testing.T) {
	p := cleanPod()
	p["volumes"] = []any{map[string]any{"name": "v"}}
	p["hostNetwork"] = true
	_, err := Clamp(p, Policy{})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "volumes") || !strings.Contains(msg, "hostNetwork") {
		t.Errorf("error should name both violations: %s", msg)
	}
}
