package k8s

import (
	"fmt"
	"net/http"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// NewClientFromKubeconfig builds a Client from a kubeconfig file using the
// upstream client-go loader. It is the out-of-cluster counterpart to
// NewInClusterClient and exists for the operator CLI (e.g. `agentloop
// cluster-status`, which loads an arbitrary user-supplied kubeconfig).
//
// Both arguments may be empty:
//
//   - kubeconfigPath = "" applies the default loading rules: the
//     --kubeconfig flag override (when set via env / loader merge), the
//     KUBECONFIG env var (colon-separated merge chain), and finally
//     ~/.kube/config. This matches what kubectl does without flags.
//   - context = "" keeps whatever current-context the kubeconfig specifies.
//
// Auth is delegated to the rest.Config-derived transport. That means
// exec-plugin / OIDC kubeconfigs (EKS/GKE/AKS) work transparently: the
// transport invokes the credential plugin and refreshes tokens as needed.
// The returned Client has Token == "", so the request path in do() does
// not add its own Authorization header on top of the transport's.
func NewClientFromKubeconfig(kubeconfigPath, contextName string) (*Client, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		loadingRules.ExplicitPath = kubeconfigPath
	}
	overrides := &clientcmd.ConfigOverrides{}
	if contextName != "" {
		overrides.CurrentContext = contextName
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("k8s: load kubeconfig: %w", err)
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("k8s: build kubeconfig transport: %w", err)
	}
	ns, _, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).Namespace()
	if err != nil {
		// A kubeconfig with no namespace set is normal; only surface a real
		// load error here.
		return nil, fmt.Errorf("k8s: resolve kubeconfig namespace: %w", err)
	}
	return &Client{
		BaseURL:   cfg.Host,
		Namespace: ns,
		HTTPClient: &http.Client{
			Timeout:   httpTimeout,
			Transport: transport,
		},
	}, nil
}
