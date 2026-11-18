package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSSHAliasPrefix(t *testing.T) {
	s, _ := newTestServer(t)
	for _, tc := range []struct {
		override string
		origins  []string
		want     string
		wantErr  bool
	}{
		{"", []string{"https://Agentloop.Example.com"}, "agentloop.example.com", false},
		{"", []string{"http://localhost:8080", "https://al.example.com:443"}, "al.example.com", false},
		{"", []string{"http://localhost:8080"}, "localhost-8080", false},
		{"", []string{"http://127.0.0.1:80"}, "127.0.0.1", false},
		{"", []string{"https://xn--bcher-kva.example"}, "", true},
		{"", nil, "", true},
		{"acme", []string{"https://al.example.com"}, "acme", false},
		{"Acme", nil, "", true},
		{"ac--me", nil, "", true},
		{"-acme", nil, "", true},
		{"ac me", nil, "", true},
	} {
		s.cfg.SSHAliasPrefix, s.cfg.Origins = tc.override, tc.origins
		got, err := s.sshAliasPrefix()
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%q %v: %q, %v", tc.override, tc.origins, got, err)
		}
	}
}

func TestServerInfo(t *testing.T) {
	s, _ := newTestServer(t)
	s.cfg.Origins = []string{"https://al.example.com"}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/server-info", nil))
	var info serverInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || rec.Code != http.StatusOK ||
		info.SSHAliasPrefix != "al.example.com" || strings.Contains(rec.Body.String(), "version") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.cfg.SSHAliasPrefix = "bad--prefix"
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/server-info", nil))
	info = serverInfo{}
	_ = json.Unmarshal(rec.Body.Bytes(), &info)
	if info.SSHAliasPrefix != "" || info.SSHAliasError == "" {
		t.Errorf("bad override: %s", rec.Body)
	}
}
