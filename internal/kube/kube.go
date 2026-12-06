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

// Package kube is a small Kubernetes API client: what elemental3-deploy does with a management
// cluster (get, list, merge-patch, server-side apply, delete), from a kubeconfig, without the
// weight of client-go.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ErrNotFound is returned for a missing object.
var ErrNotFound = errors.New("not found")

// Client talks to one cluster's API server.
type Client struct {
	Server string
	HTTP   *http.Client
	token  string
}

type kubeconfig struct {
	CurrentContext string `yaml:"current-context"`
	Clusters       []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server                   string `yaml:"server"`
			CertificateAuthority     string `yaml:"certificate-authority"`
			CertificateAuthorityData string `yaml:"certificate-authority-data"`
			InsecureSkipTLSVerify    bool   `yaml:"insecure-skip-tls-verify"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
	Users []struct {
		Name string `yaml:"name"`
		User struct {
			ClientCertificate     string         `yaml:"client-certificate"`
			ClientCertificateData string         `yaml:"client-certificate-data"`
			ClientKey             string         `yaml:"client-key"`
			ClientKeyData         string         `yaml:"client-key-data"`
			Token                 string         `yaml:"token"`
			TokenFile             string         `yaml:"tokenFile"`
			Exec                  map[string]any `yaml:"exec"`
		} `yaml:"user"`
	} `yaml:"users"`
	Contexts []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	} `yaml:"contexts"`
}

// KubeconfigPath is path, or the first file of $KUBECONFIG, or ~/.kube/config; a leading ~/ is
// expanded.
func KubeconfigPath(path string) string {
	if path == "" {
		if env := os.Getenv("KUBECONFIG"); env != "" {
			path = filepath.SplitList(env)[0]
		} else {
			path = "~/.kube/config"
		}
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, rest)
		}
	}
	return path
}

// Load reads a kubeconfig (see KubeconfigPath) and returns a client for a context of it (empty:
// the current one). Client certificates and tokens are supported, exec plugins are not.
func Load(path, contextName string) (*Client, error) {
	path = KubeconfigPath(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var kc kubeconfig
	if err := yaml.Unmarshal(data, &kc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if contextName == "" {
		contextName = kc.CurrentContext
	}
	var clusterName, userName string
	for _, c := range kc.Contexts {
		if c.Name == contextName {
			clusterName, userName = c.Context.Cluster, c.Context.User
		}
	}
	if clusterName == "" {
		return nil, fmt.Errorf("%s has no context %q", path, contextName)
	}
	base := filepath.Dir(path)
	read := func(inline, file string) ([]byte, error) {
		if inline != "" {
			return base64.StdEncoding.DecodeString(inline)
		}
		if file == "" {
			return nil, nil
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(base, file)
		}
		return os.ReadFile(file)
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	c := &Client{}
	for _, cl := range kc.Clusters {
		if cl.Name != clusterName {
			continue
		}
		c.Server = strings.TrimRight(cl.Cluster.Server, "/")
		tlsConfig.InsecureSkipVerify = cl.Cluster.InsecureSkipTLSVerify //nolint:gosec // as the kubeconfig says
		ca, err := read(cl.Cluster.CertificateAuthorityData, cl.Cluster.CertificateAuthority)
		if err != nil {
			return nil, fmt.Errorf("%s: certificate authority: %w", path, err)
		}
		if ca != nil {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("%s: invalid certificate authority", path)
			}
			tlsConfig.RootCAs = pool
		}
	}
	if c.Server == "" {
		return nil, fmt.Errorf("%s has no cluster %q", path, clusterName)
	}
	for _, u := range kc.Users {
		if u.Name != userName {
			continue
		}
		if u.User.Exec != nil {
			return nil, fmt.Errorf("%s: user %s uses an exec credential plugin, which is not supported: use a kubeconfig with a client certificate or a token", path, userName)
		}
		cert, err := read(u.User.ClientCertificateData, u.User.ClientCertificate)
		if err != nil {
			return nil, fmt.Errorf("%s: client certificate: %w", path, err)
		}
		key, err := read(u.User.ClientKeyData, u.User.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("%s: client key: %w", path, err)
		}
		if cert != nil {
			pair, err := tls.X509KeyPair(cert, key)
			if err != nil {
				return nil, fmt.Errorf("%s: client certificate: %w", path, err)
			}
			tlsConfig.Certificates = []tls.Certificate{pair}
		}
		c.token = u.User.Token
		if c.token == "" && u.User.TokenFile != "" {
			t, err := os.ReadFile(u.User.TokenFile)
			if err != nil {
				return nil, err
			}
			c.token = strings.TrimSpace(string(t))
		}
	}
	c.HTTP = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig, Proxy: http.ProxyFromEnvironment}}
	return c, nil
}

// APIError is an error answer of the API server.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

func (c *Client) do(ctx context.Context, method, path, contentType string, body, out any) error {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode >= 300 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &status)
		if status.Message == "" {
			status.Message = strings.TrimSpace(string(data))
		}
		return &APIError{Status: resp.StatusCode, Message: status.Message}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Get reads the object at path into out.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, "", nil, out)
}

// MergePatch applies a JSON merge patch (null removes a field).
func (c *Client) MergePatch(ctx context.Context, path string, patch any) error {
	return c.do(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

// Apply creates or updates an object by server-side apply, as fieldManager.
func (c *Client) Apply(ctx context.Context, path, fieldManager string, object any) error {
	return c.do(ctx, http.MethodPatch, path+"?fieldManager="+fieldManager+"&force=true", "application/apply-patch+yaml", object, nil)
}

// Delete deletes the object at path; a missing one is not an error.
func (c *Client) Delete(ctx context.Context, path string) error {
	if err := c.do(ctx, http.MethodDelete, path, "", nil, nil); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// APIResource describes one resource returned by Kubernetes API discovery.
type APIResource struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Namespaced bool   `json:"namespaced"`
}

// Discover lists the API resources of apiVersion (e.g. "v1" or "cluster.x-k8s.io/v1beta2").
func (c *Client) Discover(ctx context.Context, apiVersion string) ([]APIResource, error) {
	p := "/apis/" + apiVersion
	if !strings.Contains(apiVersion, "/") {
		p = "/api/" + apiVersion
	}
	var list struct {
		Resources []APIResource `json:"resources"`
	}
	if err := c.Get(ctx, p, &list); err != nil {
		return nil, err
	}
	return list.Resources, nil
}

// ObjectPath resolves the REST path of a Kubernetes object using API discovery.
func (c *Client) ObjectPath(ctx context.Context, cache map[string][]APIResource, apiVersion, kind, namespace, name string) (string, error) {
	resources, ok := cache[apiVersion]
	if !ok {
		var err error
		resources, err = c.Discover(ctx, apiVersion)
		if err != nil {
			return "", fmt.Errorf("discovering %s (is the provider installed?): %w", apiVersion, err)
		}
		cache[apiVersion] = resources
	}
	for _, r := range resources {
		if r.Kind != kind || strings.Contains(r.Name, "/") {
			continue
		}
		base := "/apis/" + apiVersion
		if !strings.Contains(apiVersion, "/") {
			base = "/api/" + apiVersion
		}
		if r.Namespaced {
			if namespace == "" {
				namespace = "default"
			}
			return fmt.Sprintf("%s/namespaces/%s/%s/%s", base, namespace, r.Name, name), nil
		}
		return fmt.Sprintf("%s/%s/%s", base, r.Name, name), nil
	}
	return "", fmt.Errorf("kind %s not found in %s", kind, apiVersion)
}

// ApplyYAML creates or updates an object from raw YAML bytes via server-side apply.
func (c *Client) ApplyYAML(ctx context.Context, path, fieldManager string, rawYAML []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		c.Server+path+"?fieldManager="+fieldManager+"&force=true", bytes.NewReader(rawYAML))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/apply-patch+yaml")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 300 {
		var status struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &status)
		if status.Message == "" {
			status.Message = strings.TrimSpace(string(data))
		}
		return &APIError{Status: resp.StatusCode, Message: status.Message}
	}
	return nil
}
