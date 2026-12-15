package clusterspec

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"path"
	"slices"
	"strings"
	"time"
)

// K3sSecrets is a K3s cluster's root of trust: the CAs K3s would otherwise
// generate on its first start, and an admin client certificate signed by the
// client CA.
//
// Generated before the cluster exists, by `task cluster-k3s:secrets`, and
// kept as one secret value in the stack config. That is what lets the cluster
// tier write a kubeconfig without ever reaching a node — the Talos tier gets
// the same from the Talos API — and it is why the cluster CA, as on Talos,
// lives only in the stack.
type K3sSecrets struct {
	ServerCA        KeyPair `json:"serverCA"`
	ClientCA        KeyPair `json:"clientCA"`
	RequestHeaderCA KeyPair `json:"requestHeaderCA"`
	EtcdPeerCA      KeyPair `json:"etcdPeerCA"`
	EtcdServerCA    KeyPair `json:"etcdServerCA"`
	// ServiceKey signs service account tokens.
	ServiceKey string `json:"serviceKey"`
	// Admin is a client certificate in system:masters, signed by ClientCA.
	Admin KeyPair `json:"admin"`
}

// KeyPair is a PEM certificate and its PEM private key.
type KeyPair struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// K3sSecretsConfigKey is the stack config key that holds the bundle.
const K3sSecretsConfigKey = "k3sSecrets"

// K3sAdminUser is the admin certificate's common name.
const K3sAdminUser = "hetzner-iac-admin"

// k3sCAValidity is how long the CAs are valid. K3s rotates the leaf
// certificates it issues; it never rotates a CA it was given.
const k3sCAValidity = 10 * 365 * 24 * time.Hour

// k3sAdminValidity is the admin certificate's lifetime. Renewal is
// re-running the generator with the existing CAs kept.
const k3sAdminValidity = 365 * 24 * time.Hour

// GenerateK3sSecrets creates a fresh bundle for a cluster.
func GenerateK3sSecrets(cluster string, now time.Time) (*K3sSecrets, error) {
	var bundle K3sSecrets

	for _, ca := range []struct {
		pair *KeyPair
		name string
	}{
		{&bundle.ServerCA, "server-ca"},
		{&bundle.ClientCA, "client-ca"},
		{&bundle.RequestHeaderCA, "request-header-ca"},
		{&bundle.EtcdPeerCA, "etcd-peer-ca"},
		{&bundle.EtcdServerCA, "etcd-server-ca"},
	} {
		pair, err := newCA(fmt.Sprintf("%s-%s@%d", cluster, ca.name, now.Unix()), now)
		if err != nil {
			return nil, err
		}

		*ca.pair = pair
	}

	serviceKey, err := newKey()
	if err != nil {
		return nil, err
	}

	bundle.ServiceKey, err = encodeKey(serviceKey)
	if err != nil {
		return nil, err
	}

	if err := bundle.RenewAdmin(now); err != nil {
		return nil, err
	}

	return &bundle, nil
}

// RenewAdmin issues a new admin certificate from the bundle's client CA.
func (s *K3sSecrets) RenewAdmin(now time.Time) error {
	caCert, caKey, err := s.ClientCA.parse()
	if err != nil {
		return fmt.Errorf("client CA: %w", err)
	}

	key, err := newKey()
	if err != nil {
		return err
	}

	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: K3sAdminUser, Organization: []string{"system:masters"}},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(k3sAdminValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	pair, err := sign(template, caCert, key, caKey)
	if err != nil {
		return err
	}

	s.Admin = pair

	return nil
}

// ParseK3sSecrets reads a bundle and checks every part is present and parses.
func ParseK3sSecrets(raw string) (*K3sSecrets, error) {
	var bundle K3sSecrets
	if err := json.Unmarshal([]byte(raw), &bundle); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrK3sSecretsIncomplete, err)
	}

	for name, pair := range bundle.pairs() {
		if _, _, err := pair.parse(); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrK3sSecretsIncomplete, name, err)
		}
	}

	if block, _ := pem.Decode([]byte(bundle.ServiceKey)); block == nil {
		return nil, fmt.Errorf("%w: serviceKey is not PEM", ErrK3sSecretsIncomplete)
	}

	return &bundle, nil
}

// JSON is the bundle as the stack config stores it.
func (s *K3sSecrets) JSON() (string, error) {
	out, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("k3s secrets: %w", err)
	}

	return string(out), nil
}

func (s *K3sSecrets) pairs() map[string]KeyPair {
	return map[string]KeyPair{
		"serverCA":        s.ServerCA,
		"clientCA":        s.ClientCA,
		"requestHeaderCA": s.RequestHeaderCA,
		"etcdPeerCA":      s.EtcdPeerCA,
		"etcdServerCA":    s.EtcdServerCA,
		"admin":           s.Admin,
	}
}

// files are the CA files K3s looks for under its TLS directory on first
// start. The admin certificate is not among them: it never goes to a node.
func (s *K3sSecrets) files() []cloudFile {
	files := []cloudFile{{Path: path.Join(k3sTLSDir, "service.key"), Permissions: "0600", Content: s.ServiceKey}}

	for name, pair := range map[string]KeyPair{
		"server-ca":         s.ServerCA,
		"client-ca":         s.ClientCA,
		"request-header-ca": s.RequestHeaderCA,
		"etcd/peer-ca":      s.EtcdPeerCA,
		"etcd/server-ca":    s.EtcdServerCA,
	} {
		files = append(files,
			cloudFile{Path: path.Join(k3sTLSDir, name+".crt"), Permissions: "0644", Content: pair.Cert},
			cloudFile{Path: path.Join(k3sTLSDir, name+".key"), Permissions: "0600", Content: pair.Key})
	}

	// Map order is random, and user data that changes on every preview would
	// replace the node every time.
	slices.SortFunc(files, func(a, b cloudFile) int { return strings.Compare(a.Path, b.Path) })

	return files
}

func newCA(name string, now time.Time) (KeyPair, error) {
	key, err := newKey()
	if err != nil {
		return KeyPair{}, err
	}

	template := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(k3sCAValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	return sign(template, template, key, key)
}

func sign(template, parent *x509.Certificate, key *ecdsa.PrivateKey, signer crypto.Signer) (KeyPair, error) {
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), signer)
	if err != nil {
		return KeyPair{}, fmt.Errorf("certificate %s: %w", template.Subject.CommonName, err)
	}

	encoded, err := encodeKey(key)
	if err != nil {
		return KeyPair{}, err
	}

	return KeyPair{
		Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		Key:  encoded,
	}, nil
}

func (p KeyPair) parse() (*x509.Certificate, crypto.Signer, error) {
	certBlock, _ := pem.Decode([]byte(p.Cert))
	if certBlock == nil {
		return nil, nil, fmt.Errorf("certificate is not PEM")
	}

	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}

	keyBlock, _ := pem.Decode([]byte(p.Key))
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("key is not PEM")
	}

	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}

	return cert, key, nil
}

func newKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}

	return key, nil
}

func encodeKey(key *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("encode key: %w", err)
	}

	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})), nil
}

func serial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)

	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}

	return n
}
