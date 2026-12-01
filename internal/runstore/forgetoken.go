package runstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/guettli/agentloop/internal/runstore/runstorepb"
)

// Worker env the leader sets on a PV-free worker (#1540, #1623).
const (
	// EndpointEnv is the leader's RunStore address.
	EndpointEnv = "RUNSTORE_ENDPOINT"
	// TokenFileEnv is the file with the Pod-bound RunStore token.
	TokenFileEnv = "RUNSTORE_TOKEN_FILE"
	// ForgeTokenFromLeaderEnv, set to "1", makes the worker take its forge
	// token from the leader's GetForgeToken instead of its own environment:
	// a short-lived token for exactly its repo (issue #1623).
	ForgeTokenFromLeaderEnv = "AGENTLOOP_FORGE_TOKEN_FROM_LEADER"
)

// ForgeTokenFromLeader reports whether this process must get its forge token
// from the leader (ForgeTokenFromLeaderEnv is "1").
func ForgeTokenFromLeader() bool {
	return os.Getenv(ForgeTokenFromLeaderEnv) == "1"
}

// forgeTokenTimeout bounds one token fetch. A git push waits on it, so a down
// leader should fail the push in seconds, not hang it.
const forgeTokenTimeout = 30 * time.Second

// FetchForgeToken asks the leader for this worker's forge token, using the
// RunStore endpoint and Pod-bound token from the environment. It is meant for
// short-lived processes (git's credential helper, the gh wrapper): a fresh
// call per use, so a token never outlives its hour.
func FetchForgeToken(ctx context.Context) (string, error) {
	endpoint, tokenFile := os.Getenv(EndpointEnv), os.Getenv(TokenFileEnv)
	if endpoint == "" || tokenFile == "" {
		return "", fmt.Errorf("runstore: %s and %s must be set to get a forge token from the leader", EndpointEnv, TokenFileEnv)
	}
	rs, err := New(Config{Endpoint: endpoint, TokenFile: tokenFile})
	if err != nil {
		return "", err
	}
	g, ok := rs.(*grpcClient)
	if !ok {
		return "", errors.New("runstore: the RunStore client cannot fetch forge tokens")
	}
	ctx, cancel := context.WithTimeout(ctx, forgeTokenTimeout)
	defer cancel()
	t, err := g.c.GetForgeToken(ctx, &runstorepb.GetForgeTokenRequest{})
	if err != nil {
		return "", fmt.Errorf("runstore: forge token from the leader: %w", err)
	}
	if t.GetToken() == "" {
		return "", errors.New("runstore: the leader returned an empty forge token")
	}
	return t.GetToken(), nil
}
