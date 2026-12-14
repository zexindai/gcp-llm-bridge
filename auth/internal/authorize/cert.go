// Package authorize implements the short-lived LAN HTTPS pairing portal
// and local operator approval socket for interactive ChatGPT OAuth setup.
package authorize

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"time"
)

// TemporaryTLS mints an in-memory 2-hour ECDSA P-256 non-CA leaf certificate
// bound solely to ipStr and returns a hardened TLS config plus SHA-256 fingerprint.
func TemporaryTLS(ipStr string) (*tls.Config, string, error) {
	addr, err := netip.ParseAddr(ipStr)
	if err != nil || !addr.Is4() {
		return nil, "", errors.New("invalid_address")
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 127)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, "", err
	}
	serial.Add(serial, big.NewInt(1))

	now := time.Now().UTC()
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: addr.String()},
		Issuer:                pkix.Name{CommonName: addr.String()},
		NotBefore:             now,
		NotAfter:              now.Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		IPAddresses:           []net.IP{net.IP(addr.AsSlice())},
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(der)
	fingerprint := hex.EncodeToString(sum[:])

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{
			{
				Certificate: [][]byte{der},
				PrivateKey:  key,
			},
		},
	}
	return tlsCfg, fingerprint, nil
}
