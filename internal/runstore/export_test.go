package runstore

// WithoutAuth makes Serve accept every RPC without a credential, so tests can
// exercise the leader-only RPCs over gRPC. Production code cannot reach it: a
// server needs WithPodAuthenticator.
func WithoutAuth() ServerOption {
	return func(s *Server) { s.noAuth = true }
}
