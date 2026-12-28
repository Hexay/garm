// Copyright 2026 Cloudbase Solutions SRL
//
//    Licensed under the Apache License, Version 2.0 (the "License"); you may
//    not use this file except in compliance with the License. You may obtain
//    a copy of the License at
//
//         http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
//    WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
//    License for the specific language governing permissions and limitations
//    under the License.

package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v84/github"
	"github.com/stretchr/testify/require"

	runnerErrors "github.com/cloudbase/garm-provider-common/errors"
	"github.com/cloudbase/garm/params"
)

// newGiteaTestClient returns a client for a Gitea entity of the given
// type, backed by a server that answers every request with the given status
// and body. The path of the last request is stored in gotPath.
func newGiteaTestClient(t *testing.T, entityType params.ForgeEntityType, status int, body string, gotPath *string) *githubClient {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotPath = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	ghClient, err := withGiteaURLs(github.NewClient(srv.Client()), srv.URL)
	require.NoError(t, err)

	return &githubClient{
		ActionsService: ghClient.Actions,
		org:            ghClient.Organizations,
		repo:           ghClient.Repositories,
		cli:            ghClient,
		entity: params.ForgeEntity{
			EntityType: entityType,
			Owner:      "test-org",
			Name:       "test-repo",
			Credentials: params.ForgeCredentials{
				ForgeType: params.GiteaEndpointType,
			},
		},
	}
}

func TestCreateGiteaEntityHook(t *testing.T) {
	hook := &github.Hook{
		Active: github.Ptr(true),
		Events: []string{"workflow_job"},
		Config: &github.HookConfig{
			ContentType: github.Ptr("json"),
			URL:         github.Ptr("https://garm.example.com/webhooks"),
		},
	}

	tests := []struct {
		name       string
		entityType params.ForgeEntityType
		path       string
	}{
		{name: "repository", entityType: params.ForgeEntityTypeRepository, path: "POST /api/v1/repos/test-org/test-repo/hooks"},
		{name: "organization", entityType: params.ForgeEntityTypeOrganization, path: "POST /api/v1/orgs/test-org/hooks"},
		{name: "instance", entityType: params.ForgeEntityTypeInstance, path: "POST /api/v1/admin/hooks"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			g := newGiteaTestClient(t, tt.entityType, http.StatusCreated, `{"id": 42, "active": true}`, &gotPath)

			ret, err := g.CreateEntityHook(context.Background(), hook)
			require.NoError(t, err)
			require.Equal(t, tt.path, gotPath)
			require.Equal(t, int64(42), ret.GetID())
			require.True(t, ret.GetActive())
		})
	}
}

func TestCreateGiteaEntityHookMapsStatuses(t *testing.T) {
	tests := []struct {
		name   string
		status int
		target error
	}{
		{name: "not found", status: http.StatusNotFound, target: runnerErrors.ErrNotFound},
		{name: "unauthorized", status: http.StatusUnauthorized, target: runnerErrors.ErrUnauthorized},
		{name: "forbidden", status: http.StatusForbidden, target: runnerErrors.ErrForbidden},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, target: runnerErrors.ErrBadRequest},
	}

	for _, entityType := range []params.ForgeEntityType{
		params.ForgeEntityTypeRepository,
		params.ForgeEntityTypeOrganization,
		params.ForgeEntityTypeInstance,
	} {
		for _, tt := range tests {
			t.Run(string(entityType)+" "+tt.name, func(t *testing.T) {
				var gotPath string
				g := newGiteaTestClient(t, entityType, tt.status, `{"message": "boom"}`, &gotPath)

				ret, err := g.CreateEntityHook(context.Background(), &github.Hook{})
				require.ErrorIs(t, err, tt.target)
				require.Nil(t, ret)
			})
		}
	}
}

func TestGetEntityRunnerOnGitea(t *testing.T) {
	tests := []struct {
		name       string
		entityType params.ForgeEntityType
		path       string
	}{
		{name: "repository", entityType: params.ForgeEntityTypeRepository, path: "GET /api/v1/repos/test-org/test-repo/actions/runners/42"},
		{name: "organization", entityType: params.ForgeEntityTypeOrganization, path: "GET /api/v1/orgs/test-org/actions/runners/42"},
		{name: "instance", entityType: params.ForgeEntityTypeInstance, path: "GET /api/v1/admin/actions/runners/42"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			g := newGiteaTestClient(t, tt.entityType, http.StatusOK, `{"id": 42, "status": "online", "busy": true}`, &gotPath)

			runner, err := g.GetEntityRunner(context.Background(), 42)
			require.NoError(t, err)
			require.Equal(t, tt.path, gotPath)
			require.True(t, runner.GetBusy())

			g = newGiteaTestClient(t, tt.entityType, http.StatusNotFound, `{"message": "Runner not found"}`, &gotPath)
			_, err = g.GetEntityRunner(context.Background(), 42)
			require.ErrorIs(t, err, runnerErrors.ErrNotFound)
		})
	}
}

func TestGetGiteaInstanceHook(t *testing.T) {
	var gotPath string
	g := newGiteaTestClient(t, params.ForgeEntityTypeInstance, http.StatusOK, `{"id": 42}`, &gotPath)

	ret, err := g.GetEntityHook(context.Background(), 42)
	require.NoError(t, err)
	require.Equal(t, "GET /api/v1/admin/hooks/42", gotPath)
	require.Equal(t, int64(42), ret.GetID())
}

// GetEntityRunner may only report "not found" if the forge itself says so.
func TestGetEntityRunnerNotFound(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		notFound bool
	}{
		{name: "gitea", status: http.StatusNotFound, body: `{"errors": null, "message": "Runner not found", "url": "https://gitea.example.com/api/swagger"}`, notFound: true},
		{name: "gitea with error texts", status: http.StatusNotFound, body: `{"errors": ["no such runner"], "message": "not found", "url": ""}`, notFound: true},
		{name: "github", status: http.StatusNotFound, body: `{"message": "Not Found", "documentation_url": "https://docs.github.com/rest", "status": "404"}`, notFound: true},
		{name: "proxy with a page", status: http.StatusNotFound, body: `<html><title>404 Not Found</title></html>`},
		{name: "proxy with text", status: http.StatusNotFound, body: "404 page not found\n"},
		{name: "empty body", status: http.StatusNotFound},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"message": "does not exist"}`},
		{name: "server error", status: http.StatusInternalServerError, body: `{"message": "relation does not exist"}`},
		{name: "bad gateway", status: http.StatusBadGateway, body: "does not exist"},
	}
	for _, tt := range tests {
		for _, entityType := range []params.ForgeEntityType{params.ForgeEntityTypeRepository, params.ForgeEntityTypeInstance} {
			t.Run(string(entityType)+" "+tt.name, func(t *testing.T) {
				var gotPath string
				g := newGiteaTestClient(t, entityType, tt.status, tt.body, &gotPath)
				_, err := g.GetEntityRunner(context.Background(), 42)
				require.Error(t, err)
				require.Equal(t, tt.notFound, errors.Is(err, runnerErrors.ErrNotFound))
			})
		}
	}
}

func TestListGiteaRunnersPage(t *testing.T) {
	tests := []struct {
		name       string
		entityType params.ForgeEntityType
		page       int
		body       string
		request    string
		nextPage   int
		fails      bool
	}{
		{name: "repository", entityType: params.ForgeEntityTypeRepository, body: `{"runners": [{"id": 1}, {"id": 2}], "total_count": 5}`, request: "/api/v1/repos/test-org/test-repo/actions/runners?page=1&limit=100", nextPage: 2},
		{name: "organization", entityType: params.ForgeEntityTypeOrganization, page: 2, body: `{"runners": [{"id": 1}, {"id": 2}], "total_count": 5}`, request: "/api/v1/orgs/test-org/actions/runners?page=2&limit=100", nextPage: 3},
		{name: "last page", entityType: params.ForgeEntityTypeInstance, page: 2, body: `{"runners": [{"id": 1}, {"id": 2}], "total_count": 4}`, request: "/api/v1/admin/actions/runners?page=2&limit=100"},
		{name: "past the last page", entityType: params.ForgeEntityTypeInstance, page: 4, body: `{"runners": [], "total_count": 5}`, request: "/api/v1/admin/actions/runners?page=4&limit=100"},
		{name: "no runners", entityType: params.ForgeEntityTypeInstance, body: `{"runners": [], "total_count": 0}`, request: "/api/v1/admin/actions/runners?page=1&limit=100"},
		{name: "endless", entityType: params.ForgeEntityTypeInstance, page: giteaMaxRunnerPages, body: `{"runners": [{"id": 1}], "total_count": 999999}`, fails: true},
		{name: "no total count", entityType: params.ForgeEntityTypeInstance, body: `{"runners": [{"id": 1}]}`, fails: true},
		{name: "not a list", entityType: params.ForgeEntityTypeInstance, body: `{}`, fails: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var request string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request = r.URL.String()
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			var gotPath string
			g := newGiteaTestClient(t, tt.entityType, http.StatusOK, "", &gotPath)
			_, err := withGiteaURLs(g.cli, srv.URL)
			require.NoError(t, err)

			_, resp, err := g.ListEntityRunners(context.Background(), &github.ListRunnersOptions{
				ListOptions: github.ListOptions{Page: tt.page, PerPage: 100},
			})
			if tt.fails {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.request, request)
			require.Equal(t, tt.nextPage, resp.NextPage)
		})
	}
}
