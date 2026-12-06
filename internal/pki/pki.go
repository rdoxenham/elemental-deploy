/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package pki generates a cluster's RKE2 certificate authorities before its first boot, so
// that elemental3-deploy can sign client certificates (a kubeconfig) without access to the
// nodes. RKE2 uses CA files it finds in server/tls on the first server's first start instead
// of generating its own; joining servers get them from the cluster's bootstrap data.
package pki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// TLSDir is where RKE2 looks for the CA files.
const TLSDir = "/var/lib/rancher/rke2/server/tls"

// cas are the CAs RKE2 accepts from disk, by file name stem relative to TLSDir.
var cas = []string{"server-ca", "client-ca", "request-header-ca", "etcd/peer-ca", "etcd/server-ca"}

const serviceKey = "service.key"

const (
	caValidity     = 10 * 365 * 24 * time.Hour
	clientValidity = 365 * 24 * time.Hour
)

// PKI holds the PEM files, keyed by path relative to TLSDir.
type PKI struct {
	files map[string][]byte
}

// Load reads the PKI kept in dir; it returns fs.ErrNotExist when there is none.
func Load(dir string) (*PKI, error) {
	p := &PKI{files: map[string][]byte{}}
	for _, name := range names() {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && len(p.files) > 0 {
				return nil, fmt.Errorf("incomplete PKI in %s: %s is missing", dir, name)
			}
			return nil, err
		}
		p.files[name] = data
	}
	return p, nil
}

// Generate creates new CAs for cluster and keeps them in dir (mode 0600).
func Generate(dir, cluster string) (*PKI, error) {
	p := &PKI{files: map[string][]byte{}}
	for _, name := range cas {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		tmpl := &x509.Certificate{
			Subject:               pkix.Name{CommonName: fmt.Sprintf("%s-%s@elemental-deploy", cluster, filepath.Base(name))},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(caValidity),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		certPEM, keyPEM, err := sign(tmpl, key, nil, nil)
		if err != nil {
			return nil, err
		}
		p.files[name+".crt"] = certPEM
		p.files[name+".key"] = keyPEM
	}
	// RKE2 expects an RSA key to sign service-account tokens.
	saKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	saDER, err := x509.MarshalPKCS8PrivateKey(saKey)
	if err != nil {
		return nil, err
	}
	p.files[serviceKey] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: saDER})

	for name, data := range p.files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func names() []string {
	var n []string
	for _, ca := range cas {
		n = append(n, ca+".crt", ca+".key")
	}
	return append(n, serviceKey)
}

// NodeFiles are the files the first server needs, keyed by absolute path, with their mode.
func (p *PKI) NodeFiles() map[string]File {
	out := map[string]File{}
	for name, data := range p.files {
		mode := 0o600
		if filepath.Ext(name) == ".crt" {
			mode = 0o644
		}
		out[filepath.Join(TLSDir, name)] = File{Contents: string(data), Mode: mode}
	}
	return out
}

// File is a file for a node.
type File struct {
	Contents string
	Mode     int
}

// ServerCA is the CA the Kubernetes API's serving certificate is signed by.
func (p *PKI) ServerCA() []byte { return p.files["server-ca.crt"] }

// ClientCertificate signs a client certificate for user in groups with the client CA.
func (p *PKI) ClientCertificate(user string, groups ...string) (certPEM, keyPEM []byte, err error) {
	caCert, caKey, err := p.ca("client-ca")
	if err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: user, Organization: groups},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(clientValidity),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	return sign(tmpl, key, caCert, caKey)
}

func (p *PKI) ca(name string) (*x509.Certificate, crypto.Signer, error) {
	block, _ := pem.Decode(p.files[name+".crt"])
	if block == nil {
		return nil, nil, fmt.Errorf("%s.crt is not PEM", name)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	block, _ = pem.Decode(p.files[name+".key"])
	if block == nil {
		return nil, nil, fmt.Errorf("%s.key is not PEM", name)
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// sign creates a certificate for key from tmpl, signed by parent (self-signed when nil).
func sign(tmpl *x509.Certificate, key *ecdsa.PrivateKey, parent *x509.Certificate, parentKey crypto.Signer) (certPEM, keyPEM []byte, err error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl.SerialNumber = serial
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}
