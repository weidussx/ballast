// Package envtestutil starts a real kube-apiserver and etcd for tests.
//
// Tests that need an API server call Start. When the envtest binaries are not
// available (KUBEBUILDER_ASSETS unset) the test is skipped, unless
// BALLAST_REQUIRE_ENVTEST=1 is set, in which case it fails so automation can
// ensure envtest coverage never silently disappears.
package envtestutil

import (
	"os"
	"testing"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Start launches an envtest control plane and registers its shutdown with
// t.Cleanup. Pass the webhook options to have envtest serve and register a
// webhook as well; pass nil for none.
func Start(t testing.TB, webhooks *envtest.WebhookInstallOptions) (*envtest.Environment, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("BALLAST_REQUIRE_ENVTEST") == "1" {
			t.Fatal("KUBEBUILDER_ASSETS is not set but BALLAST_REQUIRE_ENVTEST=1; run `make envtest-assets` first")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set; skipping envtest (run `make test` to include it)")
	}
	env := &envtest.Environment{}
	if webhooks != nil {
		env.WebhookInstallOptions = *webhooks
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Logf("stop envtest: %v", err)
		}
	})
	return env, cfg
}
