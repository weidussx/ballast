// Command ballast runs the Ballast webhook and controller.
//
// Every replica serves the Pod webhook and keeps the webhook certificate;
// only the Lease leader runs the reconcilers. See docs/design.md.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"ballast.io/ballast/internal/certs"
	"ballast.io/ballast/internal/controller"
	"ballast.io/ballast/internal/leader"
	"ballast.io/ballast/internal/policy"
	"ballast.io/ballast/internal/version"
	ballastwebhook "ballast.io/ballast/internal/webhook"
)

type options struct {
	metricsAddr, probeAddr                        string
	metricsSecure                                 bool
	webhookPort                                   int
	maxConcurrentReconciles                       int
	leaderElect                                   bool
	leaderElectionID, leaderElectionNamespace     string
	webhookConfigName, webhookService, certSecret string
	gateTimeout, gateWarnAfter                    time.Duration
	existingAffinityProvisioner                   string
	onDemandDeletionCost                          int
}

func main() {
	var o options
	flag.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "Address for Prometheus /metrics.")
	flag.BoolVar(&o.metricsSecure, "metrics-secure", true,
		"Serve /metrics over HTTPS (in-memory self-signed certificate) and require a bearer token allowed to get the /metrics non-resource URL. false serves plain HTTP with no auth (local runs only).")
	flag.IntVar(&o.maxConcurrentReconciles, "max-concurrent-reconciles", 4, "Workers for each of the Deployment and gate controllers.")
	flag.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "Address for /healthz and /readyz.")
	flag.IntVar(&o.webhookPort, "webhook-port", 9443, "HTTPS port of the Pod webhook.")
	flag.BoolVar(&o.leaderElect, "leader-elect", true, "Use a Lease so only one replica reconciles.")
	flag.StringVar(&o.leaderElectionID, "leader-election-id", "ballast-leader", "Name of the leader-election Lease.")
	flag.StringVar(&o.leaderElectionNamespace, "leader-election-namespace", "", "Namespace of the Lease (default: $POD_NAMESPACE).")
	flag.StringVar(&o.webhookConfigName, "webhook-config-name", "ballast", "MutatingWebhookConfiguration whose caBundle Ballast maintains.")
	flag.StringVar(&o.webhookService, "webhook-service-name", "ballast-webhook", "Service in front of the webhook (certificate DNS names).")
	flag.StringVar(&o.certSecret, "cert-secret-name", "ballast-webhook-cert", "Secret holding the self-signed CA and serving certificate.")
	flag.DurationVar(&o.gateTimeout, "gate-timeout", 120*time.Second, "Release a Pod with no capacity constraint after it has been gated this long.")
	flag.DurationVar(&o.gateWarnAfter, "gate-warn-after", 60*time.Second, "Emit a GateSlow Warning Event after a Pod has been gated this long.")
	flag.StringVar(&o.existingAffinityProvisioner, "existing-affinity-provisioner", string(policy.ProvisionerEKS),
		"Capacity label to use when a Pod already has required node affinity: eks or karpenter.")
	flag.IntVar(&o.onDemandDeletionCost, "on-demand-deletion-cost", 100, "controller.kubernetes.io/pod-deletion-cost written on On-Demand Pods (0 disables).")
	zapOpts := zap.Options{}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	if err := run(ctrl.SetupSignalHandler(), o); err != nil {
		ctrl.Log.Error(err, "ballast stopped")
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) error {
	log := ctrl.Log.WithName("setup")
	log.Info("starting ballast", "version", version.Version, "commit", version.Commit)

	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		return errors.New("POD_NAMESPACE must be set (downward API)")
	}
	if o.leaderElectionNamespace == "" {
		o.leaderElectionNamespace = namespace
	}
	fallback, err := policy.ParseProvisioner(o.existingAffinityProvisioner)
	if err != nil {
		return fmt.Errorf("--existing-affinity-provisioner: %w", err)
	}
	if err := o.validate(); err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}

	// Only Pods Ballast labelled are cached, so memory scales with managed
	// Pods, not with the cluster; Deployments and ReplicaSets are trimmed.
	cacheOpts, err := controller.CacheOptions()
	if err != nil {
		return err
	}

	certManager := &certs.Manager{
		Namespace:         namespace,
		SecretName:        o.certSecret,
		ServiceName:       o.webhookService,
		WebhookConfigName: o.webhookConfigName,
		Interval:          30 * time.Second,
	}

	cfg := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsOptions(o),
		HealthProbeBindAddress:        o.probeAddr,
		LeaderElection:                o.leaderElect,
		LeaderElectionID:              o.leaderElectionID,
		LeaderElectionNamespace:       o.leaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    o.webhookPort,
			TLSOpts: webhookTLSOpts(certManager.GetCertificate),
		}),
		Cache: cacheOpts,
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	certManager.Reader = mgr.GetAPIReader()
	certManager.Writer = mgr.GetClient()
	if err := mgr.Add(certManager); err != nil {
		return err
	}

	var lease ballastwebhook.LeaderChecker = alwaysFresh{}
	if o.leaderElect {
		lease = &leader.Checker{Reader: mgr.GetAPIReader(), Namespace: o.leaderElectionNamespace, Name: o.leaderElectionID, CacheFor: 2 * time.Second}
	}
	mgr.GetWebhookServer().Register(ballastwebhook.Path, &webhook.Admission{Handler: &ballastwebhook.PodGater{
		Decoder: admission.NewDecoder(scheme),
		Leader:  lease,
	}})

	if err := addControllers(ctx, mgr, o, fallback); err != nil {
		return err
	}

	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("webhook", webhookReady(certManager, mgr.GetWebhookServer().StartedChecker(), lease)); err != nil {
		return err
	}

	log.Info("manager ready", "namespace", namespace, "existingAffinityProvisioner", fallback)
	return mgr.Start(ctx)
}

// addControllers registers the field indexes and the Deployment and gate
// reconcilers, which run on the leader only.
func addControllers(ctx context.Context, mgr ctrl.Manager, o options, fallback policy.Provisioner) error {
	if err := controller.SetupIndexes(ctx, mgr); err != nil {
		return fmt.Errorf("field indexes: %w", err)
	}
	recorder := mgr.GetEventRecorder("ballast")
	releaser := &controller.Releaser{Client: mgr.GetClient(), Recorder: recorder, Fallback: fallback, DeletionCost: int32(o.onDemandDeletionCost)}
	if err := (&controller.DeploymentReconciler{Client: mgr.GetClient(), Recorder: recorder, Releaser: releaser,
		DeficitGrace: 30 * time.Second, EventEvery: 10 * time.Minute,
		MaxConcurrentReconciles: o.maxConcurrentReconciles}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("deployment controller: %w", err)
	}
	if err := (&controller.GateReconciler{Client: mgr.GetClient(), Recorder: recorder, Releaser: releaser,
		WarnAfter: o.gateWarnAfter, Timeout: o.gateTimeout,
		MaxConcurrentReconciles: o.maxConcurrentReconciles}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("gate controller: %w", err)
	}
	return nil
}

// webhookReady is the readiness check: the serving certificate is loaded,
// the webhook server is up, and some replica holds a fresh leader Lease.
func webhookReady(certManager *certs.Manager, webhookStarted healthz.Checker, lease ballastwebhook.LeaderChecker) healthz.Checker {
	return func(req *http.Request) error {
		if !certManager.Loaded() {
			return errors.New("serving certificate not loaded")
		}
		if err := webhookStarted(req); err != nil {
			return err
		}
		fresh, err := lease.Fresh(req.Context())
		if err != nil {
			return err
		}
		if !fresh {
			return errors.New("no fresh leader Lease: no replica would release gated Pods, so this replica stays unready and the webhook fails open")
		}
		return nil
	}
}

func (o options) validate() error {
	if o.gateWarnAfter <= 0 || o.gateTimeout <= o.gateWarnAfter {
		return fmt.Errorf("need 0 < --gate-warn-after (%s) < --gate-timeout (%s)", o.gateWarnAfter, o.gateTimeout)
	}
	if o.maxConcurrentReconciles < 1 {
		return fmt.Errorf("--max-concurrent-reconciles must be at least 1, got %d", o.maxConcurrentReconciles)
	}
	// Ballast writes exactly these two objects in its namespace (an admission
	// policy may pin it to them), so their names must be valid.
	for flagName, v := range map[string]string{"--cert-secret-name": o.certSecret, "--leader-election-id": o.leaderElectionID} {
		if errs := validation.IsDNS1123Subdomain(v); len(errs) > 0 {
			return fmt.Errorf("%s=%q: %s", flagName, v, errs[0])
		}
	}
	return nil
}

// metricsOptions serves /metrics over HTTPS behind TokenReview and
// SubjectAccessReview unless --metrics-secure=false. With no certificate
// files controller-runtime generates a self-signed certificate in memory, so
// nothing is written to the read-only root filesystem.
func metricsOptions(o options) metricsserver.Options {
	opts := metricsserver.Options{BindAddress: o.metricsAddr}
	if o.metricsSecure {
		opts.SecureServing = true
		opts.FilterProvider = filters.WithAuthenticationAndAuthorization
		opts.TLSOpts = []func(*tls.Config){disableHTTP2, func(c *tls.Config) { c.MinVersion = tls.VersionTLS12 }}
	}
	return opts
}

// webhookTLSOpts serves the certificate certs.Manager keeps, over HTTP/1.1.
func webhookTLSOpts(get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) []func(*tls.Config) {
	return []func(*tls.Config){disableHTTP2, func(c *tls.Config) {
		c.MinVersion = tls.VersionTLS12
		c.GetCertificate = get
	}}
}

// disableHTTP2 limits a TLS server to HTTP/1.1 (HTTP/2 rapid reset,
// CVE-2023-44487 and CVE-2023-39325); neither the API server nor Prometheus
// needs HTTP/2 here.
func disableHTTP2(c *tls.Config) {
	c.NextProtos = []string{"http/1.1"}
}

type alwaysFresh struct{}

func (alwaysFresh) Fresh(context.Context) (bool, error) { return true, nil }
