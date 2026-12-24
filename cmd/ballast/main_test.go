package main

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/weidussx/ballast/internal/certs"
)

func validOptions() options {
	return options{
		gateWarnAfter: time.Minute, gateTimeout: 2 * time.Minute,
		maxConcurrentReconciles: 4,
		kubeAPIQPS:              50,
		kubeAPIBurst:            100,
		onDemandDeletionCost:    100,
		certSecret:              "ballast-webhook-cert",
		webhookConfigName:       "ballast",
		webhookService:          "ballast-webhook",
		leaderElectionID:        "ballast-leader",
	}
}

func TestValidate(t *testing.T) {
	if err := validOptions().validate(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	for name, mutate := range map[string]func(*options){
		"warn after timeout":      func(o *options) { o.gateWarnAfter = 3 * time.Minute },
		"zero warn":               func(o *options) { o.gateWarnAfter = 0 },
		"zero workers":            func(o *options) { o.maxConcurrentReconciles = 0 },
		"zero qps":                func(o *options) { o.kubeAPIQPS = 0 },
		"negative qps":            func(o *options) { o.kubeAPIQPS = -1 },
		"nan qps":                 func(o *options) { o.kubeAPIQPS = math.NaN() },
		"inf qps":                 func(o *options) { o.kubeAPIQPS = math.Inf(1) },
		"zero burst":              func(o *options) { o.kubeAPIBurst = 0 },
		"negative burst":          func(o *options) { o.kubeAPIBurst = -5 },
		"deletion cost too large": func(o *options) { o.onDemandDeletionCost = math.MaxInt32 + 1 },
		"deletion cost too small": func(o *options) { o.onDemandDeletionCost = math.MinInt32 - 1 },
		"empty secret":            func(o *options) { o.certSecret = "" },
		"bad secret name":         func(o *options) { o.certSecret = "Ballast_Cert" },
		"empty webhook config":    func(o *options) { o.webhookConfigName = "" },
		"bad webhook config":      func(o *options) { o.webhookConfigName = "Bad_Webhook" },
		"empty webhook service":   func(o *options) { o.webhookService = "" },
		"bad webhook service dot": func(o *options) { o.webhookService = "ballast.webhook" },
		"bad webhook service num": func(o *options) { o.webhookService = "1ballast" },
		"bad leader-election":     func(o *options) { o.leaderElectionID = "a/b" },
		"empty leader-elect ID":   func(o *options) { o.leaderElectionID = "" },
		"cert-dir bad leader":     func(o *options) { o.certDir = "/etc/ballast/tls"; o.leaderElectionID = "" },
	} {
		o := validOptions()
		mutate(&o)
		if err := o.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// Boundary int32 deletion costs are accepted.
	for _, cost := range []int64{math.MinInt32, 0, math.MaxInt32} {
		o := validOptions()
		o.onDemandDeletionCost = cost
		if err := o.validate(); err != nil {
			t.Errorf("onDemandDeletionCost=%d rejected: %v", cost, err)
		}
	}

	// With --cert-dir set, self-managed cert/webhook flags are unused and may be empty.
	ext := validOptions()
	ext.certDir = "/etc/ballast/tls"
	ext.certSecret = ""
	ext.webhookConfigName = ""
	ext.webhookService = ""
	if err := ext.validate(); err != nil {
		t.Errorf("--cert-dir with empty self-managed cert flags rejected: %v", err)
	}
}

func TestMetricsOptions(t *testing.T) {
	o := validOptions()
	o.metricsAddr = ":8080"
	o.metricsSecure = false
	plain := metricsOptions(o)
	if plain.SecureServing || plain.FilterProvider != nil || plain.BindAddress != ":8080" {
		t.Errorf("--metrics-secure=false: %+v", plain)
	}
	o.metricsSecure = true
	secure := metricsOptions(o)
	if !secure.SecureServing || secure.FilterProvider == nil || secure.BindAddress != ":8080" {
		t.Errorf("--metrics-secure: %+v", secure)
	}
	cfg := &tls.Config{NextProtos: []string{"h2"}}
	for _, f := range secure.TLSOpts {
		f(cfg)
	}
	if strings.Join(cfg.NextProtos, ",") != "http/1.1" || cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("TLS config: NextProtos=%v MinVersion=%x", cfg.NextProtos, cfg.MinVersion)
	}
}

// The secure metrics server comes up with an in-memory certificate (no
// files, so a read-only root filesystem is fine) and only speaks HTTP/1.1.
func TestSecureMetricsServerSpeaksHTTP1Only(t *testing.T) {
	o := validOptions()
	o.metricsAddr = "127.0.0.1:0"
	o.metricsSecure = true
	opts := metricsOptions(o)
	opts.FilterProvider = nil  // authn/authz needs an API server; covered by controller-runtime
	opts.CertDir = t.TempDir() // empty: forces the in-memory certificate
	srv, err := metricsserver.NewServer(opts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	var addr string
	type bindAddr interface{ GetBindAddr() string }
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if a := srv.(bindAddr).GetBindAddr(); a != "" && !strings.HasSuffix(a, ":0") {
			addr = a
			break
		}
	}
	if addr == "" {
		t.Fatal("metrics server never bound")
	}
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}) //nolint:gosec // self-signed test server
	if err != nil {
		t.Fatal(err)
	}
	if p := conn.ConnectionState().NegotiatedProtocol; p != "http/1.1" {
		t.Errorf("negotiated %q, want http/1.1", p)
	}
	_ = conn.Close()

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // self-signed test server
	resp, err := client.Get("https://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 1 {
		t.Errorf("GET /metrics: %s %s", resp.Proto, resp.Status)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start: %v", err)
	}
}

func TestWebhookTLSOpts(t *testing.T) {
	want := &tls.Certificate{}
	cfg := &tls.Config{NextProtos: []string{"h2"}} // controller-runtime's webhook default
	for _, f := range webhookTLSOpts(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return want, nil }) {
		f(cfg)
	}
	if strings.Join(cfg.NextProtos, ",") != "http/1.1" || cfg.MinVersion != tls.VersionTLS12 || cfg.GetCertificate == nil {
		t.Fatalf("webhook TLS config: NextProtos=%v MinVersion=%x", cfg.NextProtos, cfg.MinVersion)
	}
	if got, _ := cfg.GetCertificate(nil); got != want {
		t.Error("GetCertificate not wired to the certificate manager")
	}
}

func TestWebhookServerOptionsWithCertDir(t *testing.T) {
	o := validOptions()
	o.webhookPort = 9443
	o.certDir = "/etc/ballast/tls"
	opts := webhookServerOptions(o, nil)
	if opts.CertDir != "/etc/ballast/tls" || opts.Port != 9443 {
		t.Fatalf("webhookServerOptions = %+v", opts)
	}
	watcherCert := &tls.Certificate{}
	cfg := &tls.Config{
		NextProtos:     []string{"h2"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return watcherCert, nil },
	}
	for _, f := range opts.TLSOpts {
		f(cfg)
	}
	if strings.Join(cfg.NextProtos, ",") != "http/1.1" || cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS config: NextProtos=%v MinVersion=%x", cfg.NextProtos, cfg.MinVersion)
	}
	if got, _ := cfg.GetCertificate(nil); got != watcherCert {
		t.Error("TLSOpts overwrote CertDir watcher GetCertificate")
	}
}

type staticLeader struct {
	fresh bool
	err   error
}

func (l staticLeader) Fresh(context.Context) (bool, error) { return l.fresh, l.err }

func TestWebhookReady(t *testing.T) {
	okStarted := func(*http.Request) error { return nil }
	errStarted := func(*http.Request) error { return errors.New("not started") }
	req := (&http.Request{}).WithContext(context.Background())

	// External cert mode (certManager == nil): does not require certManager.Loaded().
	if err := webhookReady(nil, okStarted, staticLeader{fresh: true})(req); err != nil {
		t.Errorf("external cert mode ready check failed: %v", err)
	}
	if err := webhookReady(nil, errStarted, staticLeader{fresh: true})(req); err == nil {
		t.Error("expected error when webhook server not started")
	}
	if err := webhookReady(nil, okStarted, staticLeader{fresh: false})(req); err == nil {
		t.Error("expected error when leader lease is stale")
	}
	// Self-managed mode with unloaded certManager must fail readiness.
	if err := webhookReady(&certs.Manager{}, okStarted, staticLeader{fresh: true})(req); err == nil {
		t.Error("expected error when self-managed cert is not loaded")
	}
}

func TestDisableHTTP2(t *testing.T) {
	c := &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	disableHTTP2(c)
	if len(c.NextProtos) != 1 || c.NextProtos[0] != "http/1.1" {
		t.Errorf("NextProtos = %v", c.NextProtos)
	}
}
