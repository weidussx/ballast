package main

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"testing"
	"time"

	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func validOptions() options {
	return options{
		gateWarnAfter: time.Minute, gateTimeout: 2 * time.Minute,
		maxConcurrentReconciles: 4,
		certSecret:              "ballast-webhook-cert", leaderElectionID: "ballast-leader",
	}
}

func TestValidate(t *testing.T) {
	if err := validOptions().validate(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	for name, mutate := range map[string]func(*options){
		"warn after timeout":    func(o *options) { o.gateWarnAfter = 3 * time.Minute },
		"zero warn":             func(o *options) { o.gateWarnAfter = 0 },
		"zero workers":          func(o *options) { o.maxConcurrentReconciles = 0 },
		"empty secret":          func(o *options) { o.certSecret = "" },
		"bad secret name":       func(o *options) { o.certSecret = "Ballast_Cert" },
		"bad leader-election":   func(o *options) { o.leaderElectionID = "a/b" },
		"empty leader-elect ID": func(o *options) { o.leaderElectionID = "" },
	} {
		o := validOptions()
		mutate(&o)
		if err := o.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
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

func TestDisableHTTP2(t *testing.T) {
	c := &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	disableHTTP2(c)
	if len(c.NextProtos) != 1 || c.NextProtos[0] != "http/1.1" {
		t.Errorf("NextProtos = %v", c.NextProtos)
	}
}
