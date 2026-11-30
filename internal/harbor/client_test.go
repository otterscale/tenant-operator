/*
Copyright 2026 The OtterScale Authors.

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

package harbor

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	projectsPath = "/api/v2.0/projects"
	membersPath  = "/api/v2.0/projects/test-project/members"
)

// --- EnsureProject tests ---

func TestEnsureProject_AlreadyExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == projectsPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	if err := c.EnsureProject(context.Background(), "test-project"); err != nil {
		t.Fatalf("EnsureProject returned error: %v", err)
	}
}

func TestEnsureProject_Created(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == projectsPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == projectsPath {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			if body["project_name"] != "test-project" {
				t.Errorf("expected project_name=test-project, got %v", body["project_name"])
			}
			if body["public"] != false {
				t.Errorf("expected public=false, got %v", body["public"])
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	if err := c.EnsureProject(context.Background(), "test-project"); err != nil {
		t.Fatalf("EnsureProject returned error: %v", err)
	}
}

func TestEnsureProject_ConflictIsIdempotent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == projectsPath {
			w.WriteHeader(http.StatusConflict)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	if err := c.EnsureProject(context.Background(), "test-project"); err != nil {
		t.Fatalf("EnsureProject should treat 409 as success, got error: %v", err)
	}
}

func TestEnsureProject_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	if err := c.EnsureProject(context.Background(), "test-project"); err == nil {
		t.Fatal("EnsureProject should return error on 500")
	}
}

// --- ReconcileProjectMembers tests ---

func TestReconcileProjectMembers_AddsNewMembers(t *testing.T) {
	var addedMembers []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("failed to decode body: %v", err)
			}
			addedMembers = append(addedMembers, body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
		{Username: "bob", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	if len(addedMembers) != 2 {
		t.Fatalf("expected 2 members added, got %d", len(addedMembers))
	}
}

func TestReconcileProjectMembers_UpdatesRole(t *testing.T) {
	updatedRoleID := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]existingMember{
				{ID: 10, RoleID: RoleGuest, Username: "alice"},
			})
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == membersPath+"/10" {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("failed to decode body: %v", err)
			}
			updatedRoleID = int(body["role_id"].(float64))
			w.WriteHeader(http.StatusOK)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	if updatedRoleID != RoleProjectAdmin {
		t.Errorf("expected role updated to %d, got %d", RoleProjectAdmin, updatedRoleID)
	}
}

func TestReconcileProjectMembers_RemovesStaleMember(t *testing.T) {
	deleted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]existingMember{
				{ID: 10, RoleID: RoleProjectAdmin, Username: "alice"},
				{ID: 20, RoleID: RoleDeveloper, Username: "removed-user"},
			})
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path == membersPath+"/20" {
			deleted = true
			w.WriteHeader(http.StatusOK)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	if !deleted {
		t.Error("expected stale member to be deleted")
	}
}

func TestReconcileProjectMembers_NoChanges(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]existingMember{
				{ID: 10, RoleID: RoleProjectAdmin, Username: "alice"},
			})
			return
		}
		t.Errorf("unexpected request: %s %s (no mutations expected)", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
}

func TestReconcileProjectMembers_AddConflictIsIdempotent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			w.WriteHeader(http.StatusConflict)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers should treat 409 as success, got: %v", err)
	}
}

func TestReconcileProjectMembers_SkipsMissingUser(t *testing.T) {
	var addedUsernames []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			var body struct {
				MemberUser struct {
					Username string `json:"username"`
				} `json:"member_user"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("failed to decode body: %v", err)
			}
			if body.MemberUser.Username == "ghost" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"errors":[{"code":"NOT_FOUND","message":"ghost not found"}]}`))
				return
			}
			addedUsernames = append(addedUsernames, body.MemberUser.Username)
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	missing, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Username: "alice", RoleID: RoleProjectAdmin},
		{Username: "ghost", RoleID: RoleDeveloper},
		{Username: "bob", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers should skip 404, got error: %v", err)
	}
	if len(missing) != 1 || missing[0] != "ghost" {
		t.Errorf("expected missing=[ghost], got %v", missing)
	}
	if len(addedUsernames) != 2 {
		t.Errorf("expected alice and bob added, got %v", addedUsernames)
	}
}

// Harbor v2.15.4's paging of the member list, from the page_size parameter in
// api/v2.0/swagger.yaml.
const (
	harborMemberPageSizeDefault = 10
	harborMemberPageSizeMax     = 100
)

// fakeHarborMembers serves a project's member API the way Harbor v2.15.4 does,
// holding the members as state so a test checks the outcome rather than the
// requests. Sources, all at v2.15.4: api/v2.0/swagger.yaml (page defaults to 1,
// page_size as above), src/pkg/member/dao/dao.go (members ordered by
// entity_name only) and src/controller/member/controller.go (adding a member
// that is already there is ErrDuplicateProjectMember, a ConflictError: 409).
//
// Requests outside what the client is meant to send, such as a page larger than
// Harbor serves or a member id it never listed, fail the test instead of
// getting a made-up answer.
type fakeHarborMembers struct {
	t       *testing.T
	members []existingMember
	nextID  int
	// listPages counts member list requests, so a test can tell the pages were
	// actually walked.
	listPages int
	// adds counts add requests, so a test can tell a member already there was
	// not added again: Harbor's 409 for that is taken as success.
	adds int
}

func newFakeHarborMembers(t *testing.T, members ...existingMember) *fakeHarborMembers {
	t.Helper()
	return &fakeHarborMembers{t: t, members: slices.Clone(members), nextID: 1000}
}

// fakeHarborMemberUsers returns n user members named user-001 … with the given
// role and ids 1…n.
func fakeHarborMemberUsers(n, roleID int) []existingMember {
	members := make([]existingMember, 0, n)
	for i := 1; i <= n; i++ {
		members = append(members, existingMember{
			ID: i, RoleID: roleID, Username: fmt.Sprintf("user-%03d", i),
		})
	}
	return members
}

func (f *fakeHarborMembers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == membersPath:
		f.list(w, r)
	case r.Method == http.MethodPost && r.URL.Path == membersPath:
		f.add(w, r)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, membersPath+"/"):
		f.update(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, membersPath+"/"):
		f.remove(w, r)
	default:
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeHarborMembers) list(w http.ResponseWriter, r *http.Request) {
	f.listPages++
	page, pageSize := 1, harborMemberPageSizeDefault
	if v := r.URL.Query().Get("page"); v != "" {
		page, _ = strconv.Atoi(v)
	}
	if v := r.URL.Query().Get("page_size"); v != "" {
		pageSize, _ = strconv.Atoi(v)
	}
	if page < 1 || pageSize < 1 || pageSize > harborMemberPageSizeMax {
		f.t.Errorf("listed page %d of size %d; Harbor serves pages from 1, of 1 to %d members",
			page, pageSize, harborMemberPageSizeMax)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	sorted := slices.Clone(f.members)
	slices.SortStableFunc(sorted, func(a, b existingMember) int {
		return cmp.Compare(a.Username, b.Username)
	})
	start := min((page-1)*pageSize, len(sorted))
	end := min(start+pageSize, len(sorted))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", strconv.Itoa(len(sorted)))
	_ = json.NewEncoder(w).Encode(sorted[start:end])
}

func (f *fakeHarborMembers) add(w http.ResponseWriter, r *http.Request) {
	f.adds++
	var body struct {
		RoleID     int `json:"role_id"`
		MemberUser struct {
			Username string `json:"username"`
		} `json:"member_user"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("decoding member body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name := body.MemberUser.Username
	if slices.ContainsFunc(f.members, func(m existingMember) bool { return m.Username == name }) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	f.nextID++
	f.members = append(f.members, existingMember{ID: f.nextID, RoleID: body.RoleID, Username: name})
	w.WriteHeader(http.StatusCreated)
}

// memberIndex finds the member a per-member request addresses. The client only
// addresses members it listed, so an unknown id fails the test.
func (f *fakeHarborMembers) memberIndex(w http.ResponseWriter, r *http.Request) int {
	id, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, membersPath+"/"))
	if err == nil {
		if i := slices.IndexFunc(f.members, func(m existingMember) bool { return m.ID == id }); i >= 0 {
			return i
		}
	}
	f.t.Errorf("%s %s addresses no listed member", r.Method, r.URL.Path)
	w.WriteHeader(http.StatusBadRequest)
	return -1
}

func (f *fakeHarborMembers) update(w http.ResponseWriter, r *http.Request) {
	i := f.memberIndex(w, r)
	if i < 0 {
		return
	}
	var body struct {
		RoleID int `json:"role_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("decoding role body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.members[i].RoleID = body.RoleID
	w.WriteHeader(http.StatusOK)
}

func (f *fakeHarborMembers) remove(w http.ResponseWriter, r *http.Request) {
	i := f.memberIndex(w, r)
	if i < 0 {
		return
	}
	f.members = slices.Delete(f.members, i, i+1)
	w.WriteHeader(http.StatusOK)
}

// roles returns each member's role keyed by name.
func (f *fakeHarborMembers) roles() map[string]int {
	roles := make(map[string]int, len(f.members))
	for _, m := range f.members {
		roles[m.Username] = m.RoleID
	}
	return roles
}

// Harbor pages the member list. Members past the first page must still count as
// present: otherwise they are added again, the ones removed from the workspace
// stay, and re-roling them hits a 409 that leaves the old role.
func TestReconcileProjectMembers_ReadsEveryPage(t *testing.T) {
	// 250 members span three pages even at Harbor's maximum page size.
	fake := newFakeHarborMembers(t, fakeHarborMemberUsers(250, RoleDeveloper)...)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	// Keep everyone but the last and make the second-to-last a guest: both sort
	// past every page boundary.
	desired := make([]ProjectMember, 0, 249)
	want := map[string]int{}
	for _, m := range fakeHarborMemberUsers(249, RoleDeveloper) {
		role := m.RoleID
		if m.Username == "user-249" {
			role = RoleGuest
		}
		desired = append(desired, ProjectMember{Username: m.Username, RoleID: role})
		want[m.Username] = role
	}

	c := NewClient(srv.URL, "admin", "password")
	if _, err := c.ReconcileProjectMembers(context.Background(), "test-project", desired); err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	got := fake.roles()
	if !maps.Equal(got, want) {
		_, stale := got["user-250"]
		t.Errorf("members after sync differ from desired: %d members, user-249 role %d, user-250 still there %v",
			len(got), got["user-249"], stale)
	}
	if fake.listPages < 3 {
		t.Errorf("listed %d pages, want at least 3 for 250 members", fake.listPages)
	}
	if fake.adds != 0 {
		t.Errorf("sent %d add requests, want none: every member was already there", fake.adds)
	}
}

// --- EnsureRobot / RefreshRobotSecret tests ---

// robotTestHandler serves project lookup and robot API requests, with
// robotResponse standing in for what the robot list endpoint returns.
func robotTestHandler(t *testing.T, robotResponse []byte, postHandler http.HandlerFunc) http.HandlerFunc {
	return robotTestHandlerWithDelete(t, robotResponse, postHandler, nil)
}

// robotTestHandlerWithDelete additionally serves the per-robot DELETE that a
// secret refresh goes through.
func robotTestHandlerWithDelete(
	t *testing.T, robotResponse []byte, postHandler, deleteHandler http.HandlerFunc,
) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, robotsPath+"/") && deleteHandler != nil {
			deleteHandler(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == projectsPath+"/test-ns" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id": 1, "name": "test-ns",
			})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == robotsPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(robotResponse)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == robotsPath && postHandler != nil {
			postHandler(w, r)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}
}

func TestEnsureRobot_Created(t *testing.T) {
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("failed to decode request body: %v", err)
		}
		if body["name"] != "workspace-test-ns" {
			t.Errorf("expected name=workspace-test-ns, got %v", body["name"])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"name":   "robot$test-ns+workspace-test-ns",
			"secret": "generated-secret-token",
		})
	})
	srv := httptest.NewServer(robotTestHandler(t, []byte("[]"), postHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	creds, err := c.EnsureRobot(context.Background(), "test-ns", "workspace-test-ns")
	if err != nil {
		t.Fatalf("EnsureRobot returned error: %v", err)
	}
	if creds == nil {
		t.Fatal("expected credentials from a robot this call created")
	}
	if creds.Name != "robot$test-ns+workspace-test-ns" {
		t.Errorf("expected Name=robot$test-ns+workspace-test-ns, got %s", creds.Name)
	}
	if creds.Secret != "generated-secret-token" {
		t.Errorf("expected Secret=generated-secret-token, got %s", creds.Secret)
	}
}

func TestEnsureRobot_AlreadyExists(t *testing.T) {
	existingRobots, _ := json.Marshal([]map[string]any{
		{"name": "robot$test-ns+workspace-test-ns", "id": 42},
	})
	srv := httptest.NewServer(robotTestHandler(t, existingRobots, nil))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	creds, err := c.EnsureRobot(context.Background(), "test-ns", "workspace-test-ns")
	if err != nil {
		t.Fatalf("EnsureRobot returned error: %v", err)
	}
	// Harbor reveals a robot secret only when it sets one, so nil credentials are
	// the signal the caller refreshes on.
	if creds != nil {
		t.Errorf("expected nil credentials for an existing robot, got %+v", creds)
	}
}

func TestEnsureRobot_ConflictIsIdempotent(t *testing.T) {
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"errors":[{"code":"CONFLICT","message":"robot account already exists"}]}`))
	})
	srv := httptest.NewServer(robotTestHandler(t, []byte("[]"), postHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	creds, err := c.EnsureRobot(context.Background(), "test-ns", "workspace-test-ns")
	if err != nil {
		t.Fatalf("EnsureRobot should treat 409 as success, got error: %v", err)
	}
	// The robot was created between the check and the create, so its secret went
	// to whoever won — indistinguishable from finding it already there.
	if creds != nil {
		t.Errorf("expected nil credentials for conflict, got %+v", creds)
	}
}

func TestEnsureRobot_ServerError(t *testing.T) {
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	})
	srv := httptest.NewServer(robotTestHandler(t, []byte("[]"), postHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.EnsureRobot(context.Background(), "test-ns", "workspace-test-ns")
	if err == nil {
		t.Fatal("EnsureRobot should return error on 500")
	}
}

// existingRobotList is the robot Harbor reports for project test-ns.
func existingRobotList(t *testing.T) []byte {
	t.Helper()
	body, err := json.Marshal([]map[string]any{
		{"id": 42, "name": "robot$test-ns+workspace-test-ns"},
	})
	if err != nil {
		t.Fatalf("marshaling robot list: %v", err)
	}
	return body
}

// A refresh is a delete followed by a create, because Harbor has no
// robot:update permission for a robot account to use.
func TestRefreshRobotSecret_ReturnsNewCredentials(t *testing.T) {
	var deletedPath string
	deleteHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deletedPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	})
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"name": "robot$test-ns+workspace-test-ns", "secret": "brand-new-secret",
		})
	})
	srv := httptest.NewServer(robotTestHandlerWithDelete(t, existingRobotList(t), postHandler, deleteHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	creds, err := c.RefreshRobotSecret(context.Background(), "test-ns", "workspace-test-ns")
	if err != nil {
		t.Fatalf("RefreshRobotSecret returned error: %v", err)
	}

	// The robot is addressed by the id found in the list, not by its name.
	if want := robotsPath + "/42"; deletedPath != want {
		t.Errorf("deleted %s, want %s", deletedPath, want)
	}
	if creds.Secret != "brand-new-secret" {
		t.Errorf("Secret = %q, want brand-new-secret", creds.Secret)
	}
	if creds.Name != "robot$test-ns+workspace-test-ns" {
		t.Errorf("Name = %q, want robot$test-ns+workspace-test-ns", creds.Name)
	}
}

func TestRefreshRobotSecret_MissingRobotIsAnError(t *testing.T) {
	srv := httptest.NewServer(robotTestHandlerWithDelete(t, []byte("[]"), nil, nil))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.RefreshRobotSecret(context.Background(), "test-ns", "workspace-test-ns")
	if err == nil {
		t.Fatal("refreshing a robot that does not exist should be an error")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error = %q, want it to say the robot does not exist", err)
	}
}

// The delete has to succeed before the create is attempted, or the old secret
// would stay live alongside a second robot.
func TestRefreshRobotSecret_DeleteFailureIsAnError(t *testing.T) {
	deleteHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	})
	srv := httptest.NewServer(robotTestHandlerWithDelete(t, existingRobotList(t), nil, deleteHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.RefreshRobotSecret(context.Background(), "test-ns", "workspace-test-ns")
	if err == nil {
		t.Fatal("RefreshRobotSecret should return error when the delete fails")
	}
}

// An empty secret would reach the image pull Secret and fail every pull with an
// authentication error far from here, so it is rejected at source.
func TestRefreshRobotSecret_EmptySecretIsAnError(t *testing.T) {
	deleteHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "robot$x", "secret": ""})
	})
	srv := httptest.NewServer(robotTestHandlerWithDelete(t, existingRobotList(t), postHandler, deleteHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.RefreshRobotSecret(context.Background(), "test-ns", "workspace-test-ns")
	if err == nil {
		t.Fatal("an empty secret should be an error")
	}
}

// Losing the race means another writer holds the only copy of the new secret,
// so reporting success would hand back credentials that do not work.
func TestRefreshRobotSecret_ConcurrentRecreateIsAnError(t *testing.T) {
	deleteHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	postHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})
	srv := httptest.NewServer(robotTestHandlerWithDelete(t, existingRobotList(t), postHandler, deleteHandler))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.RefreshRobotSecret(context.Background(), "test-ns", "workspace-test-ns")
	if err == nil {
		t.Fatal("a concurrent re-create should be an error")
	}
	if !strings.Contains(err.Error(), "concurrently") {
		t.Errorf("error = %q, want it to mention the concurrent re-create", err)
	}
}

// --- Misc tests ---

func TestBasicAuthIsSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "robot$admin" || pass != "secret" {
			t.Errorf("expected basic auth robot$admin:secret, got %s:%s (ok=%v)", user, pass, ok)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "robot$admin", "secret")
	_ = c.EnsureProject(context.Background(), "any")
}
