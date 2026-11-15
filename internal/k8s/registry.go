package k8s

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// registryClient is the bit of the OCI distribution API the daemon needs for
// prebuilt devcontainer images: resolve a tag to a digest, and put a tag on a
// manifest envbuilder pushed by digest. It authenticates with HTTP basic auth
// from a dockerconfigjson and, for registries that want it (ghcr.io), the
// bearer-token exchange the WWW-Authenticate challenge describes.
type registryClient struct {
	HTTP *http.Client
	// auths maps a registry host (with port) to "user:password".
	auths map[string]string
}

// manifestMediaTypes are the manifest kinds envbuilder (kaniko) pushes.
var manifestMediaTypes = []string{
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}

// newRegistryClient decodes a .dockerconfigjson payload.
func newRegistryClient(dockerConfigJSON []byte) (*registryClient, error) {
	var cfg struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(dockerConfigJSON, &cfg); err != nil {
		return nil, fmt.Errorf("decode dockerconfigjson: %w", err)
	}
	auths := map[string]string{}
	for host, a := range cfg.Auths {
		cred := a.Username + ":" + a.Password
		if a.Auth != "" {
			raw, err := base64.StdEncoding.DecodeString(a.Auth)
			if err != nil {
				return nil, fmt.Errorf("decode dockerconfigjson auth for %s: %w", host, err)
			}
			cred = string(raw)
		}
		host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
		auths[strings.TrimSuffix(host, "/")] = cred
	}
	return &registryClient{HTTP: &http.Client{Timeout: 30 * time.Second}, auths: auths}, nil
}

// splitRepo splits "host[:port]/path" into host and repository path.
func splitRepo(repo string) (host, path string, err error) {
	host, path, ok := strings.Cut(repo, "/")
	if !ok || host == "" || path == "" || !strings.ContainsAny(host, ".:") {
		return "", "", fmt.Errorf("registry repo %q is not host/path", repo)
	}
	return host, path, nil
}

// Digest returns the digest the reference (tag or digest) points at, and
// false when the registry has no such manifest.
func (r *registryClient) Digest(ctx context.Context, repo, ref string) (string, bool, error) {
	resp, err := r.manifestRequest(ctx, http.MethodHead, repo, ref, nil, "")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", false, nil
	case resp.StatusCode/100 != 2:
		return "", false, fmt.Errorf("HEAD %s:%s: HTTP %d", repo, ref, resp.StatusCode)
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	if !strings.HasPrefix(digest, "sha256:") {
		return "", false, fmt.Errorf("HEAD %s:%s: no Docker-Content-Digest in the response", repo, ref)
	}
	return digest, true, nil
}

// Tag points tag at the manifest digest in repo, by putting that manifest's
// exact bytes under the tag.
func (r *registryClient) Tag(ctx context.Context, repo, digest, tag string) error {
	resp, err := r.manifestRequest(ctx, http.MethodGet, repo, digest, nil, "")
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("GET %s@%s: %w", repo, digest, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s@%s: HTTP %d", repo, digest, resp.StatusCode)
	}
	mediaType := resp.Header.Get("Content-Type")
	put, err := r.manifestRequest(ctx, http.MethodPut, repo, tag, body, mediaType)
	if err != nil {
		return err
	}
	defer func() { _ = put.Body.Close() }()
	if put.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(put.Body, 512))
		return fmt.Errorf("PUT %s:%s: HTTP %d: %s", repo, tag, put.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// manifestRequest sends one manifest request with basic auth and, on a
// bearer challenge, repeats it with a token for the repository.
func (r *registryClient) manifestRequest(ctx context.Context, method, repo, ref string, body []byte, contentType string) (*http.Response, error) {
	host, path, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	target := "https://" + host + "/v2/" + path + "/manifests/" + ref
	send := func(authorization string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", strings.Join(manifestMediaTypes, ", "))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := r.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, target, err)
		}
		return resp, nil
	}
	cred := r.auths[host]
	var basic string
	if cred != "" {
		basic = "Basic " + base64.StdEncoding.EncodeToString([]byte(cred))
	}
	resp, err := send(basic)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	_ = resp.Body.Close()
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return nil, fmt.Errorf("%s %s: HTTP 401 (credentials for %s rejected)", method, target, host)
	}
	token, err := r.bearerToken(ctx, challenge, basic, host, path, method)
	if err != nil {
		return nil, err
	}
	return send("Bearer " + token)
}

// bearerToken runs the token exchange of a "Bearer realm=…,service=…"
// challenge for pull (and, when writing, push) on the repository.
//
// The registry's credentials go to the token realm only when it is on the
// registry's own host (ghcr.io's is): a registry must not be able to send them
// elsewhere.
func (r *registryClient) bearerToken(ctx context.Context, challenge, basic, host, repoPath, method string) (string, error) {
	params := map[string]string{}
	for _, part := range strings.Split(challenge[len("bearer "):], ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			params[strings.ToLower(k)] = strings.Trim(v, `"`)
		}
	}
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("registry bearer challenge without realm: %q", challenge)
	}
	scope := "repository:" + repoPath + ":pull"
	if method == http.MethodPut {
		scope += ",push"
	}
	q := url.Values{"scope": {scope}}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	realmURL, err := url.Parse(realm)
	if err != nil || realmURL.Scheme != "https" {
		return "", fmt.Errorf("registry bearer realm %q is not an https URL", realm)
	}
	existing := realmURL.Query()
	for k, v := range q {
		existing[k] = v
	}
	realmURL.RawQuery = existing.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realmURL.String(), nil)
	if err != nil {
		return "", err
	}
	if basic != "" && realmURL.Host == host {
		req.Header.Set("Authorization", basic)
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("registry token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("registry token from %s: HTTP %d", realm, resp.StatusCode)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return "", fmt.Errorf("registry token from %s: %w", realm, err)
	}
	if tok.Token != "" {
		return tok.Token, nil
	}
	if tok.AccessToken != "" {
		return tok.AccessToken, nil
	}
	return "", fmt.Errorf("registry token from %s: empty", realm)
}
