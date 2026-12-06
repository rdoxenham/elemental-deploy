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

package oci

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/spec"
)

// sessionRefreshInterval: a session token lasts an hour; refreshing every 10 minutes leaves
// room for a failed attempt or two.
const sessionRefreshInterval = 10 * time.Minute

// Session token operations; tests replace them.
var (
	tokenExpiry  = readTokenExpiry
	refreshToken = refreshSessionToken
)

// KeepSession: with a session token profile, checks that the session is valid (an expired one
// fails the run before anything is created), then refreshes it in the background until stop,
// so that a run longer than the token's hour (an image build and import) does not fail
// halfway. The SDK, and the OCI Terraform provider built on it, read the token file for every
// request, so they use the refreshed token. Tokens can be refreshed up to 24 hours after the
// browser login. API key profiles need nothing.
func (provider) KeepSession(ctx context.Context, s *spec.Spec, logger log.Logger) (func(), error) {
	profile := profileName(s.Cloud.Profile)
	if AuthMethod(profile) != AuthSecurityToken {
		return func() {}, nil
	}
	login := fmt.Sprintf("log in again with\n  oci session authenticate --profile-name %s --region %s", profile, s.Cloud.Region)
	expiry, err := tokenExpiry(profile)
	if err != nil {
		return nil, fmt.Errorf("the OCI session of profile %s cannot be read (%v): %s", profile, err, login)
	}
	if time.Now().After(expiry) {
		return nil, fmt.Errorf("the OCI session of profile %s expired at %s: %s", profile, expiry.Local().Format(time.Kitchen), login)
	}
	refresh := func() {
		if err := refreshToken(ctx, profile, s.Cloud.Region); err != nil {
			logger.Warn("Could not refresh the OCI session of profile %s (%v): it expires within the hour unless refreshed "+
				"(oci session refresh, or oci session authenticate after 24 hours)", profile, err)
			return
		}
		logger.Debug("Refreshed the OCI session of profile %s", profile)
	}
	// A fresh hour for the run, then every interval.
	refresh()
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(sessionRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
	return func() { cancel(); wg.Wait() }, nil
}

// tokenFile is the session token file of a profile.
func tokenFile(profile string) (string, error) {
	path := profileValue(profile, "security_token_file")
	if path == "" {
		return "", fmt.Errorf("profile %s of %s has no security_token_file", profile, configFile())
	}
	return expandHome(path), nil
}

// readTokenExpiry reads the expiry of a profile's session token, a JWT.
func readTokenExpiry(profile string) (time.Time, error) {
	path, err := tokenFile(profile)
	if err != nil {
		return time.Time{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	return jwtExpiry(strings.TrimSpace(string(data)))
}

func jwtExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("the session token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, fmt.Errorf("the session token: %w", err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, errors.New("the session token has no expiry")
	}
	return time.Unix(claims.Exp, 0), nil
}

// refreshSessionToken refreshes a profile's session token as "oci session refresh" does: the
// current token, signed with it and the session key, is exchanged for a new one at the
// region's authentication service, and written to the token file.
func refreshSessionToken(ctx context.Context, profile, region string) error {
	path, err := tokenFile(profile)
	if err != nil {
		return err
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"currentToken": strings.TrimSpace(string(current))})
	if err != nil {
		return err
	}
	url := "https://" + common.StringToRegion(region).Endpoint("auth") + "/v1/authentication/refresh"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	req.ContentLength = int64(len(body))
	// The signature covers the Content-Length header, which net/http only adds when sending.
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	if err := common.DefaultRequestSigner(configProvider(profile)).Sign(req); err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Token == "" {
		return errors.New("the authentication service returned no token")
	}
	// Written whole, then renamed: the SDK and Terraform read the file at any moment.
	tmp := path + ".elemental-deploy"
	if err := os.WriteFile(tmp, []byte(out.Token), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
