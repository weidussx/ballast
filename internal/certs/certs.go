// Package certs keeps the webhook's self-signed TLS material.
//
// Every replica runs a Manager. The CA and serving certificate live in one
// Opaque Secret so all replicas serve the same certificate; the first replica
// to start creates it, or fills it in if it exists with no usable data.
// That Secret (Get, Create, Update) and the caBundle are the only objects a
// Manager writes. Each replica reloads the Secret periodically, renews the
// serving certificate (same CA) ahead of expiry, and keeps the
// MutatingWebhookConfiguration's caBundle equal to the CA, which also undoes
// a Helm or Argo CD sync that blanked it.
package certs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync/atomic"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Secret data keys.
const (
	KeyCACert  = "ca.crt"
	KeyCAKey   = "ca.key"
	KeyTLSCert = corev1.TLSCertKey
	KeyTLSKey  = corev1.TLSPrivateKeyKey
)

// Validity periods.
const (
	CAValidity      = 10 * 365 * 24 * time.Hour
	ServingValidity = 365 * 24 * time.Hour
	RenewBefore     = 90 * 24 * time.Hour
)

// Manager maintains the Secret, the in-memory serving certificate and the
// webhook caBundle.
type Manager struct {
	// Reader reads straight from the API server (no cache), Writer writes.
	Reader            client.Reader
	Writer            client.Writer
	Namespace         string
	SecretName        string
	ServiceName       string
	WebhookConfigName string
	Interval          time.Duration
	Now               func() time.Time

	current atomic.Pointer[tls.Certificate]
}

// GetCertificate serves the current certificate to the webhook server.
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c := m.current.Load()
	if c == nil {
		return nil, errors.New("webhook serving certificate not loaded yet")
	}
	return c, nil
}

// Loaded reports whether a serving certificate is available.
func (m *Manager) Loaded() bool { return m.current.Load() != nil }

// NeedLeaderElection is false: every replica serves the webhook.
func (m *Manager) NeedLeaderElection() bool { return false }

// Start runs Sync now and then every Interval until ctx ends.
func (m *Manager) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("certs")
	interval := m.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := m.Sync(ctx); err != nil {
			log.Error(err, "certificate sync failed; will retry", "retryIn", interval)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Sync makes the Secret valid, loads it, and fixes the caBundle.
func (m *Manager) Sync(ctx context.Context) error {
	bundle, err := m.ensureSecret(ctx)
	if err != nil {
		return err
	}
	cert, err := tls.X509KeyPair(bundle.tlsCert, bundle.tlsKey)
	if err != nil {
		return fmt.Errorf("load serving certificate: %w", err)
	}
	m.current.Store(&cert)
	return m.ensureCABundle(ctx, bundle.caCert)
}

type material struct {
	caCert, caKey, tlsCert, tlsKey []byte
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) dnsNames() []string {
	return []string{
		m.ServiceName,
		fmt.Sprintf("%s.%s", m.ServiceName, m.Namespace),
		fmt.Sprintf("%s.%s.svc", m.ServiceName, m.Namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", m.ServiceName, m.Namespace),
	}
}

func (m *Manager) ensureSecret(ctx context.Context) (material, error) {
	key := types.NamespacedName{Namespace: m.Namespace, Name: m.SecretName}
	var s corev1.Secret
	err := m.Reader.Get(ctx, key, &s)
	if apierrors.IsNotFound(err) {
		mat, genErr := m.generate(nil)
		if genErr != nil {
			return material{}, genErr
		}
		s = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: m.Namespace, Name: m.SecretName,
				Labels: map[string]string{"app.kubernetes.io/name": "ballast", "app.kubernetes.io/component": "webhook-cert"}},
			Type: corev1.SecretTypeOpaque,
			Data: mat.data(),
		}
		if err := m.Writer.Create(ctx, &s); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Another replica won the race; use its Secret next round.
				return material{}, fmt.Errorf("secret %s created concurrently by another replica: %w", key, err)
			}
			return material{}, fmt.Errorf("create secret %s: %w", key, err)
		}
		return mat, nil
	}
	if err != nil {
		return material{}, fmt.Errorf("read secret %s: %w", key, err)
	}
	// Ballast only ever writes an Opaque Secret. Any other type (for example
	// a service-account token Secret someone created under this name) is
	// neither read nor overwritten.
	if s.Type != corev1.SecretTypeOpaque && s.Type != "" { // the API server defaults "" to Opaque
		return material{}, fmt.Errorf("secret %s has type %q, want %q; delete it so Ballast can create its own", key, s.Type, corev1.SecretTypeOpaque)
	}

	mat := material{caCert: s.Data[KeyCACert], caKey: s.Data[KeyCAKey], tlsCert: s.Data[KeyTLSCert], tlsKey: s.Data[KeyTLSKey]}
	ca, caErr := parseCA(mat)
	switch {
	case caErr != nil || m.now().Add(RenewBefore).After(ca.cert.NotAfter):
		// Unusable or expiring CA: start over. Replicas pick up the new CA and
		// the caBundle within one Interval; requests in between fail open.
		ca = nil
	case m.servingOK(mat):
		return mat, nil
	}
	newMat, err := m.generate(ca)
	if err != nil {
		return material{}, err
	}
	s.Data = newMat.data()
	if err := m.Writer.Update(ctx, &s); err != nil {
		return material{}, fmt.Errorf("update secret %s: %w", key, err)
	}
	return newMat, nil
}

func (mat material) data() map[string][]byte {
	return map[string][]byte{KeyCACert: mat.caCert, KeyCAKey: mat.caKey, KeyTLSCert: mat.tlsCert, KeyTLSKey: mat.tlsKey}
}

type caPair struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
	kpem []byte
}

func parseCA(mat material) (*caPair, error) {
	cb, _ := pem.Decode(mat.caCert)
	kb, _ := pem.Decode(mat.caKey)
	if cb == nil || kb == nil {
		return nil, errors.New("CA PEM missing")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, err
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("CA key does not match CA certificate")
	}
	return &caPair{cert: cert, key: key, pem: mat.caCert, kpem: mat.caKey}, nil
}

// servingOK: the serving pair loads, chains to the CA, covers our DNS names
// and is not inside the renewal window.
func (m *Manager) servingOK(mat material) bool {
	pair, err := tls.X509KeyPair(mat.tlsCert, mat.tlsKey)
	if err != nil || len(pair.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return false
	}
	if m.now().Add(RenewBefore).After(leaf.NotAfter) {
		return false
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(mat.caCert) {
		return false
	}
	for _, name := range m.dnsNames() {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: pool, CurrentTime: m.now()}); err != nil {
			return false
		}
	}
	return true
}

// generate issues a serving certificate, and a new CA when ca is nil.
func (m *Manager) generate(ca *caPair) (material, error) {
	now := m.now()
	if ca == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return material{}, err
		}
		tmpl := &x509.Certificate{
			SerialNumber:          serial(),
			Subject:               pkix.Name{CommonName: "ballast-webhook-ca"},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(CAValidity),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			return material{}, fmt.Errorf("create CA: %w", err)
		}
		cert, _ := x509.ParseCertificate(der)
		kder, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return material{}, err
		}
		ca = &caPair{cert: cert, key: key,
			pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			kpem: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return material{}, err
	}
	notAfter := now.Add(ServingValidity)
	if notAfter.After(ca.cert.NotAfter) {
		notAfter = ca.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: fmt.Sprintf("%s.%s.svc", m.ServiceName, m.Namespace)},
		DNSNames:     m.dnsNames(),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return material{}, fmt.Errorf("create serving certificate: %w", err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return material{}, err
	}
	return material{
		caCert:  ca.pem,
		caKey:   ca.kpem,
		tlsCert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		tlsKey:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}),
	}, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

func (m *Manager) ensureCABundle(ctx context.Context, ca []byte) error {
	var cfg admissionregistrationv1.MutatingWebhookConfiguration
	if err := m.Reader.Get(ctx, types.NamespacedName{Name: m.WebhookConfigName}, &cfg); err != nil {
		return fmt.Errorf("read MutatingWebhookConfiguration %s: %w", m.WebhookConfigName, err)
	}
	orig := cfg.DeepCopy()
	changed := false
	for i := range cfg.Webhooks {
		w := &cfg.Webhooks[i]
		if w.ClientConfig.Service == nil || w.ClientConfig.Service.Name != m.ServiceName {
			continue
		}
		if !bytes.Equal(w.ClientConfig.CABundle, ca) {
			w.ClientConfig.CABundle = slices.Clone(ca)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := m.Writer.Patch(ctx, &cfg, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch caBundle on %s: %w", m.WebhookConfigName, err)
	}
	logf.FromContext(ctx).WithName("certs").Info("updated webhook caBundle", "webhookConfiguration", m.WebhookConfigName)
	return nil
}
