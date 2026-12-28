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

//go:build testing

package pool

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"strings"

	commonParams "github.com/cloudbase/garm-provider-common/params"
	"github.com/cloudbase/garm/params"
	ghClient "github.com/cloudbase/garm/util/github"
)

// fakeGitea serves the runner API the way Gitea does: "page" and "limit", 30
// per page by default and 50 at most, no Link header, runners sorted by the
// time they last contacted the server.
type fakeGitea struct {
	ids     []int64 // newest contact first
	labels  []map[string]string
	lists   int
	lookups int
	// beforeList runs ahead of each list request, numbered from 1.
	beforeList func(request int)
	// status is sent instead of an answer if it isn't 0.
	lookupStatus, status int
	// proxyDown makes a proxy answer the lookups with its own 404.
	proxyDown bool
}

func (f *fakeGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.URL.Path, "/actions/runners") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if id, err := strconv.ParseInt(path.Base(r.URL.Path), 10, 64); err == nil {
		f.lookups++
		switch {
		case f.proxyDown:
			http.Error(w, "404 page not found", http.StatusNotFound)
		case f.status != 0:
			f.fail(w, f.status)
		case f.lookupStatus != 0:
			f.fail(w, f.lookupStatus)
		case !slices.Contains(f.ids, id):
			f.fail(w, http.StatusNotFound)
		case r.Method == http.MethodDelete:
			f.remove(id)
			w.WriteHeader(http.StatusNoContent)
		default:
			_ = json.NewEncoder(w).Encode(f.runner(id))
		}
		return
	}

	f.lists++
	if f.beforeList != nil {
		f.beforeList(f.lists)
	}
	if f.status != 0 {
		f.fail(w, f.status)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, 50)
	start := min((max(page, 1)-1)*limit, len(f.ids))
	runners := []map[string]any{}
	for _, id := range f.ids[start:min(start+limit, len(f.ids))] {
		runners = append(runners, f.runner(id))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"runners": runners, "total_count": len(f.ids)})
}

func (f *fakeGitea) fail(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": http.StatusText(status), "url": "", "errors": nil})
}

func (f *fakeGitea) runner(id int64) map[string]any {
	return map[string]any{"id": id, "name": fmt.Sprintf("runner-%d", id), "status": "online", "busy": true, "labels": f.labels}
}

func (f *fakeGitea) remove(id int64) {
	f.ids = slices.DeleteFunc(f.ids, func(other int64) bool { return other == id })
}

// contact moves a runner to the front, or registers it.
func (f *fakeGitea) contact(ids ...int64) {
	for _, id := range ids {
		f.remove(id)
		f.ids = slices.Insert(f.ids, 0, id)
	}
}

// setupFakeGitea creates busy runners with the IDs 1 to count, both in the
// database and on a fake Gitea that the pool manager talks to.
func (s *PoolStressTestSuite) setupFakeGitea(entityType params.ForgeEntityType, count int) *fakeGitea {
	maxRunners := uint(1000)
	_, err := s.store.UpdateEntityPool(s.adminCtx, s.entity, s.pool.ID, params.UpdatePoolParams{MaxRunners: &maxRunners})
	s.Require().NoError(err)

	fake := &fakeGitea{labels: []map[string]string{{"name": s.mgr.controllerLabel()}}}
	for i := range count {
		id := int64(i + 1)
		fake.ids = append(fake.ids, id)
		_, err := s.store.CreateInstance(s.adminCtx, s.pool.ID, params.CreateInstanceParams{
			Name:         fmt.Sprintf("runner-%d", id),
			AgentID:      id,
			Status:       commonParams.InstanceRunning,
			RunnerStatus: params.RunnerActive,
		})
		s.Require().NoError(err)
	}

	srv := httptest.NewServer(fake)
	s.T().Cleanup(srv.Close)
	entity := s.entity
	entity.EntityType = entityType
	entity.Credentials.ForgeType = params.GiteaEndpointType
	entity.Credentials.APIBaseURL = srv.URL
	s.mgr.ghcli, err = ghClient.Client(s.adminCtx, entity)
	s.Require().NoError(err)
	return fake
}

// removedRunners returns the names of the runners marked for deletion.
func (s *PoolStressTestSuite) removedRunners() []string {
	instances, err := s.store.ListPoolInstances(s.adminCtx, s.pool.ID, false)
	s.Require().NoError(err)
	removed := []string{}
	for _, instance := range instances {
		if instance.Status == commonParams.InstancePendingDelete {
			removed = append(removed, instance.Name)
		}
	}
	return removed
}

func (s *PoolStressTestSuite) TestGiteaCleanupReadsAllPages() {
	for _, entityType := range []params.ForgeEntityType{
		params.ForgeEntityTypeRepository, params.ForgeEntityTypeOrganization, params.ForgeEntityTypeInstance,
	} {
		s.Run(string(entityType), func() {
			s.SetupTest()
			fake := s.setupFakeGitea(entityType, 120)
			s.Require().NoError(s.mgr.runnerCleanup())
			s.Empty(s.removedRunners())
			s.Zero(fake.lookups, "nothing is missing")
		})
	}
}

// Runner 110 moves to a page we have read. One runner goes and another one
// comes, so the total count looks fine.
func (s *PoolStressTestSuite) TestGiteaCleanupKeepsRunnerThatChangesPages() {
	fake := s.setupFakeGitea(params.ForgeEntityTypeInstance, 120)
	fake.beforeList = func(request int) {
		switch request {
		case 2:
			fake.remove(1)
			fake.contact(121, 110)
		case 4:
			for id := int64(2); id <= 51; id++ {
				fake.contact(id)
			}
			fake.contact(121)
		}
	}
	s.Require().NoError(s.mgr.runnerCleanup())
	s.NotContains(s.removedRunners(), "runner-110")
}

func (s *PoolStressTestSuite) TestGiteaCleanupRemovesOrphanWhileOthersComeAndGo() {
	fake := s.setupFakeGitea(params.ForgeEntityTypeInstance, 120)
	fake.remove(60)
	fake.beforeList = func(request int) {
		// The total count is different on every page.
		fake.contact(int64(1000+request), int64(120-request))
	}
	s.Require().NoError(s.mgr.runnerCleanup())
	s.Equal([]string{"runner-60"}, s.removedRunners())
}

func (s *PoolStressTestSuite) TestGiteaCleanupKeepsRunnersIfUnsure() {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		s.Run(fmt.Sprintf("lookup fails with %d", status), func() {
			s.SetupTest()
			fake := s.setupFakeGitea(params.ForgeEntityTypeRepository, 3)
			fake.remove(2)
			fake.lookupStatus = status
			s.Require().NoError(s.mgr.runnerCleanup())
			s.Empty(s.removedRunners())

			fake.lookupStatus = 0
			s.Require().NoError(s.mgr.runnerCleanup())
			s.Equal([]string{"runner-2"}, s.removedRunners())
		})
	}

	s.Run("access is lost and everything is 404", func() {
		s.SetupTest()
		fake := s.setupFakeGitea(params.ForgeEntityTypeRepository, 60)
		fake.beforeList = func(request int) {
			switch request {
			case 1:
				fake.ids = fake.ids[:5]
			case 2:
				fake.status = http.StatusNotFound
			}
		}
		s.Require().NoError(s.mgr.runnerCleanup())
		s.Equal(55, fake.lookups)
		s.Empty(s.removedRunners())
	})

	s.Run("a proxy answers the lookups with 404", func() {
		s.SetupTest()
		fake := s.setupFakeGitea(params.ForgeEntityTypeRepository, 3)
		fake.remove(2)
		fake.proxyDown = true
		s.Require().NoError(s.mgr.runnerCleanup())
		s.Empty(s.removedRunners())
	})

	s.Run("a page fails", func() {
		s.SetupTest()
		fake := s.setupFakeGitea(params.ForgeEntityTypeInstance, 120)
		fake.beforeList = func(request int) {
			if request == 2 {
				fake.status = http.StatusInternalServerError
			}
		}
		s.Require().Error(s.mgr.runnerCleanup())
		s.Empty(s.removedRunners())
	})
}

// A runner that never reported its ID can still be looked up if it has a job.
func (s *PoolStressTestSuite) TestGiteaCleanupLooksUpRunnerOfJob() {
	fake := s.setupFakeGitea(params.ForgeEntityTypeRepository, 0)
	for _, name := range []string{"runner-1", "runner-2", "no-job"} {
		_, err := s.store.CreateInstance(s.adminCtx, s.pool.ID, params.CreateInstanceParams{
			Name: name, Status: commonParams.InstanceRunning, RunnerStatus: params.RunnerIdle,
		})
		s.Require().NoError(err)
	}
	for i := range int64(2) {
		job := s.makeWorkflowJob(100+i, "in_progress", "in_progress", fmt.Sprintf("runner-%d", i+1), []string{"self-hosted"})
		job.WorkflowJob.RunnerID = i + 1
		s.Require().NoError(s.mgr.HandleWorkflowJob(job))
	}

	// Runner 1 exists, but changed pages: not on the list, found by its ID.
	fake.beforeList = func(request int) {
		if request == 1 {
			fake.ids = nil
			return
		}
		fake.ids = []int64{1}
	}
	listed, err := s.mgr.GetGithubRunners()
	s.Require().NoError(err)
	fake.ids = []int64{1}
	instances, err := s.store.ListEntityInstances(s.adminCtx, s.entity)
	s.Require().NoError(err)
	s.Require().NoError(s.mgr.cleanupOrphanedProviderRunners(instances, listed))
	s.ElementsMatch([]string{"runner-2", "no-job"}, s.removedRunners())
}
