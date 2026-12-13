package link

import (
	"crypto/rand"
	"crypto/x509"
	"errors"
	"time"

	"github.com/proshik/krill/internal/secret"
)

const ingressHelperLeafLifetime = 24 * time.Hour

type IngressHelperAuthority struct {
	root, encryptedKey, gateway string
}

func NewIngressHelperAuthority(gatewayLeaf string) (*IngressHelperAuthority, error) {
	if !secret.Enabled() {
		return nil, errors.New("ingress helper requires encrypted issuer keys")
	}
	cert, err := ParseCert(gatewayLeaf)
	if err != nil || cert.IsCA {
		return nil, errors.New("invalid ingress gateway leaf")
	}
	root, err := NewCA(time.Now())
	if err != nil {
		return nil, err
	}
	key := secret.Enc(root.KeyPEM)
	if key == root.KeyPEM {
		return nil, errors.New("could not encrypt ingress helper issuer key")
	}
	return &IngressHelperAuthority{root: root.CertPEM, encryptedKey: key, gateway: gatewayLeaf}, nil
}

func (a *IngressHelperAuthority) RootCA() string { return a.root }

func (a *IngressHelperAuthority) issue(epoch, csr string, now time.Time) (string, error) {
	if !validHelperEpoch(epoch) || !secret.Enabled() {
		return "", errHelperDenied
	}
	req, err := parseCSR(csr)
	if err != nil {
		return "", errors.New("invalid ingress helper CSR")
	}
	key, err := secret.Dec(a.encryptedKey)
	if err != nil {
		return "", err
	}
	issuer, err := loadCA(KeyPair{CertPEM: a.root, KeyPEM: key})
	if err != nil {
		return "", err
	}
	sn, err := serial()
	if err != nil {
		return "", err
	}
	cert := &x509.Certificate{
		SerialNumber: sn, DNSNames: []string{helperServerName(epoch)}, NotBefore: now.Add(-backdate), NotAfter: now.Add(ingressHelperLeafLifetime),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, issuer.cert, req.PublicKey, issuer.key)
	if err != nil {
		return "", err
	}
	return encodeCert(der), nil
}
