package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	rtcagent "github.com/guettli/agentloop/internal/webrtc/agent"
	"github.com/guettli/agentloop/internal/webui"
)

// runWebRTCAgent implements "agentloop webrtc-agent": it connects outbound to
// the signaling broker, claims its ID with a token, and exposes the read-only
// webui status handler to a phone over a WebRTC DataChannel (issue #49). It runs
// until interrupted, reconnecting on signaling-socket drops.
func runWebRTCAgent(args []string) error {
	fs := flag.NewFlagSet("webrtc-agent", flag.ExitOnError)
	wsURL := fs.String("ws", "", "broker websocket endpoint, e.g. wss://s1.loop.sharedinbox.de/ws")
	id := fs.String("id", "", "agent id (equals the wildcard subdomain / room id)")
	dataDir := fs.String("loop-data", "loop-data", "runtime data directory exposed by the status API")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *wsURL == "" || *id == "" {
		return fmt.Errorf("webrtc-agent: -ws and -id are required")
	}
	// The token authenticates the claim; keep it out of argv/process listings.
	token := os.Getenv("AGENTLOOP_WEBRTC_TOKEN")
	if token == "" {
		return fmt.Errorf("webrtc-agent: set AGENTLOOP_WEBRTC_TOKEN to the claim token")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a := &rtcagent.Agent{
		WSURL:   *wsURL,
		ID:      *id,
		Token:   token,
		Handler: webui.Handler(*dataDir),
		Logf:    log.Printf,
	}
	return a.Run(ctx)
}
