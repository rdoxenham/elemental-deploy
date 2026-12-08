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

package nico

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/suse/elemental-deploy/internal/spec"
)

// The part of NICo's REST API (v2, as its Go SDK github.com/NVIDIA/infra-controller/rest-api/sdk/standard
// models it) the provider uses: the current tenant, instances, machines and instance types.

// Instance statuses (InstanceStatus; Terminated is returned too, though the SDK's enum omits it).
const (
	statusReady       = "Ready"
	statusError       = "Error"
	statusTerminating = "Terminating"
	statusTerminated  = "Terminated"
)

// Machine statuses (MachineStatus).
const machineReady = "Ready"

type statusDetail struct {
	Status  string  `json:"status,omitempty"`
	Message *string `json:"message,omitempty"`
}

type iface struct {
	IPAddresses []string `json:"ipAddresses,omitempty"`
}

type instance struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Status            string            `json:"status"`
	MachineID         *string           `json:"machineId,omitempty"`
	OperatingSystemID *string           `json:"operatingSystemId,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Interfaces        []iface           `json:"interfaces,omitempty"`
	StatusHistory     []statusDetail    `json:"statusHistory,omitempty"`
}

// message is the latest status message, "" when none.
func (i *instance) message() string {
	for k := len(i.StatusHistory) - 1; k >= 0; k-- {
		if m := i.StatusHistory[k].Message; m != nil && *m != "" {
			return *m
		}
	}
	return ""
}

// address is the instance's first IP address, "" when it has none yet.
func (i *instance) address() string {
	for _, f := range i.Interfaces {
		if len(f.IPAddresses) > 0 {
			return f.IPAddresses[0]
		}
	}
	return ""
}

func (i *instance) gone() bool {
	return strings.EqualFold(i.Status, statusTerminated)
}

type interfaceRequest struct {
	SubnetID    string `json:"subnetId,omitempty"`
	VPCPrefixID string `json:"vpcPrefixId,omitempty"`
	IsPhysical  bool   `json:"isPhysical,omitempty"`
}

type createRequest struct {
	Name                 string             `json:"name"`
	Description          string             `json:"description,omitempty"`
	TenantID             string             `json:"tenantId"`
	InstanceTypeID       string             `json:"instanceTypeId,omitempty"`
	MachineID            string             `json:"machineId,omitempty"`
	MachineLabelSelector map[string]string  `json:"machineLabelSelector,omitempty"`
	VPCID                string             `json:"vpcId"`
	UserData             string             `json:"userData,omitempty"`
	OperatingSystemID    string             `json:"operatingSystemId"`
	PhoneHomeEnabled     bool               `json:"phoneHomeEnabled"`
	Labels               map[string]string  `json:"labels,omitempty"`
	Interfaces           []interfaceRequest `json:"interfaces,omitempty"`
	AutoNetwork          bool               `json:"autoNetwork,omitempty"`
	SSHKeyGroupIDs       []string           `json:"sshKeyGroupIds,omitempty"`
}

type machine struct {
	ID             string            `json:"id"`
	Status         string            `json:"status"`
	InstanceID     *string           `json:"instanceId,omitempty"`
	InstanceTypeID *string           `json:"instanceTypeId,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
}

type instanceType struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	AllocationStats *struct {
		UnusedUsable *int `json:"unusedUsable,omitempty"`
	} `json:"allocationStats,omitempty"`
}

// errNotFound is a missing resource (HTTP 404).
var errNotFound = errors.New("not found")

// apiError is an error response of the API.
type apiError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *apiError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("NICo API %s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

func (e *apiError) Is(target error) bool {
	return target == errNotFound && e.Status == http.StatusNotFound
}

// credentials authenticate to the API: a bearer token, or OAuth: client credentials, or a user's
// password (resource owner password grant, as Keycloak-fronted NICo sites hand out) when Username
// is set.
type credentials struct {
	Token        string `yaml:"token,omitempty"`
	TokenURL     string `yaml:"tokenURL,omitempty"`
	ClientID     string `yaml:"clientID,omitempty"`
	ClientSecret string `yaml:"clientSecret,omitempty"`
	Scope        string `yaml:"scope,omitempty"`
	Username     string `yaml:"username,omitempty"`
	Password     string `yaml:"password,omitempty"`
}

// client is a NICo REST API client for one org.
type client struct {
	base, org string
	http      *http.Client
	creds     credentials

	mu      sync.Mutex
	token   string
	expires time.Time
	tenant  string
}

func newClient(n *spec.NICo, creds credentials) (*client, error) {
	tlsConfig := &tls.Config{InsecureSkipVerify: n.InsecureSkipTLSVerify} //nolint:gosec // explicitly asked for
	if n.CAFile != "" {
		pem, err := os.ReadFile(expandHome(n.CAFile))
		if err != nil {
			return nil, fmt.Errorf("cloud.nico.caFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("cloud.nico.caFile %s holds no PEM certificate", n.CAFile)
		}
		tlsConfig.RootCAs = pool
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	return &client{
		base:  strings.TrimSuffix(n.Endpoint, "/"),
		org:   n.Org,
		http:  &http.Client{Transport: transport, Timeout: 60 * time.Second},
		creds: creds,
	}, nil
}

// bearer is the access token: the static one, or one from the token URL, renewed before it
// expires.
func (c *client) bearer(ctx context.Context) (string, error) {
	if c.creds.Token != "" || c.creds.TokenURL == "" {
		return c.creds.Token, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	if c.creds.Username != "" {
		form = url.Values{"grant_type": {"password"}, "username": {c.creds.Username}, "password": {c.creds.Password}}
	}
	if c.creds.Scope != "" {
		form.Set("scope", c.creds.Scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.creds.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.creds.ClientID), url.QueryEscape(c.creds.ClientSecret))
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("NICo API token: %w", err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("NICo API token from %s: %d %s", c.creds.TokenURL, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	c.token = tok.AccessToken
	c.expires = time.Now().Add(time.Duration(max(tok.ExpiresIn-60, 30)) * time.Second)
	return c.token, nil
}

// do sends a request to the org's API (path below /v2/org/<org>/nico) and decodes the response
// into out, unless nil.
func (c *client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	full := c.base + "/v2/org/" + url.PathEscape(c.org) + "/nico" + path
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	token, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("NICo API %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg == "" && !json.Valid(data) {
			msg = strings.TrimSpace(string(data))
		}
		return &apiError{Method: method, Path: path, Status: resp.StatusCode, Message: msg}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("NICo API %s %s: decoding the response: %w", method, path, err)
	}
	return nil
}

// tenantID is the ID of the org's current tenant.
func (c *client) tenantID(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.tenant
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var t struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/tenant/current", nil, nil, &t); err != nil {
		return "", err
	}
	if t.ID == "" {
		return "", fmt.Errorf("org %s has no current tenant", c.org)
	}
	c.mu.Lock()
	c.tenant = t.ID
	c.mu.Unlock()
	return t.ID, nil
}

const pageSize = 100

// listInstances lists the instances of a VPC, every page.
func (c *client) listInstances(ctx context.Context, vpc string) ([]instance, error) {
	var all []instance
	for page := 1; ; page++ {
		var items []instance
		q := url.Values{"vpcId": {vpc}, "pageNumber": {strconv.Itoa(page)}, "pageSize": {strconv.Itoa(pageSize)}}
		if err := c.do(ctx, http.MethodGet, "/instance", q, nil, &items); err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < pageSize {
			return all, nil
		}
	}
}

func (c *client) getInstance(ctx context.Context, id string) (*instance, error) {
	var i instance
	if err := c.do(ctx, http.MethodGet, "/instance/"+url.PathEscape(id), nil, nil, &i); err != nil {
		return nil, err
	}
	return &i, nil
}

func (c *client) createInstance(ctx context.Context, r createRequest) (*instance, error) {
	var i instance
	if err := c.do(ctx, http.MethodPost, "/instance", nil, r, &i); err != nil {
		return nil, err
	}
	return &i, nil
}

func (c *client) deleteInstance(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/instance/"+url.PathEscape(id), nil, map[string]any{}, nil)
}

func (c *client) getMachine(ctx context.Context, id string) (*machine, error) {
	var m machine
	if err := c.do(ctx, http.MethodGet, "/machine/"+url.PathEscape(id), nil, nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (c *client) getInstanceType(ctx context.Context, id string) (*instanceType, error) {
	var t instanceType
	q := url.Values{"includeAllocationStats": {"true"}}
	if err := c.do(ctx, http.MethodGet, "/instance/type/"+url.PathEscape(id), q, nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (c *client) getOperatingSystem(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodGet, "/operating-system/"+url.PathEscape(id), nil, nil, nil)
}

// name is the name of the object at path (e.g. /vpc/<id>), or "" if it cannot be read.
func (c *client) name(ctx context.Context, path string) string {
	var o struct {
		Name string `json:"name"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &o); err != nil {
		return ""
	}
	return o.Name
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return home + "/" + rest
		}
	}
	return p
}
