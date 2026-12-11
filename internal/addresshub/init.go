package addresshub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Initialize creates unique credentials on the deployment host. Existing files
// are never overwritten. Only the certificate (not its key) goes to clients.
func Initialize(dir, publicIP, listen, stateFile string, proxyPort int) (string, error) {
	ip := net.ParseIP(publicIP)
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("public-ip must be IPv4")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	for _, name := range []string{"server.json", "server.crt", "server.key"} {
		if _, err = os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return "", fmt.Errorf("refusing to overwrite %s", name)
		}
	}
	report, err := randomToken()
	if err != nil {
		return "", err
	}
	read, err := randomToken()
	if err != nil {
		return "", err
	}
	cfg := Config{Listen: listen, CertFile: filepath.Join(dir, "server.crt"), KeyFile: filepath.Join(dir, "server.key"), StateFile: stateFile, Endpoint: "home", ProxyPort: proxyPort, ReportToken: report, ReadToken: read}
	if err = cfg.Validate(); err != nil {
		return "", err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", err
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "cnet-addressd " + publicIP}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(2, 0, 0), IPAddresses: []net.IP{ip}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", err
	}
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"server.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}), 0600},
		{"server.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644},
		{"server.json", append(data, '\n'), 0600},
	}
	for _, item := range files {
		f, err := os.OpenFile(filepath.Join(dir, item.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, item.mode)
		if err != nil {
			return "", err
		}
		_, err = f.Write(item.data)
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}
