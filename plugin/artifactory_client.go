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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jfrog/jfrog-client-go/access"
	accessauth "github.com/jfrog/jfrog-client-go/access/auth"
	accessservices "github.com/jfrog/jfrog-client-go/access/services"
	"github.com/jfrog/jfrog-client-go/artifactory"
	artauth "github.com/jfrog/jfrog-client-go/artifactory/auth"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	"github.com/jfrog/jfrog-client-go/auth"
	artconfig "github.com/jfrog/jfrog-client-go/config"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

const (
	clientTTL = 30 * time.Minute

	// accessGroupsAPI is the Access REST API for groups, relative to the Access URL.
	// It replaces the deprecated Artifactory api/security/groups endpoints.
	accessGroupsAPI = "api/v2/groups"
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
	client        artifactory.ArtifactoryServicesManager
	accessClient  *access.AccessServicesManager
	accessDetails auth.ServiceDetails

	expiration time.Time
}

var _ Client = &artifactoryClient{}

func NewClient(config *ConfigStorageEntry) (Client, error) {
	if config == nil {
		return nil, fmt.Errorf("artifactory backend configuration has not been set up")
	}

	ac := &artifactoryClient{
		expiration: time.Now().Add(clientTTL),
	}

	log.SetLogger(log.NewLogger(log.INFO, io.Discard))

	artifactoryDetails := artauth.NewArtifactoryDetails()
	artifactoryDetails.SetUrl(ensureArtifactoryURL(config.BaseURL))

	// For Access microservice
	accessDetails := accessauth.NewAccessDetails()
	accessDetails.SetUrl(ensureAccessURL(config.BaseURL))

	if config.BearerToken != "" {
		artifactoryDetails.SetAccessToken(config.BearerToken)
		accessDetails.SetAccessToken(config.BearerToken)
	} else if config.Username != "" && config.Password != "" {
		artifactoryDetails.SetUser(config.Username)
		artifactoryDetails.SetPassword(config.Password)
		accessDetails.SetUser(config.Username)
		accessDetails.SetPassword(config.Password)
	} else {
		return nil, fmt.Errorf("bearer token and/or username/password not configured")
	}

	// Note: do not reuse Vault request context here as this client is cached between requests.
	artifactoryServiceConfig, err := artconfig.NewConfigBuilder().
		SetServiceDetails(artifactoryDetails).
		SetOverallRequestTimeout(config.ClientTimeout).
		// SetDryRun(false).
		SetContext(context.Background()).
		SetThreads(1).
		Build()

	if err != nil {
		return nil, fmt.Errorf("failed to build artifactory service config - %w", err)
	}

	client, err := artifactory.New(artifactoryServiceConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build artifactory client - %w", err)
	}

	ac.client = client

	accessServicesConfig, err := artconfig.NewConfigBuilder().
		SetServiceDetails(accessDetails).
		SetContext(context.Background()).
		SetThreads(1).
		Build()

	if err != nil {
		return nil, fmt.Errorf("failed to build access service config - %w", err)
	}

	accessClient, err := access.New(accessServicesConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build access client - %w", err)
	}

	ac.accessClient = accessClient
	ac.accessDetails = accessDetails
	return ac, nil
}

func (ac *artifactoryClient) Valid() bool {
	return ac != nil && time.Now().Before(ac.expiration)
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
	content, err := json.Marshal(accessGroup{
		Name:            name,
		Description:     fmt.Sprintf("vault plugin group for %s", role.Name),
		AutoJoin:        false,
		AdminPrivileges: false,
	})
	if err != nil {
		return fmt.Errorf("error encoding group '%s' - %w", name, err)
	}

	httpDetails := ac.accessDetails.CreateHttpClientDetails()
	if httpDetails.Headers == nil {
		httpDetails.Headers = map[string]string{}
	}
	httpDetails.Headers["Content-Type"] = "application/json"

	resp, body, err := ac.accessClient.Client().SendPost(ac.accessDetails.GetUrl()+accessGroupsAPI, content, &httpDetails)
	if err != nil {
		return fmt.Errorf("error creating group '%s' - %w", name, err)
	}
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusConflict:
		return nil
	default:
		return fmt.Errorf("error creating group '%s' - HTTP %d: %s", name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// DeleteGroup deletes the role group with the Access API. A group that does not exist (HTTP 404) is not an error.
func (ac *artifactoryClient) DeleteGroup(role *RoleStorageEntry) error {
	name := groupName(role)
	httpDetails := ac.accessDetails.CreateHttpClientDetails()

	resp, body, err := ac.accessClient.Client().SendDelete(ac.accessDetails.GetUrl()+accessGroupsAPI+"/"+url.PathEscape(name), nil, &httpDetails)
	if err != nil {
		return fmt.Errorf("error deleting group '%s' - %w", name, err)
	}
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("error deleting group '%s' - HTTP %d: %s", name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

func (ac *artifactoryClient) CreateOrUpdatePermissionTarget(role *RoleStorageEntry, pt *PermissionTarget, ptName string) error {
	params := services.PermissionTargetParams{}
	convertPermissionTarget(pt, &params, groupName(role), ptName)

	err := ac.client.UpdatePermissionTarget(params)
	// jfrog-client-go maps any HTTP 409 to a fixed "already exists" message and drops the response body.
	var conflictErr *services.PermissionTargetAlreadyExistsError
	if errors.As(err, &conflictErr) && conflictErr.InnerError != nil {
		return fmt.Errorf("conflict updating permission target '%s' - %w", ptName, conflictErr.InnerError)
	}
	return err
}

func (ac *artifactoryClient) DeletePermissionTarget(ptName string) error {
	params, err := ac.client.GetPermissionTarget(ptName)
	if err != nil {
		return err
	}
	if params != nil {
		return ac.client.DeletePermissionTarget(params.Name)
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

	return ac.accessClient.CreateAccessToken(params)
}
