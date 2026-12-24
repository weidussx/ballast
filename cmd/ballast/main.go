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
	"math"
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

	"github.com/weidussx/ballast/internal/certs"
	"github.com/weidussx/ballast/internal/controller"
	"github.com/weidussx/ballast/internal/leader"
	"github.com/weidussx/ballast/internal/policy"
	"github.com/weidussx/ballast/internal/version"
	ballastwebhook "github.com/weidussx/ballast/internal/webhook"
)

type options struct {
	metricsAddr, probeAddr                        string
	metricsSecure                                 bool
	webhookPort                                   int
	maxConcurrentReconciles                       int
	kubeAPIQPS                                    float64
	kubeAPIBurst                                  int
	leaderElect                                   bool
	leaderElectionID, leaderElectionNamespace     string
	webhookConfigName, webhookService, certSecret string
	certDir                                       string
	gateTimeout, gateWarnAfter                    time.Duration
	existingAffinityProvisioner                   string
	onDemandDeletionCost                          int64
}

func main() {
	var o options
	flag.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "Address for Prometheus /metrics.")
	flag.BoolVar(&o.metricsSecure, "metrics-secure", true,
		"Serve /metrics over HTTPS (in-memory self-signed certificate) and require a bearer token allowed to get the /metrics non-resource URL. false serves plain HTTP with no auth (local runs only).")
	flag.IntVar(&o.maxConcurrentReconciles, "max-concurrent-reconciles", 4, "Workers for each of the Deployment and gate controllers.")
	flag.Float64Var(&o.kubeAPIQPS, "kube-api-qps", 50, "Maximum QPS to the Kubernetes API server.")
	flag.IntVar(&o.kubeAPIBurst, "kube-api-burst", 100, "Maximum burst for throttle to the Kubernetes API server.")
	flag.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "Address for /healthz and /readyz.")
	flag.IntVar(&o.webhookPort, "webhook-port", 9443, "HTTPS port of the Pod webhook.")
	flag.BoolVar(&o.leaderElect, "leader-elect", true, "Use a Lease so only one replica reconciles.")
	flag.StringVar(&o.leaderElectionID, "leader-election-id", "ballast-leader", "Name of the leader-election Lease.")
	flag.StringVar(&o.leaderElectionNamespace, "leader-election-namespace", "", "Namespace of the Lease (default: $POD_NAMESPACE).")
	flag.StringVar(&o.webhookConfigName, "webhook-config-name", "ballast", "MutatingWebhookConfiguration whose caBundle Ballast maintains.")
	flag.StringVar(&o.webhookService, "webhook-service-name", "ballast-webhook", "Service in front of the webhook (certificate DNS names).")
	flag.StringVar(&o.certSecret, "cert-secret-name", "ballast-webhook-cert", "Secret holding the self-signed CA and serving certificate.")
	flag.StringVar(&o.certDir, "cert-dir", "", "Directory containing tls.crt and tls.key for the webhook (disables self-signed certificate management and caBundle patching).")
	flag.DurationVar(&o.gateTimeout, "gate-timeout", 120*time.Second, "Release a Pod with no capacity constraint after it has been gated this long.")
	flag.DurationVar(&o.gateWarnAfter, "gate-warn-after", 60*time.Second, "Emit a GateSlow Warning Event after a Pod has been gated this long.")
	flag.StringVar(&o.existingAffinityProvisioner, "existing-affinity-provisioner", string(policy.ProvisionerEKS),
		"Capacity label to use when a Pod already has required node affinity: eks or karpenter.")
	flag.Int64Var(&o.onDemandDeletionCost, "on-demand-deletion-cost", 100, "controller.kubernetes.io/pod-deletion-cost written on On-Demand Pods (0 disables).")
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

	var certManager *certs.Manager
	var getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	if o.certDir == "" {
		certManager = &certs.Manager{
			Namespace:         namespace,
			SecretName:        o.certSecret,
			ServiceName:       o.webhookService,
			WebhookConfigName: o.webhookConfigName,
			Interval:          30 * time.Second,
		}
		getCert = certManager.GetCertificate
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	cfg.QPS = float32(o.kubeAPIQPS)
	cfg.Burst = o.kubeAPIBurst
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsOptions(o),
		HealthProbeBindAddress:        o.probeAddr,
		LeaderElection:                o.leaderElect,
		LeaderElectionID:              o.leaderElectionID,
		LeaderElectionNamespace:       o.leaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
		WebhookServer:                 webhook.NewServer(webhookServerOptions(o, getCert)),
		Cache:                         cacheOpts,
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if certManager != nil {
		certManager.Reader = mgr.GetAPIReader()
		certManager.Writer = mgr.GetClient()
		if err := mgr.Add(certManager); err != nil {
			return err
		}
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

// webhookReady is the readiness check: the serving certificate is loaded (when
// self-managed), the webhook server is up, and some replica holds a fresh leader Lease.
func webhookReady(certManager *certs.Manager, webhookStarted healthz.Checker, lease ballastwebhook.LeaderChecker) healthz.Checker {
	return func(req *http.Request) error {
		if certManager != nil && !certManager.Loaded() {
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
	if o.kubeAPIQPS <= 0 || math.IsNaN(o.kubeAPIQPS) || math.IsInf(o.kubeAPIQPS, 0) || o.kubeAPIQPS > math.MaxFloat32 {
		return fmt.Errorf("--kube-api-qps must be positive and finite, got %v", o.kubeAPIQPS)
	}
	if o.kubeAPIBurst <= 0 {
		return fmt.Errorf("--kube-api-burst must be at least 1, got %d", o.kubeAPIBurst)
	}
	if o.onDemandDeletionCost < math.MinInt32 || o.onDemandDeletionCost > math.MaxInt32 {
		return fmt.Errorf("--on-demand-deletion-cost must fit in int32, got %d", o.onDemandDeletionCost)
	}
	// Ballast writes these objects in its namespace (an admission policy may
	// pin it to them), so their names must be valid. The certificate and
	// webhook flags are only used when managing certificates itself (--cert-dir empty).
	subdomains := map[string]string{"--leader-election-id": o.leaderElectionID}
	if o.certDir == "" {
		subdomains["--cert-secret-name"] = o.certSecret
		subdomains["--webhook-config-name"] = o.webhookConfigName
	}
	for flagName, v := range subdomains {
		if errs := validation.IsDNS1123Subdomain(v); len(errs) > 0 {
			return fmt.Errorf("%s=%q: %s", flagName, v, errs[0])
		}
	}
	if o.certDir == "" {
		if errs := validation.IsDNS1035Label(o.webhookService); len(errs) > 0 {
			return fmt.Errorf("--webhook-service-name=%q: %s", o.webhookService, errs[0])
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
		opts.TLSOpts = []func(*tls.Config){disableHTTP2, minTLS12}
	}
	return opts
}

func webhookServerOptions(o options, get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) webhook.Options {
	opts := webhook.Options{
		Port:    o.webhookPort,
		TLSOpts: webhookTLSOpts(get),
	}
	if o.certDir != "" {
		opts.CertDir = o.certDir
	}
	return opts
}

// webhookTLSOpts limits the webhook server to TLS 1.2+ and HTTP/1.1. When get
// is non-nil (self-managed mode), it wires GetCertificate to certs.Manager;
// when nil (--cert-dir mode), controller-runtime's CertDir watcher supplies it.
func webhookTLSOpts(get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) []func(*tls.Config) {
	opts := []func(*tls.Config){disableHTTP2, minTLS12}
	if get != nil {
		opts = append(opts, func(c *tls.Config) { c.GetCertificate = get })
	}
	return opts
}

func minTLS12(c *tls.Config) {
	c.MinVersion = tls.VersionTLS12
}

// disableHTTP2 limits a TLS server to HTTP/1.1 (HTTP/2 rapid reset,
// CVE-2023-44487 and CVE-2023-39325); neither the API server nor Prometheus
// needs HTTP/2 here.
func disableHTTP2(c *tls.Config) {
	c.NextProtos = []string{"http/1.1"}
}

type alwaysFresh struct{}

func (alwaysFresh) Fresh(context.Context) (bool, error) { return true, nil }
