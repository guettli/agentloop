// Package webui is the small read-only HTTP backend that agentloop exposes to a
// phone over WebRTC (see internal/webrtc). It reports runtime state by walking
// the loop-data directory: which repos have issue work, the per-issue metadata
// key/values, and the agent run directories.
//
// It is intentionally read-only and dependency-free: the WebRTC bridge replays
// requests against this handler in-process (httptest), so exposing it adds no
// listening socket and no write path to the running loop.
package webui

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Handler returns the read-only status API rooted at dataDir (the agentloop
// --loop-data directory). Routes:
//
//	GET /healthz       -> "ok"
//	GET /api/status    -> {"dataDir":..., "repos":[{name, issues:[...]}]}
func Handler(dataDir string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := scan(dataDir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, st)
	})
	return mux
}

// Status is the /api/status payload.
type Status struct {
	DataDir string `json:"dataDir"`
	Repos   []Repo `json:"repos"`
}

// Repo is one repository under dataDir.
type Repo struct {
	Name   string  `json:"name"`
	Issues []Issue `json:"issues"`
}

// Issue is one issue's local runtime state.
type Issue struct {
	Number   string            `json:"number"`
	HasClone bool              `json:"hasClone"`
	Meta     map[string]string `json:"meta,omitempty"`
	Runs     []string          `json:"runs,omitempty"`
}

func scan(dataDir string) (Status, error) {
	st := Status{DataDir: dataDir, Repos: []Repo{}}
	repos, err := os.ReadDir(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return Status{}, err
	}
	for _, re := range repos {
		if !re.IsDir() {
			continue
		}
		repo := Repo{Name: re.Name(), Issues: []Issue{}}
		issuesDir := filepath.Join(dataDir, re.Name(), "issues")
		issues, err := scanIssues(issuesDir)
		if err != nil {
			return Status{}, err
		}
		repo.Issues = issues
		st.Repos = append(st.Repos, repo)
	}
	return st, nil
}

// scanIssues collects issue state from an issues directory. Each issue NNNN has
// an optional clone dir "NNNN" and an optional metadata dir "NNNN.meta".
func scanIssues(issuesDir string) ([]Issue, error) {
	entries, err := os.ReadDir(issuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return []Issue{}, nil
	}
	if err != nil {
		return nil, err
	}
	byNum := map[string]*Issue{}
	get := func(num string) *Issue {
		iss := byNum[num]
		if iss == nil {
			iss = &Issue{Number: num, Meta: map[string]string{}}
			byNum[num] = iss
		}
		return iss
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".meta") {
			num := strings.TrimSuffix(name, ".meta")
			meta, runs, err := scanMeta(filepath.Join(issuesDir, name))
			if err != nil {
				return nil, err
			}
			iss := get(num)
			iss.Meta = meta
			iss.Runs = runs
			continue
		}
		get(name).HasClone = true
	}

	nums := make([]string, 0, len(byNum))
	for num := range byNum {
		nums = append(nums, num)
	}
	sort.Strings(nums)
	out := make([]Issue, 0, len(nums))
	for _, num := range nums {
		out = append(out, *byNum[num])
	}
	return out, nil
}

// scanMeta reads the top-level key files and run-* directories of a .meta dir.
func scanMeta(metaDir string) (map[string]string, []string, error) {
	entries, err := os.ReadDir(metaDir)
	if err != nil {
		return nil, nil, err
	}
	meta := map[string]string{}
	var runs []string
	for _, e := range entries {
		if e.IsDir() {
			if strings.HasPrefix(e.Name(), "run-") {
				runs = append(runs, e.Name())
			}
			continue
		}
		b, err := os.ReadFile(filepath.Join(metaDir, e.Name()))
		if err != nil {
			return nil, nil, err
		}
		meta[e.Name()] = strings.TrimRight(string(b), "\n")
	}
	sort.Strings(runs)
	return meta, runs, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
