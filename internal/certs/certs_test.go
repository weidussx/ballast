package certs

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	ns     = "ballast-system"
	secret = "ballast-webhook-cert"
	svc    = "ballast-webhook"
	cfg    = "ballast"
)

var start = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func webhookConfig() *admissionregistrationv1.MutatingWebhookConfiguration {
	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: cfg},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			{
				Name:         "pods.ballast.io",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Namespace: ns, Name: svc}},
			},
			{
				Name: "other.example.com",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service:  &admissionregistrationv1.ServiceReference{Namespace: ns, Name: "someone-else"},
					CABundle: []byte("other-ca"),
				},
			},
			{
				Name:         "url.example.com",
				ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: ptr("https://example.invalid/hook")},
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }

func newManager(c client.Client, clk *clock) *Manager {
	return &Manager{
		Reader: c, Writer: c,
		Namespace: ns, SecretName: secret, ServiceName: svc, WebhookConfigName: cfg,
		Now: clk.now,
	}
}

func getSecret(t *testing.T, c client.Client) *corev1.Secret {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: secret}, &s); err != nil {
		t.Fatalf("get secret: %v", err)
	}
	return &s
}

func getConfig(t *testing.T, c client.Client) *admissionregistrationv1.MutatingWebhookConfiguration {
	t.Helper()
	var w admissionregistrationv1.MutatingWebhookConfiguration
	if err := c.Get(context.Background(), types.NamespacedName{Name: cfg}, &w); err != nil {
		t.Fatalf("get webhook config: %v", err)
	}
	return &w
}

func leaf(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	b, _ := pem.Decode(certPEM)
	if b == nil {
		t.Fatal("no PEM block")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verifyAll(t *testing.T, s *corev1.Secret, at time.Time) {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.Data[KeyCACert]) {
		t.Fatal("CA does not parse")
	}
	l := leaf(t, s.Data[KeyTLSCert])
	for _, name := range []string{svc, svc + "." + ns, svc + "." + ns + ".svc", svc + "." + ns + ".svc.cluster.local"} {
		if _, err := l.Verify(x509.VerifyOptions{DNSName: name, Roots: pool, CurrentTime: at}); err != nil {
			t.Errorf("serving cert does not verify for %s: %v", name, err)
		}
	}
	if _, err := tls.X509KeyPair(s.Data[KeyTLSCert], s.Data[KeyTLSKey]); err != nil {
		t.Errorf("serving pair does not load: %v", err)
	}
}

func TestSyncCreatesSecretAndPatchesCABundle(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	if m.Loaded() {
		t.Fatal("Loaded before Sync")
	}
	if err := m.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	s := getSecret(t, c)
	for _, k := range []string{KeyCACert, KeyCAKey, KeyTLSCert, KeyTLSKey} {
		if len(s.Data[k]) == 0 {
			t.Errorf("secret key %s empty", k)
		}
	}
	if s.Labels["app.kubernetes.io/name"] != "ballast" {
		t.Errorf("secret labels = %v", s.Labels)
	}
	verifyAll(t, s, start)

	ca := leaf(t, s.Data[KeyCACert])
	if !ca.IsCA {
		t.Error("CA certificate is not a CA")
	}
	if ca.MaxPathLen != 0 || !ca.MaxPathLenZero {
		t.Errorf("CA pathLen constraints: MaxPathLen=%d MaxPathLenZero=%v, want 0 and true", ca.MaxPathLen, ca.MaxPathLenZero)
	}
	if ca.SerialNumber.Sign() <= 0 {
		t.Errorf("CA serial number = %s, want > 0", ca.SerialNumber)
	}
	srv := leaf(t, s.Data[KeyTLSCert])
	if srv.SerialNumber.Sign() <= 0 {
		t.Errorf("serving serial number = %s, want > 0", srv.SerialNumber)
	}
	if got := srv.NotAfter.Sub(start); got != ServingValidity {
		t.Errorf("serving validity = %s, want %s", got, ServingValidity)
	}

	w := getConfig(t, c)
	if !bytes.Equal(w.Webhooks[0].ClientConfig.CABundle, s.Data[KeyCACert]) {
		t.Error("caBundle of the Ballast webhook is not the CA")
	}
	if string(w.Webhooks[1].ClientConfig.CABundle) != "other-ca" {
		t.Errorf("webhook for another service changed: %q", w.Webhooks[1].ClientConfig.CABundle)
	}
	if len(w.Webhooks[2].ClientConfig.CABundle) != 0 {
		t.Error("URL webhook got a caBundle")
	}

	if !m.Loaded() {
		t.Fatal("not Loaded after Sync")
	}
	got, err := m.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Certificate[0], srv.Raw) {
		t.Error("GetCertificate does not serve the Secret's certificate")
	}
}

func TestSyncSecondCallIsNoop(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s1, w1 := getSecret(t, c), getConfig(t, c)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s2, w2 := getSecret(t, c), getConfig(t, c)
	if s1.ResourceVersion != s2.ResourceVersion {
		t.Errorf("secret resourceVersion %s → %s on a no-op Sync", s1.ResourceVersion, s2.ResourceVersion)
	}
	if w1.ResourceVersion != w2.ResourceVersion {
		t.Errorf("webhook config resourceVersion %s → %s on a no-op Sync", w1.ResourceVersion, w2.ResourceVersion)
	}

	// A second replica with the same Secret loads the same certificate.
	m2 := newManager(c, &clock{t: start.Add(time.Hour)})
	if err := m2.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ := m.GetCertificate(nil)
	b, _ := m2.GetCertificate(nil)
	if !bytes.Equal(a.Certificate[0], b.Certificate[0]) {
		t.Error("two replicas serve different certificates")
	}
	if getSecret(t, c).ResourceVersion != s1.ResourceVersion {
		t.Error("second replica rewrote the Secret")
	}
}

func TestSyncRestoresBlankedCABundle(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Simulate a Helm/Argo sync that blanks the caBundle.
	w := getConfig(t, c)
	w.Webhooks[0].ClientConfig.CABundle = nil
	if err := c.Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(getConfig(t, c).Webhooks[0].ClientConfig.CABundle, getSecret(t, c).Data[KeyCACert]) {
		t.Error("caBundle not restored")
	}
}

func TestSyncRenewsServingCertWithSameCA(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s1 := getSecret(t, c)

	// 300 days later the serving cert (365 d) is inside RenewBefore (90 d);
	// the CA (10 y) is not.
	clk.t = start.Add(300 * 24 * time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := getSecret(t, c)
	if s1.ResourceVersion == s2.ResourceVersion {
		t.Fatal("secret not updated on renewal")
	}
	if !bytes.Equal(s1.Data[KeyCACert], s2.Data[KeyCACert]) || !bytes.Equal(s1.Data[KeyCAKey], s2.Data[KeyCAKey]) {
		t.Error("renewal replaced the CA")
	}
	if bytes.Equal(s1.Data[KeyTLSCert], s2.Data[KeyTLSCert]) {
		t.Error("serving certificate not renewed")
	}
	verifyAll(t, s2, clk.t)
	if got := leaf(t, s2.Data[KeyTLSCert]).NotAfter; !got.Equal(clk.t.Add(ServingValidity)) {
		t.Errorf("renewed NotAfter = %s, want %s", got, clk.t.Add(ServingValidity))
	}
	// caBundle is unchanged because the CA is the same.
	w := getConfig(t, c)
	if !bytes.Equal(w.Webhooks[0].ClientConfig.CABundle, s1.Data[KeyCACert]) {
		t.Error("caBundle changed although the CA did not")
	}
	served, _ := m.GetCertificate(nil)
	if !bytes.Equal(served.Certificate[0], leaf(t, s2.Data[KeyTLSCert]).Raw) {
		t.Error("renewed certificate not served")
	}
}

func TestSyncRenewsJustInsideWindow(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	rv := getSecret(t, c).ResourceVersion
	notAfter := start.Add(ServingValidity)

	clk.t = notAfter.Add(-RenewBefore - time.Minute) // just outside the window
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if getSecret(t, c).ResourceVersion != rv {
		t.Error("renewed before the renewal window")
	}
	clk.t = notAfter.Add(-RenewBefore + time.Minute) // just inside
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if getSecret(t, c).ResourceVersion == rv {
		t.Error("did not renew inside the renewal window")
	}
}

func TestSyncCAExpiringRegeneratesCA(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s1 := getSecret(t, c)
	clk.t = start.Add(CAValidity - RenewBefore + time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := getSecret(t, c)
	if bytes.Equal(s1.Data[KeyCACert], s2.Data[KeyCACert]) {
		t.Error("expiring CA not replaced")
	}
	verifyAll(t, s2, clk.t)
	if !bytes.Equal(getConfig(t, c).Webhooks[0].ClientConfig.CABundle, s2.Data[KeyCACert]) {
		t.Error("caBundle not updated to the new CA")
	}
}

func TestSyncCorruptCARegeneratesEverything(t *testing.T) {
	cases := map[string]func(*corev1.Secret){
		"garbage CA cert": func(s *corev1.Secret) { s.Data[KeyCACert] = []byte("not a cert") },
		"garbage CA key": func(s *corev1.Secret) {
			s.Data[KeyCAKey] = []byte("-----BEGIN EC PRIVATE KEY-----\nAAAA\n-----END EC PRIVATE KEY-----\n")
		},
		"empty data": func(s *corev1.Secret) { s.Data = nil },
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
			m := newManager(c, &clock{t: start})
			ctx := context.Background()
			if err := m.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			s := getSecret(t, c)
			orig := s.DeepCopy()
			corrupt(s)
			if err := c.Update(ctx, s); err != nil {
				t.Fatal(err)
			}
			if err := m.Sync(ctx); err != nil {
				t.Fatalf("Sync after corruption: %v", err)
			}
			s2 := getSecret(t, c)
			if bytes.Equal(s2.Data[KeyCACert], orig.Data[KeyCACert]) {
				t.Error("CA not regenerated")
			}
			if bytes.Equal(s2.Data[KeyTLSCert], orig.Data[KeyTLSCert]) {
				t.Error("serving certificate not regenerated")
			}
			verifyAll(t, s2, start)
			if !bytes.Equal(getConfig(t, c).Webhooks[0].ClientConfig.CABundle, s2.Data[KeyCACert]) {
				t.Error("caBundle not updated to the regenerated CA")
			}
		})
	}
}

func TestSyncCorruptServingCertKeepsCA(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s := getSecret(t, c)
	ca := s.Data[KeyCACert]
	s.Data[KeyTLSKey] = []byte("junk")
	if err := c.Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := getSecret(t, c)
	if !bytes.Equal(s2.Data[KeyCACert], ca) {
		t.Error("CA replaced although only the serving key was bad")
	}
	verifyAll(t, s2, start)
}

func TestSyncServiceRenameReissues(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	rv := getSecret(t, c).ResourceVersion
	m2 := newManager(c, &clock{t: start})
	m2.ServiceName = "renamed"
	_ = m2.Sync(ctx) // no webhook points at "renamed"; only the Secret matters here
	s := getSecret(t, c)
	if s.ResourceVersion == rv {
		t.Fatal("serving cert not reissued for a new service name")
	}
	if !leafHasName(t, s.Data[KeyTLSCert], "renamed.ballast-system.svc") {
		t.Error("reissued cert lacks the new service name")
	}
}

func leafHasName(t *testing.T, certPEM []byte, name string) bool {
	for _, n := range leaf(t, certPEM).DNSNames {
		if n == name {
			return true
		}
	}
	return false
}

func TestSyncMissingWebhookConfigStillLoadsCert(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	m := newManager(c, &clock{t: start})
	if err := m.Sync(context.Background()); err == nil {
		t.Fatal("want error when the MutatingWebhookConfiguration is missing")
	}
	if !m.Loaded() {
		t.Error("serving certificate should be loaded even if the caBundle patch fails")
	}
}

func TestGetCertificateBeforeLoad(t *testing.T) {
	m := &Manager{}
	if m.Loaded() {
		t.Error("Loaded on a fresh Manager")
	}
	if c, err := m.GetCertificate(&tls.ClientHelloInfo{}); err == nil || c != nil {
		t.Errorf("GetCertificate = %v, %v; want nil and an error", c, err)
	}
	if m.NeedLeaderElection() {
		t.Error("NeedLeaderElection = true; every replica must serve the webhook")
	}
}

func TestStartSyncsAndStops(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	m.Interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !m.Loaded() {
		if time.Now().After(deadline) {
			t.Fatal("Start did not load a certificate")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after cancel")
	}
}

func TestSyncCreateRaceReturnsErrorAndRecovers(t *testing.T) {
	ctx := context.Background()
	// The Writer already holds a Secret (another replica won), but this
	// replica's Reader has not seen it yet.
	winner := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	if err := newManager(winner, &clock{t: start}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	stale := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	m := newManager(winner, &clock{t: start})
	m.Reader = stale
	if err := m.Sync(ctx); err == nil {
		t.Fatal("want an error when the Secret was created concurrently")
	}
	if m.Loaded() {
		t.Error("loaded a certificate that was never stored")
	}
	// Next round, with a Reader that sees the winner's Secret, it loads it.
	m.Reader = winner
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	served, _ := m.GetCertificate(nil)
	if !bytes.Equal(served.Certificate[0], leaf(t, getSecret(t, winner).Data[KeyTLSCert]).Raw) {
		t.Error("did not load the winner's certificate")
	}
}

func TestSyncMismatchedCAKeyRecoversOnRenewal(t *testing.T) {
	// The CA key in the Secret parses but does not belong to the CA cert
	// (for example, hand-edited or partially restored). The serving cert
	// still chains to the CA, so nothing happens until renewal; then the
	// Manager must not get stuck signing with the wrong key.
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	other := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	if err := newManager(other, &clock{t: start}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s := getSecret(t, c)
	s.Data[KeyCAKey] = getSecret(t, other).Data[KeyCAKey]
	if err := c.Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	clk.t = start.Add(300 * 24 * time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatalf("Sync at renewal with a mismatched CA key: %v", err)
	}
	verifyAll(t, getSecret(t, c), clk.t)
}

// The chart may pre-create the Secret empty (so Ballast needs no create
// permission); Ballast fills it in place and keeps it Opaque.
func TestSyncFillsPreCreatedEmptySecret(t *testing.T) {
	pre := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: secret}, Type: corev1.SecretTypeOpaque}
	c := fake.NewClientBuilder().WithObjects(pre, webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	if err := m.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	s := getSecret(t, c)
	if s.Type != corev1.SecretTypeOpaque {
		t.Errorf("type = %q, want Opaque", s.Type)
	}
	verifyAll(t, s, clk.t)
	if !m.Loaded() {
		t.Error("certificate not loaded")
	}
}

// A Secret of another type under Ballast's name is neither used nor
// overwritten: Ballast only writes Opaque Secrets.
func TestSyncRefusesNonOpaqueSecret(t *testing.T) {
	other := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: secret, ResourceVersion: "7",
			Annotations: map[string]string{corev1.ServiceAccountNameKey: "admin"}},
		Type: corev1.SecretTypeServiceAccountToken,
		Data: map[string][]byte{corev1.ServiceAccountTokenKey: []byte("token")},
	}
	c := fake.NewClientBuilder().WithObjects(other, webhookConfig()).Build()
	m := newManager(c, &clock{t: start})
	err := m.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Opaque") {
		t.Fatalf("Sync error = %v, want a type error", err)
	}
	s := getSecret(t, c)
	if s.Type != corev1.SecretTypeServiceAccountToken || len(s.Data) != 1 || s.ResourceVersion != "7" {
		t.Errorf("secret was modified: type=%q data keys=%d rv=%s", s.Type, len(s.Data), s.ResourceVersion)
	}
	if m.Loaded() {
		t.Error("certificate loaded from a non-Opaque Secret")
	}
	if len(getConfig(t, c).Webhooks[0].ClientConfig.CABundle) != 0 {
		t.Error("caBundle written from a non-Opaque Secret")
	}
}

func TestSerialPositive(t *testing.T) {
	for range 32 {
		n, err := serial()
		if err != nil {
			t.Fatalf("serial: %v", err)
		}
		if n.Sign() <= 0 {
			t.Fatalf("serial = %s, want > 0", n)
		}
		if n.BitLen() > 127 {
			t.Fatalf("serial bit length = %d, want <= 127", n.BitLen())
		}
	}
}

func countPEMCerts(t *testing.T, pemBytes []byte) int {
	t.Helper()
	n := 0
	rest := pemBytes
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return n
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			t.Fatalf("invalid cert block %d: %v", n, err)
		}
		n++
	}
}

func TestSyncCreateRaceLoadsWinnerInSingleSync(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	// Winning replica creates the Secret first.
	if err := newManager(c, &clock{t: start}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	winnerSecret := getSecret(t, c)

	// Simulate the second replica seeing NotFound on its initial Get, losing
	// Create with AlreadyExists, and then immediately reading the winner's
	// Secret within the same Sync call.
	var secretGets atomic.Int32
	r := fake.NewClientBuilder().
		WithObjects(winnerSecret.DeepCopy(), webhookConfig()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && secretGets.Add(1) == 1 {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

	m := newManager(r, &clock{t: start})
	if err := m.Sync(ctx); err != nil {
		t.Fatalf("Sync failed on AlreadyExists race: %v", err)
	}
	if !m.Loaded() {
		t.Fatal("certificate not loaded after single Sync on AlreadyExists race")
	}
	served, err := m.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(served.Certificate[0], leaf(t, winnerSecret.Data[KeyTLSCert]).Raw) {
		t.Error("did not load the winning replica's certificate")
	}
}

func TestStartRetriesQuicklyAfterInitialError(t *testing.T) {
	var secretGets atomic.Int32
	c := fake.NewClientBuilder().
		WithObjects(webhookConfig()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok && secretGets.Add(1) <= 2 {
					return errors.New("transient apiserver error")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

	m := newManager(c, &clock{t: start})
	m.Interval = time.Hour // must NOT wait Interval on transient error
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for !m.Loaded() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Start did not retry quickly after initial Sync errors")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not stop after cancel")
	}
}

func TestSyncCARotationRetainsOldCAUntilExpiry(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(webhookConfig()).Build()
	clk := &clock{t: start}
	m := newManager(c, clk)
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Keep the serving cert active just before CA rotation (renewed once within CA lifetime).
	clk.t = start.Add(CAValidity - 180*24*time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	beforeRotation := getSecret(t, c)
	oldServing := leaf(t, beforeRotation.Data[KeyTLSCert])

	// Enter the CA renewal window while the old CA is still valid for ~89 days.
	clk.t = start.Add(CAValidity - RenewBefore + time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	rotated := getSecret(t, c)
	if got := countPEMCerts(t, rotated.Data[KeyCACert]); got != 2 {
		t.Fatalf("ca.crt has %d certs after rotation, want 2 (new CA + still-valid old CA)", got)
	}
	// Primary CA (first block) matches ca.key and is the new CA.
	if _, err := parseCA(material{caCert: rotated.Data[KeyCACert], caKey: rotated.Data[KeyCAKey]}); err != nil {
		t.Fatalf("parseCA after rotation: %v", err)
	}
	// Both the new serving cert AND an existing replica's old serving cert verify
	// against the updated caBundle (zero-downtime rollover).
	verifyAll(t, rotated, clk.t)
	caBundle := getConfig(t, c).Webhooks[0].ClientConfig.CABundle
	if !bytes.Equal(caBundle, rotated.Data[KeyCACert]) {
		t.Fatal("caBundle does not equal rotated ca.crt")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBundle) {
		t.Fatal("caBundle failed to parse")
	}
	if _, err := oldServing.Verify(x509.VerifyOptions{DNSName: svc, Roots: pool, CurrentTime: clk.t}); err != nil {
		t.Errorf("old replica serving cert not trusted by rotated caBundle: %v", err)
	}

	// A subsequent Sync while both CAs are valid is a no-op.
	rv := rotated.ResourceVersion
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if getSecret(t, c).ResourceVersion != rv {
		t.Error("Sync rewrote Secret unnecessarily while both CAs are still valid")
	}

	// Once the old CA expires, the next Sync prunes it from ca.crt and caBundle.
	clk.t = start.Add(CAValidity + time.Hour)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	pruned := getSecret(t, c)
	if got := countPEMCerts(t, pruned.Data[KeyCACert]); got != 1 {
		t.Fatalf("ca.crt has %d certs after old CA expired, want 1", got)
	}
	if !bytes.Equal(getConfig(t, c).Webhooks[0].ClientConfig.CABundle, pruned.Data[KeyCACert]) {
		t.Error("caBundle did not prune expired old CA")
	}
	verifyAll(t, pruned, clk.t)
}
