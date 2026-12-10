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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newJFrogTestServer(t *testing.T, method, path string, status int, body string, check func(*http.Request)) *httptest.Server {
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
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

type clientOperation struct {
	name string
	call func(Client) error
}

func testClientOperations(role *RoleStorageEntry) []clientOperation {
	pt := &PermissionTarget{Repo: &Permission{Repositories: []string{"repo"}, Operations: []string{"read"}}}

	return []clientOperation{
		{"create group", func(c Client) error { return c.CreateOrReplaceGroup(role) }},
		{"delete group", func(c Client) error { return c.DeleteGroup(role) }},
		{"write permission target", func(c Client) error {
			return c.CreateOrUpdatePermissionTarget(role, pt, "pt-name")
		}},
		{"delete permission target", func(c Client) error { return c.DeletePermissionTarget("pt-name") }},
		{"create token", func(c Client) error {
			_, err := c.CreateToken(TokenCreateEntry{TTL: time.Minute}, role)
			return err
		}},
	}
}

func serveClientOperation(w http.ResponseWriter, r *http.Request, role *RoleStorageEntry) {
	switch r.Method + " " + r.URL.Path {
	case "POST /access/api/v2/groups":
		w.WriteHeader(http.StatusCreated)
	case "DELETE /access/api/v2/groups/" + groupName(role):
		w.WriteHeader(http.StatusNoContent)
	case "PUT /artifactory/api/v2/security/permissions/pt-name",
		"DELETE /artifactory/api/v2/security/permissions/pt-name":
		w.WriteHeader(http.StatusOK)
	case "GET /artifactory/api/v2/security/permissions/pt-name":
		_, _ = io.WriteString(w, `{"name":"pt-name"}`)
	case "POST /access/api/v1/tokens":
		_, _ = io.WriteString(w, `{"access_token":"fake-issued-token"}`)
	default:
		http.NotFound(w, r)
	}
}

func TestCachedJFrogClientConcurrent(t *testing.T) {
	const callsPerOperation = 8
	const transientDeleteFailures = 2
	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}
	var deleteAttempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && deleteAttempts.Add(1) <= transientDeleteFailures {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serveClientOperation(w, r, role)
	}))
	t.Cleanup(server.Close)

	backend, storage := getTestBackend(t, false)
	testConfigUpdate(t, backend, storage, map[string]interface{}{"base_url": server.URL, "bearer_token": "fake-token"})

	ctx := context.Background()
	cached, err := backend.(*ArtifactoryBackend).getClient(ctx, storage)
	require.NoError(t, err)

	start := make(chan struct{})
	var requests sync.WaitGroup
	operations := testClientOperations(role)
	for range callsPerOperation {
		for _, op := range operations {
			requests.Go(func() {
				<-start
				client, err := backend.(*ArtifactoryBackend).getClient(ctx, storage)
				if assert.NoError(t, err) && assert.Same(t, cached, client) {
					assert.NoError(t, op.call(client), op.name)
				}
			})
		}
	}
	close(start)
	requests.Wait()
	assert.Equal(t, int32(2*callsPerOperation+transientDeleteFailures), deleteAttempts.Load(), "DELETE attempts including retries")
}

func TestJFrogClientTimeout(t *testing.T) {
	const timeout = 100 * time.Millisecond
	const stall = 700 * time.Millisecond
	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}

	for _, op := range testClientOperations(role) {
		t.Run(op.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Errorf("read request body: %v", err)
					return
				}
				if r.URL.Path == "/access/api/v1/tokens" {
					// The token endpoint can stall after its headers arrive.
					w.WriteHeader(http.StatusOK)
					_ = http.NewResponseController(w).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(stall):
					serveClientOperation(w, r, role)
				}
			}))
			t.Cleanup(server.Close)

			client, err := NewClient(&ConfigStorageEntry{
				BaseURL: server.URL, BearerToken: "fake-token", ClientTimeout: timeout,
			})
			require.NoError(t, err)

			start := time.Now()
			err = op.call(client)
			elapsed := time.Since(start)
			assert.Less(t, elapsed, 3*timeout, "request exceeded client_timeout including scheduling allowance")
			var timeoutErr net.Error
			if assert.ErrorAs(t, err, &timeoutErr, "expected an HTTP timeout error") {
				assert.True(t, timeoutErr.Timeout(), "expected a timeout, got %v", err)
			}
		})
	}
}

func TestCreateTokenWireFormat(t *testing.T) {
	for _, test := range []struct {
		name          string
		token         string
		authorization string
		withManaged   bool
		ttl           time.Duration
		body          string
	}{
		{
			name:          "bearer takes precedence",
			token:         "fake-token",
			authorization: "Bearer fake-token",
			withManaged:   true,
			ttl:           90 * time.Second,
			body:          `{"scope":"applied-permissions/groups:vault-plugin.test-role-id,static-one,static-two","expires_in":90,"token_type":"access_token","audience":"*@*","username":"auto-vault-plugin.test-role","description":"Generated from vault-plugin"}`,
		},
		{
			name:          "basic auth and zero expiry",
			authorization: "Basic ZmFrZS11c2VyOmZha2UtcGFzcw==",
			body:          `{"scope":"applied-permissions/groups:static-one,static-two","expires_in":0,"token_type":"access_token","audience":"*@*","username":"auto-vault-plugin.test-role","description":"Generated from vault-plugin"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			const response = `{"scope":"applied-permissions/groups:static-one","access_token":"fake-issued-token","expires_in":90,"token_type":"Bearer","refreshable":true,"refresh_token":"fake-refresh-token","grant_type":"client_credentials","audience":"*@*","reference_token":"fake-reference-token","token_id":"fake-token-id"}`
			server := newJFrogTestServer(t, http.MethodPost, "/prefix/access/api/v1/tokens", http.StatusOK, response, func(r *http.Request) {
				assert.Equal(t, test.authorization, r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				if assert.NoError(t, err) {
					assert.Equal(t, test.body, string(body))
				}
			})
			client, err := NewClient(&ConfigStorageEntry{
				BaseURL: server.URL + "/prefix/artifactory/", BearerToken: test.token,
				Username: "fake-user", Password: "fake-pass",
			})
			require.NoError(t, err)

			role := &RoleStorageEntry{Name: "test-role", RoleID: "test-role-id", Groups: []string{"static-one", "static-two"}}
			if test.withManaged {
				role.PermissionTargets = []PermissionTarget{{}}
			}
			token, err := client.CreateToken(TokenCreateEntry{TTL: test.ttl}, role)
			require.NoError(t, err)

			expiresIn := uint(90)
			refreshable := true
			assert.Equal(t, auth.CreateTokenResponseData{
				CommonTokenParams: auth.CommonTokenParams{
					Scope: "applied-permissions/groups:static-one", AccessToken: "fake-issued-token",
					ExpiresIn: &expiresIn, TokenType: "Bearer", Refreshable: &refreshable,
					RefreshToken: "fake-refresh-token", GrantType: "client_credentials", Audience: "*@*",
				},
				ReferenceToken: "fake-reference-token", TokenId: "fake-token-id",
			}, token)
		})
	}
}

func TestJFrogClientReturnsFirstServerError(t *testing.T) {
	var attempts atomic.Int32
	server := newJFrogTestServer(t, http.MethodPost, "/access/api/v1/tokens", http.StatusServiceUnavailable,
		" \n please try later \t\n", func(*http.Request) { attempts.Add(1) })
	client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token"})
	require.NoError(t, err)

	_, err = client.CreateToken(TokenCreateEntry{TTL: time.Minute}, &RoleStorageEntry{Name: "role"})
	assert.EqualError(t, err, "error creating token - HTTP 503: please try later")
	assert.Equal(t, int32(1), attempts.Load())
}

func TestCreateTokenReturnsRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/access/api/v1/tokens" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, "use the canonical URL")
			return
		}
		t.Error("token request followed the redirect")
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token"})
	require.NoError(t, err)

	_, err = client.CreateToken(TokenCreateEntry{TTL: time.Minute}, &RoleStorageEntry{Name: "role"})
	require.ErrorContains(t, err, "HTTP 307: use the canonical URL")
}

func TestCreateOrUpdatePermissionTargetRetries(t *testing.T) {
	const path = "/artifactory/api/v2/security/permissions/pt-name"
	const wantBody = `{"name":"pt-name","repo":{"repositories":["repo"],"actions":{"groups":{"vault-plugin.role-id":["read"]}}}}`
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, path, r.URL.EscapedPath())
		assert.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		if assert.NoError(t, err) {
			assert.Equal(t, wantBody, string(body))
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token", ClientTimeout: time.Second})
	require.NoError(t, err)
	role := &RoleStorageEntry{Name: "role", RoleID: "role-id"}
	pt := &PermissionTarget{Repo: &Permission{Repositories: []string{"repo"}, Operations: []string{"read"}}}

	assert.NoError(t, client.CreateOrUpdatePermissionTarget(role, pt, "pt-name"))
	assert.Equal(t, int32(2), attempts.Load(), "permission target PUT attempts")
}

func TestDeletePermissionTargetAlreadyAbsent(t *testing.T) {
	server := newJFrogTestServer(t, http.MethodDelete, "/artifactory/api/v2/security/permissions/pt-name", http.StatusNotFound,
		"permission target not found", nil)
	client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token"})
	require.NoError(t, err)

	require.NoError(t, client.DeletePermissionTarget("pt-name"))
}

func TestJFrogDeleteRetries(t *testing.T) {
	role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}
	deletes := []struct {
		name string
		path string
		call func(Client) error
	}{
		{"group", "/access/api/v2/groups/" + groupName(role), func(c Client) error { return c.DeleteGroup(role) }},
		{"permission target", "/artifactory/api/v2/security/permissions/pt-name", func(c Client) error {
			return c.DeletePermissionTarget("pt-name")
		}},
	}
	tests := []struct {
		name     string
		statuses []int
		wantErr  string
	}{
		{"recovery", []int{503, 429, 404}, ""},
		{"exhaustion", []int{503, 503, 503, 503}, "HTTP 503: attempt 4"},
		{"forbidden", []int{403}, "HTTP 403: attempt 1"},
		{"not implemented", []int{501}, "HTTP 501: attempt 1"},
	}
	for _, op := range deletes {
		for _, test := range tests {
			t.Run(op.name+"/"+test.name, func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodDelete, r.Method)
					assert.Equal(t, op.path, r.URL.Path)
					assert.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
					attempt := int(attempts.Add(1))
					if attempt > len(test.statuses) {
						t.Errorf("unexpected DELETE attempt %d", attempt)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(test.statuses[attempt-1])
					_, _ = fmt.Fprintf(w, " \n attempt %d \n ", attempt)
				}))
				t.Cleanup(server.Close)
				client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token", ClientTimeout: time.Second})
				require.NoError(t, err)

				err = op.call(client)
				if test.wantErr == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, test.wantErr)
				}
				assert.Equal(t, len(test.statuses), int(attempts.Load()), "DELETE attempts")
			})
		}
	}
}

func TestJFrogRetryDeadline(t *testing.T) {
	t.Run("delete cancels backoff", func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(server.Close)
		client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token", ClientTimeout: timeout})
		require.NoError(t, err)

		start := time.Now()
		err = client.DeletePermissionTarget("pt-name")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 3*timeout)
		assert.Equal(t, int32(1), attempts.Load(), "DELETE attempts")
	})

	t.Run("put covers the final response body", func(t *testing.T) {
		const timeout = 400 * time.Millisecond
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPut, r.Method)
			if _, err := io.Copy(io.Discard, r.Body); !assert.NoError(t, err) {
				return
			}
			if attempts.Add(1) == 1 {
				time.Sleep(timeout / 2)
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		client, err := NewClient(&ConfigStorageEntry{BaseURL: server.URL, BearerToken: "fake-token", ClientTimeout: timeout})
		require.NoError(t, err)
		role := &RoleStorageEntry{Name: "role", RoleID: roleID("role")}
		pt := &PermissionTarget{Repo: &Permission{Repositories: []string{"repo"}, Operations: []string{"read"}}}

		start := time.Now()
		err = client.CreateOrUpdatePermissionTarget(role, pt, "pt-name")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), timeout+timeout/3)
		assert.Equal(t, int32(2), attempts.Load(), "permission target PUT attempts")
	})
}
