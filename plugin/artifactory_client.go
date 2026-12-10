// Copyright  2024 Splunk, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package artifactorysecrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	accessservices "github.com/jfrog/jfrog-client-go/access/services"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	"github.com/jfrog/jfrog-client-go/auth"
	jfrogutils "github.com/jfrog/jfrog-client-go/utils"
)

const (
	clientTTL = 30 * time.Minute

	accessGroupsAPI      = "/access/api/v2/groups"
	accessTokensAPI      = "/access/api/v1/tokens"
	permissionTargetsAPI = "/artifactory/api/v2/security/permissions"
)

type retryMode uint8

const (
	singleAttempt retryMode = iota
	retryTransientFailures
)

type Client interface {
	CreateOrReplaceGroup(role *RoleStorageEntry) error
	DeleteGroup(role *RoleStorageEntry) error
	CreateOrUpdatePermissionTarget(role *RoleStorageEntry, pt *PermissionTarget, ptName string) error
	DeletePermissionTarget(ptName string) error
	CreateToken(tokenReq TokenCreateEntry, role *RoleStorageEntry) (auth.CreateTokenResponseData, error)
	Valid() bool
}

type artifactoryClient struct {
	retryClient   *retryablehttp.Client
	baseURL       string
	authorization string
	userAgent     string
	expiration    time.Time
}

var _ Client = &artifactoryClient{}

func NewClient(config *ConfigStorageEntry) (Client, error) {
	if config == nil {
		return nil, fmt.Errorf("artifactory backend configuration has not been set up")
	}

	var authorization string
	switch {
	case config.BearerToken != "":
		authorization = "Bearer " + config.BearerToken
	case config.Username != "" && config.Password != "":
		authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte(config.Username+":"+config.Password))
	default:
		return nil, fmt.Errorf("bearer token and/or username/password not configured")
	}

	// The retry wrapper can close idle connections on failure. Keep the pool local to the mount.
	transport := http.DefaultTransport
	if pool, ok := transport.(*http.Transport); ok {
		transport = pool.Clone()
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   config.ClientTimeout,
		// Keep authenticated writes on the configured JFrog endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &artifactoryClient{
		retryClient: &retryablehttp.Client{
			HTTPClient:   httpClient,
			RetryMax:     3,
			RetryWaitMin: 100 * time.Millisecond,
			RetryWaitMax: time.Second,
			CheckRetry:   retryablehttp.DefaultRetryPolicy,
			Backoff:      retryablehttp.DefaultBackoff,
			ErrorHandler: retryablehttp.PassthroughErrorHandler,
		},
		baseURL:       trimEndpoints(config.BaseURL),
		authorization: authorization,
		userAgent:     jfrogutils.GetUserAgent(),
		expiration:    time.Now().Add(clientTTL),
	}, nil
}

func (ac *artifactoryClient) Valid() bool {
	return ac != nil && time.Now().Before(ac.expiration)
}

func (ac *artifactoryClient) sendJSON(retry retryMode, method, path string, payload any, acceptedStatus ...int) ([]byte, error) {
	var content io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("error encoding request: %w", err)
		}
		content = bytes.NewReader(encoded)
	}

	ctx := context.Background()
	if timeout := ac.retryClient.HTTPClient.Timeout; retry == retryTransientFailures && timeout > 0 {
		// All attempts, backoff, and the final body read share the same deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, method, ac.baseURL+path, content)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", ac.authorization)
	req.Header.Set("User-Agent", ac.userAgent)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := ac.doRequest(req, retry)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("HTTP %d: error reading response: %w", resp.StatusCode, err)
	}
	if !slices.Contains(acceptedStatus, resp.StatusCode) {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (ac *artifactoryClient) doRequest(req *http.Request, retry retryMode) (*http.Response, error) {
	if retry != retryTransientFailures {
		return ac.retryClient.HTTPClient.Do(req)
	}
	retryReq, err := retryablehttp.FromRequest(req)
	if err != nil {
		return nil, err
	}
	return ac.retryClient.Do(retryReq)
}

// accessGroup is the request body for POST /access/api/v2/groups.
type accessGroup struct {
	Name            string `json:"name"`
	Description     string `json:"description,omitempty"`
	AutoJoin        bool   `json:"auto_join"`
	AdminPrivileges bool   `json:"admin_privileges"`
}

// CreateOrReplaceGroup makes sure the role group exists. It creates the group with the Access API.
// If the group already exists (HTTP 409), it leaves the group unchanged.
func (ac *artifactoryClient) CreateOrReplaceGroup(role *RoleStorageEntry) error {
	name := groupName(role)
	group := accessGroup{Name: name, Description: fmt.Sprintf("vault plugin group for %s", role.Name)}
	_, err := ac.sendJSON(retryTransientFailures, http.MethodPost, accessGroupsAPI, group, http.StatusCreated, http.StatusConflict)
	if err != nil {
		return fmt.Errorf("error creating group '%s' - %w", name, err)
	}
	return nil
}

// DeleteGroup deletes the role group with the Access API. A group that does not exist (HTTP 404) is not an error.
func (ac *artifactoryClient) DeleteGroup(role *RoleStorageEntry) error {
	name := groupName(role)
	_, err := ac.sendJSON(retryTransientFailures, http.MethodDelete, accessGroupsAPI+"/"+url.PathEscape(name), nil,
		http.StatusNoContent, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return fmt.Errorf("error deleting group '%s' - %w", name, err)
	}
	return nil
}

func (ac *artifactoryClient) CreateOrUpdatePermissionTarget(role *RoleStorageEntry, pt *PermissionTarget, ptName string) error {
	params := services.PermissionTargetParams{}
	convertPermissionTarget(pt, &params, groupName(role), ptName)

	_, err := ac.sendJSON(retryTransientFailures, http.MethodPut, permissionTargetsAPI+"/"+url.PathEscape(ptName), params,
		http.StatusOK, http.StatusCreated)
	if err != nil {
		return fmt.Errorf("error updating permission target '%s' - %w", ptName, err)
	}
	return nil
}

func (ac *artifactoryClient) DeletePermissionTarget(ptName string) error {
	_, err := ac.sendJSON(retryTransientFailures, http.MethodDelete, permissionTargetsAPI+"/"+url.PathEscape(ptName), nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return fmt.Errorf("error deleting permission target '%s' - %w", ptName, err)
	}
	return nil
}

func (ac *artifactoryClient) CreateToken(tokenReq TokenCreateEntry, role *RoleStorageEntry) (auth.CreateTokenResponseData, error) {
	expiresIn := uint(tokenReq.TTL.Seconds())

	var groups []string
	if len(role.PermissionTargets) > 0 {
		groups = append(groups, groupName(role))
	}
	groups = append(groups, role.Groups...)

	params := accessservices.CreateTokenParams{
		CommonTokenParams: auth.CommonTokenParams{
			Scope:     fmt.Sprintf("applied-permissions/groups:%s", strings.Join(groups, ",")),
			ExpiresIn: &expiresIn,
			TokenType: "access_token",
			Audience:  "*@*",
		},
		Username:    tokenUsername(role.Name),
		Description: fmt.Sprintf("Generated from %s", pluginPrefix),
	}

	var token auth.CreateTokenResponseData
	// JFrog can issue the token even if the response fails.
	body, err := ac.sendJSON(singleAttempt, http.MethodPost, accessTokensAPI, params, http.StatusOK)
	if err != nil {
		return token, fmt.Errorf("error creating token - %w", err)
	}
	if err := json.Unmarshal(body, &token); err != nil {
		return token, fmt.Errorf("error decoding token response: %w", err)
	}
	return token, nil
}
