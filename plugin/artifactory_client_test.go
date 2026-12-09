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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/vault/sdk/logical"
	"github.com/jfrog/jfrog-client-go/artifactory"
	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const envVarRunArtAccTests = "ARTIFACTORY_ACC"

func TestNewClientFail(t *testing.T) {
	t.Parallel()
	t.Run("no_config", func(t *testing.T) {

		c, err := NewClient(nil)
		assert.Error(t, err, "nil config should thrown an error when retrieving Artifactory client")
		assert.Nil(t, c)
	})

	t.Run("empty_config", func(t *testing.T) {
		config := &ConfigStorageEntry{}
		c, err := NewClient(config)
		assert.Error(t, err, "NewClient should return an error if config is missing auth")
		assert.Nil(t, c, "NewClient should return nil client on error")
	})
}

func TestArtAccNewClient(t *testing.T) {
	t.Parallel()
	if os.Getenv(envVarRunArtAccTests) == "" {
		t.Skip("skipping Artifactory acceptance test (ARTIFACTORY_ACC env var not set)")
	}

	baseUrl := os.Getenv("ARTIFACTORY_URL")
	bearerToken := os.Getenv("ARTIFACTORY_BEARER_TOKEN")
	username := os.Getenv("ARTIFACTORY_USER")
	password := os.Getenv("ARTIFACTORY_PASSWORD")

	require := require.New(t)
	require.NotEmpty(baseUrl)
	require.NotEmpty(bearerToken)
	require.NotEmpty(username)
	require.NotEmpty(password)
	require.True(strings.HasSuffix(baseUrl, "/"))

	tests := []struct {
		name   string
		config *ConfigStorageEntry
	}{
		{
			name: "bearer_token",
			config: &ConfigStorageEntry{
				BaseURL:     baseUrl,
				BearerToken: bearerToken,
			},
		},
		{
			name: "user_pass",
			config: &ConfigStorageEntry{
				BaseURL:  baseUrl,
				Username: username,
				Password: password,
			},
		},
	}

	for _, test := range tests {
		test := test // capture range var
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c, err := NewClient(test.config)
			assert.NoError(t, err)
			assert.NotNil(t, c)
			assert.True(t, c.Valid())
			ac, ok := c.(*artifactoryClient)
			require.True(ok)

			// call an api endpoint to verify working auth
			users, err := ac.client.GetAllUsers()
			require.NoError(err)
			require.NotNil(users)
		})
	}
}

func TestValid(t *testing.T) {

	tests := []struct {
		name     string
		client   *artifactoryClient
		asserter assert.BoolAssertionFunc
	}{
		{
			name: "valid",
			client: &artifactoryClient{
				expiration: time.Now().Add(clientTTL),
			},
			asserter: assert.True,
		},
		{
			name: "expired ttl",
			client: &artifactoryClient{
				expiration: time.Now().Add(-1 * time.Minute),
			},
			asserter: assert.False,
		},
	}

	for _, test := range tests {
		test := test // capture range var
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			test.asserter(t, test.client.Valid())
		})
	}
}

func TestCreateOrUpdatePermissionTargetConflictBody(t *testing.T) {
	t.Parallel()

	const conflictBody = `{"errors":[{"status":409,"message":"some artifactory conflict detail"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/api/v2/security/permissions/pt-name") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(conflictBody))
	}))
	t.Cleanup(server.Close)

	c, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "token"})
	require.NoError(t, err)

	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}
	pt := &PermissionTarget{Repo: &Permission{Repositories: []string{"repo"}, Operations: []string{"read"}}}

	err = c.CreateOrUpdatePermissionTarget(role, pt, "pt-name")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pt-name")
	assert.Contains(t, err.Error(), "409")
	assert.Contains(t, err.Error(), "some artifactory conflict detail")
}

// newAccessGroupServer returns a test server that answers one Access API group call with the given status.
// It fails the test if the plugin calls any other path, such as the deprecated api/security/groups.
func newAccessGroupServer(t *testing.T, method, path string, status int, respBody string, check func(*http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method || r.URL.EscapedPath() != path {
			t.Errorf("unexpected request %s %s, want %s %s", r.Method, r.URL.EscapedPath(), method, path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if check != nil {
			check(r)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCreateOrReplaceGroupAccessAPI(t *testing.T) {
	t.Parallel()

	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "created", status: http.StatusCreated, body: `{"name":"x"}`},
		{name: "already exists", status: http.StatusConflict, body: `{"errors":[{"code":"CONFLICT"}]}`},
		{name: "bad request", status: http.StatusBadRequest, body: `bad input`, wantErr: "HTTP 400: bad input"},
		// jfrog-client-go retries 5xx and returns its own error, so only the group name is checked.
		{name: "server error", status: http.StatusInternalServerError, body: `boom`, wantErr: "error creating group"},
	}

	for _, test := range tests {
		test := test // capture range var
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := newAccessGroupServer(t, http.MethodPost, "/access/api/v2/groups", test.status, test.body, func(r *http.Request) {
				assert.Equal(t, "Bearer token", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				var got map[string]interface{}
				require.NoError(t, json.Unmarshal(raw, &got))
				assert.Equal(t, groupName(role), got["name"])
				assert.Equal(t, "vault plugin group for role", got["description"])
				assert.Equal(t, false, got["auto_join"])
				assert.Equal(t, false, got["admin_privileges"])
			})

			c, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "token"})
			require.NoError(t, err)

			err = c.CreateOrReplaceGroup(role)
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), groupName(role))
			assert.Contains(t, err.Error(), test.wantErr)
		})
	}
}

func TestDeleteGroupAccessAPI(t *testing.T) {
	t.Parallel()

	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "deleted", status: http.StatusNoContent},
		{name: "not found", status: http.StatusNotFound, body: `{"errors":[{"code":"NOT_FOUND"}]}`},
		{name: "forbidden", status: http.StatusForbidden, body: `denied`, wantErr: "HTTP 403: denied"},
	}

	for _, test := range tests {
		test := test // capture range var
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := newAccessGroupServer(t, http.MethodDelete, "/access/api/v2/groups/"+groupName(role), test.status, test.body, func(r *http.Request) {
				assert.Equal(t, "Bearer token", r.Header.Get("Authorization"))
			})

			c, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "token"})
			require.NoError(t, err)

			err = c.DeleteGroup(role)
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), groupName(role))
			assert.Contains(t, err.Error(), test.wantErr)
		})
	}
}

type mockArtifactoryClient struct{}

var _ Client = &mockArtifactoryClient{}

func (ac *mockArtifactoryClient) Valid() bool {
	return true
}

func (ac *mockArtifactoryClient) CreateOrReplaceGroup(role *RoleStorageEntry) error {
	return nil
}

func (ac *mockArtifactoryClient) DeleteGroup(role *RoleStorageEntry) error {
	return nil
}
func (ac *mockArtifactoryClient) CreateOrUpdatePermissionTarget(role *RoleStorageEntry, pt *PermissionTarget, ptName string) error {
	return nil
}
func (ac *mockArtifactoryClient) DeletePermissionTarget(ptName string) error {
	return nil
}
func (ac *mockArtifactoryClient) CreateToken(tokenReq TokenCreateEntry, role *RoleStorageEntry) (auth.CreateTokenResponseData, error) {
	return auth.CreateTokenResponseData{}, nil
}

// getAccClient returns the underlying artifactory services manager for full access to the Artifactory API.
// This is used in integration tests to validate permission targets and groups.
func mustGetAccClient(ctx context.Context, t *testing.T, req *logical.Request, b logical.Backend) artifactory.ArtifactoryServicesManager {
	t.Helper()

	backend, ok := b.(*ArtifactoryBackend)
	require.True(t, ok, "invalid backend implementation")

	ac, err := backend.getClient(ctx, req.Storage)
	require.NoError(t, err, "Artifactory client error: %s", err)

	// get the actual Jfrog Client
	acImpl, ok := ac.(*artifactoryClient)
	require.True(t, ok, "invalid artifactory client implementation")

	return acImpl.client
}
