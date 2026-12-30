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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper},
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
				{ID: 10, Kind: MemberUser, RoleID: RoleGuest, Name: "alice"},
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
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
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
				{ID: 10, Kind: MemberUser, RoleID: RoleProjectAdmin, Name: "alice"},
				{ID: 20, Kind: MemberUser, RoleID: RoleDeveloper, Name: "removed-user"},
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
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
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
				{ID: 10, Kind: MemberUser, RoleID: RoleProjectAdmin, Name: "alice"},
			})
			return
		}
		t.Errorf("unexpected request: %s %s (no mutations expected)", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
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
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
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
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberUser, Name: "ghost", RoleID: RoleDeveloper},
		{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers should skip 404, got error: %v", err)
	}
	if missing := result.MissingUsers; len(missing) != 1 || missing[0] != "ghost" {
		t.Errorf("expected missing=[ghost], got %v", result.MissingUsers)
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

// fakeHarborMembers serves a project's member API the way Harbor v2.15.4 does.
// Sources, all at v2.15.4: api/v2.0/swagger.yaml (page defaults to 1,
// page_size as above), src/pkg/member/dao/dao.go (members ordered by
// entity_name only) and src/controller/member/controller.go (adding a member
// that is already there is ErrDuplicateProjectMember, a ConflictError: 409).
type fakeHarborMembers struct {
	t                      *testing.T
	members                []existingMember
	nextID                 int
	failGroupAdd           string
	failUpdate, failRemove string
	listPages              int
	adds                   int
}

func newFakeHarborMembers(t *testing.T, members ...existingMember) *fakeHarborMembers {
	t.Helper()
	return &fakeHarborMembers{t: t, members: slices.Clone(members), nextID: 1000}
}

func fakeHarborMemberUsers(n, roleID int) []existingMember {
	members := make([]existingMember, 0, n)
	for i := 1; i <= n; i++ {
		members = append(members, existingMember{
			ID: i, Kind: MemberUser, RoleID: roleID, Name: fmt.Sprintf("user-%03d", i),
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
		return cmp.Compare(a.Name, b.Name)
	})
	start := min((page-1)*pageSize, len(sorted))
	end := min(start+pageSize, len(sorted))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", strconv.Itoa(len(sorted)))
	_ = json.NewEncoder(w).Encode(sorted[start:end])
}

// add creates a user or group member. Harbor looks a group up by name and type
// and creates one it has not seen (src/controller/member/controller.go); in
// OIDC mode that accepts any name of the OIDC group type
// (src/core/auth/oidc/oidc.go: SearchGroup and OnBoardGroup). Users Harbor does
// not know yet are not modelled; TestReconcileProjectMembers_SkipsMissingUser
// covers them.
func (f *fakeHarborMembers) add(w http.ResponseWriter, r *http.Request) {
	f.adds++
	var body struct {
		RoleID     int `json:"role_id"`
		MemberUser *struct {
			Username string `json:"username"`
		} `json:"member_user"`
		MemberGroup *struct {
			GroupName string `json:"group_name"`
			GroupType int    `json:"group_type"`
		} `json:"member_group"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("decoding member body: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var added existingMember
	switch {
	case body.MemberUser != nil && body.MemberGroup == nil:
		added = existingMember{Kind: MemberUser, Name: body.MemberUser.Username}
	case body.MemberGroup != nil && body.MemberUser == nil:
		if body.MemberGroup.GroupType != oidcGroupType {
			f.t.Errorf("group %q added with group_type %d, want the OIDC type %d",
				body.MemberGroup.GroupName, body.MemberGroup.GroupType, oidcGroupType)
		}
		added = existingMember{Kind: MemberGroup, Name: body.MemberGroup.GroupName}
		if added.Name == f.failGroupAdd {
			f.internalError(w)
			return
		}
	default:
		f.t.Errorf("member body names neither exactly one user nor one group: %+v", body)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if slices.ContainsFunc(f.members, func(m existingMember) bool {
		return m.Kind == added.Kind && m.Name == added.Name
	}) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	f.nextID++
	added.ID, added.RoleID = f.nextID, body.RoleID
	f.members = append(f.members, added)
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeHarborMembers) internalError(w http.ResponseWriter) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"errors":[{"code":"UNKNOWN","message":"internal error"}]}`))
}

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
	if f.members[i].Name == f.failUpdate {
		f.internalError(w)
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
	if f.members[i].Name == f.failRemove {
		f.internalError(w)
		return
	}
	f.members = slices.Delete(f.members, i, i+1)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeHarborMembers) assertMembers(want ...ProjectMember) {
	f.t.Helper()
	got := make(map[ProjectMember]bool, len(f.members))
	for _, m := range f.members {
		got[ProjectMember{Kind: m.Kind, Name: m.Name, RoleID: m.RoleID}] = true
	}
	for _, m := range want {
		if !got[m] {
			f.t.Errorf("Harbor lacks member %+v", m)
		}
		delete(got, m)
	}
	for m := range got {
		f.t.Errorf("Harbor has unwanted member %+v", m)
	}
}

func TestReconcileProjectMembers_ReadsEveryPage(t *testing.T) {
	fake := newFakeHarborMembers(t, fakeHarborMemberUsers(250, RoleDeveloper)...)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	desired := make([]ProjectMember, 0, 249)
	for _, m := range fakeHarborMemberUsers(249, RoleDeveloper) {
		role := m.RoleID
		if m.Name == "user-249" {
			role = RoleGuest
		}
		desired = append(desired, ProjectMember{Kind: MemberUser, Name: m.Name, RoleID: role})
	}

	c := NewClient(srv.URL, "admin", "password")
	if _, err := c.ReconcileProjectMembers(context.Background(), "test-project", desired); err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	fake.assertMembers(desired...)
	if fake.listPages < 3 {
		t.Errorf("listed %d pages, want at least 3 for 250 members", fake.listPages)
	}
	if fake.adds != 0 {
		t.Errorf("sent %d add requests, want none: every member was already there", fake.adds)
	}
}

func TestReconcileProjectMembers_AddsGroupMember(t *testing.T) {
	fake := newFakeHarborMembers(t)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	desired := []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
	}
	c := NewClient(srv.URL, "admin", "password")
	if _, err := c.ReconcileProjectMembers(context.Background(), "test-project", desired); err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	fake.assertMembers(desired...)
}

func TestReconcileProjectMembers_UpdatesAndRemovesGroupMembers(t *testing.T) {
	fake := newFakeHarborMembers(t,
		existingMember{ID: 1, Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		existingMember{ID: 2, Kind: MemberGroup, Name: "dev-team", RoleID: RoleGuest},
		existingMember{ID: 3, Kind: MemberGroup, Name: "added-by-hand", RoleID: RoleDeveloper},
	)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	desired := []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
	}
	c := NewClient(srv.URL, "admin", "password")
	if _, err := c.ReconcileProjectMembers(context.Background(), "test-project", desired); err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	fake.assertMembers(desired...)
}

func TestReconcileProjectMembers_SameNameUserAndGroupStayApart(t *testing.T) {
	fake := newFakeHarborMembers(t,
		existingMember{ID: 1, Kind: MemberUser, Name: "ops", RoleID: RoleDeveloper},
		existingMember{ID: 2, Kind: MemberGroup, Name: "ops", RoleID: RoleGuest},
		existingMember{ID: 3, Kind: MemberGroup, Name: "alice", RoleID: RoleGuest},
	)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	desired := []ProjectMember{
		{Kind: MemberUser, Name: "ops", RoleID: RoleDeveloper},
		{Kind: MemberGroup, Name: "ops", RoleID: RoleProjectAdmin},
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
	}
	c := NewClient(srv.URL, "admin", "password")
	if _, err := c.ReconcileProjectMembers(context.Background(), "test-project", desired); err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	fake.assertMembers(desired...)
}

func TestReconcileProjectMembers_AddsUserByUsername(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			body, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(body))
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	want := `{"member_user":{"username":"alice"},"role_id":1}`
	if len(bodies) != 1 || bodies[0] != want {
		t.Errorf("add bodies = %q, want [%s]", bodies, want)
	}
}

func TestReconcileProjectMembers_FailedAddLeavesTheRestSynced(t *testing.T) {
	fake := newFakeHarborMembers(t,
		existingMember{ID: 1, Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		existingMember{ID: 2, Kind: MemberUser, Name: "removed-user", RoleID: RoleDeveloper},
		existingMember{ID: 3, Kind: MemberGroup, Name: "added-by-hand", RoleID: RoleDeveloper},
	)
	fake.failGroupAdd = "dev-team"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	failing := ProjectMember{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper}
	synced := []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberGroup, Name: "ops", RoleID: RoleGuest},
		{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper},
	}
	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project",
		[]ProjectMember{synced[0], failing, synced[1], synced[2]})
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}

	fake.assertMembers(synced...)
	if len(result.Failed) != 1 || result.Failed[0].Member != failing {
		t.Fatalf("Failed = %v, want only %v", result.Failed, failing)
	}
	if msg := result.Failed[0].Err.Error(); !strings.Contains(msg, "500") {
		t.Errorf("failure = %q, want Harbor's answer in it", msg)
	}
}

func TestReconcileProjectMembers_FailureNamesItsOperation(t *testing.T) {
	fake := newFakeHarborMembers(t,
		existingMember{ID: 1, Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		existingMember{ID: 2, Kind: MemberUser, Name: "left-the-team", RoleID: RoleDeveloper},
		existingMember{ID: 3, Kind: MemberGroup, Name: "ops", RoleID: RoleGuest},
	)
	fake.failGroupAdd = "dev-team"
	fake.failUpdate = "ops"
	fake.failRemove = "left-the-team"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
		{Kind: MemberGroup, Name: "ops", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}

	assertFailures(t, result,
		failedMember{OperationRemove, ProjectMember{Kind: MemberUser, Name: "left-the-team", RoleID: RoleDeveloper}},
		failedMember{OperationReRole, ProjectMember{Kind: MemberGroup, Name: "ops", RoleID: RoleDeveloper}},
		failedMember{OperationAdd, ProjectMember{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper}},
	)
}

type failedMember struct {
	Operation MemberOperation
	Member    ProjectMember
}

// assertFailures expects exactly these failures, in this order, each with an
// error of one line that names its member.
func assertFailures(t *testing.T, sync MemberSync, want ...failedMember) {
	t.Helper()
	got := make([]failedMember, 0, len(sync.Failed))
	for _, f := range sync.Failed {
		got = append(got, failedMember{f.Operation, f.Member})
		if !strings.Contains(f.Err.Error(), f.Member.String()) {
			t.Errorf("error = %q, want it to name %s", f.Err, f.Member)
		}
		if strings.Contains(f.Err.Error(), "\n") {
			t.Errorf("error = %q, want one line", f.Err)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("Failed = %+v, want %+v", got, want)
	}
}

func TestReconcileProjectMembers_FailedRemovalsKeepOneOrder(t *testing.T) {
	existing := make([]existingMember, 0, 20)
	want := make([]failedMember, 0, cap(existing))
	for i := range cap(existing) {
		name := fmt.Sprintf("left-%02d", i)
		existing = append(existing, existingMember{ID: i + 1, Kind: MemberUser, Name: name, RoleID: RoleGuest})
		want = append(want, failedMember{OperationRemove, ProjectMember{Kind: MemberUser, Name: name, RoleID: RoleGuest}})
	}
	srv := httptest.NewServer(harborMemberRequestsFailing(newFakeHarborMembers(t, existing...), func(r *http.Request) bool {
		return r.Method == http.MethodDelete
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", nil)
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}
	assertFailures(t, result, want...)
}

func TestReconcileProjectMembers_FailedUserAddIsNotAMissingUser(t *testing.T) {
	srv := httptest.NewServer(harborMemberRequestsFailing(newFakeHarborMembers(t), func(r *http.Request) bool {
		return r.Method == http.MethodPost
	}))
	defer srv.Close()

	bob := ProjectMember{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper}
	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{bob})
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}
	if len(result.MissingUsers) != 0 {
		t.Errorf("MissingUsers = %v, want none: Harbor did not say the user is unknown", result.MissingUsers)
	}
	assertFailures(t, result, failedMember{OperationAdd, bob})
}

func TestReconcileProjectMembers_RemovingAMemberAlreadyGoneSucceeds(t *testing.T) {
	fake := newFakeHarborMembers(t, existingMember{ID: 1, Kind: MemberUser, Name: "left", RoleID: RoleGuest})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", nil)
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	assertFailures(t, result)
}

func TestReconcileProjectMembers_StopsAtTheFirstRequestWithoutAnAnswer(t *testing.T) {
	tests := map[string]func(r *http.Request, cancel context.CancelFunc){
		"timeout":           func(r *http.Request, _ context.CancelFunc) { <-r.Context().Done() },
		"connection closed": func(*http.Request, context.CancelFunc) { panic(http.ErrAbortHandler) },
		"context cancelled": func(r *http.Request, cancel context.CancelFunc) { cancel(); <-r.Context().Done() },
	}
	for name, leaveUnanswered := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			fake := newFakeHarborMembers(t,
				existingMember{ID: 1, Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
				existingMember{ID: 2, Kind: MemberGroup, Name: "ops", RoleID: RoleGuest},
				existingMember{ID: 3, Kind: MemberUser, Name: "left", RoleID: RoleGuest},
			)
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fake.ServeHTTP(w, r)
					return
				}
				writes.Add(1)
				// The server notices a client that gave up only once the body is read.
				_, _ = io.Copy(io.Discard, r.Body)
				leaveUnanswered(r, cancel)
			}))
			defer srv.Close()

			alice := ProjectMember{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin}
			devTeam := ProjectMember{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper}
			ops := ProjectMember{Kind: MemberGroup, Name: "ops", RoleID: RoleDeveloper}
			bob := ProjectMember{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper}
			c := NewClient(srv.URL, "admin", "password").(*httpClient)
			c.httpClient.Timeout = 2 * time.Second
			result, err := c.ReconcileProjectMembers(ctx, "test-project", []ProjectMember{alice, devTeam, ops, bob})
			if err != nil {
				t.Fatalf("the members already read should come back without an error, got: %v", err)
			}

			if got := writes.Load(); got != 1 {
				t.Errorf("sent %d write requests, want 1: each one more may wait for its own timeout", got)
			}
			assertFailures(t, result,
				failedMember{OperationRemove, ProjectMember{Kind: MemberUser, Name: "left", RoleID: RoleGuest}},
				failedMember{OperationReRole, ops},
				failedMember{OperationAdd, devTeam},
				failedMember{OperationAdd, bob},
			)
			unanswered := errors.Unwrap(result.Failed[0].Err)
			for _, f := range result.Failed[1:] {
				want := fmt.Sprintf(`: not sent, removing user "left" got no answer: %s`, unanswered)
				if !strings.HasSuffix(f.Err.Error(), want) {
					t.Errorf("error = %q, want it to end in %q", f.Err, want)
				}
			}
		})
	}
}

func TestReconcileProjectMembers_RemovesBeforeItReRolesAndAdds(t *testing.T) {
	left := ProjectMember{Kind: MemberUser, Name: "left", RoleID: RoleGuest}
	ops := ProjectMember{Kind: MemberGroup, Name: "ops", RoleID: RoleDeveloper}
	devTeam := ProjectMember{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper}
	bob := ProjectMember{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper}

	tests := map[string]struct {
		unansweredMethod string
		wantFailed       []failedMember
		wantNotSent      string
	}{
		"an addition gets no answer": {
			unansweredMethod: http.MethodPost,
			wantFailed:       []failedMember{{OperationAdd, devTeam}, {OperationAdd, bob}},
			wantNotSent:      `adding user "bob": not sent, adding group "dev-team" got no answer: `,
		},
		"a role change gets no answer": {
			unansweredMethod: http.MethodPut,
			wantFailed:       []failedMember{{OperationReRole, ops}, {OperationAdd, devTeam}, {OperationAdd, bob}},
			wantNotSent:      `adding user "bob": not sent, updating group "ops" got no answer: `,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fake := newFakeHarborMembers(t,
				existingMember{ID: 1, Kind: left.Kind, Name: left.Name, RoleID: left.RoleID},
				existingMember{ID: 2, Kind: ops.Kind, Name: ops.Name, RoleID: RoleGuest},
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == tt.unansweredMethod {
					panic(http.ErrAbortHandler)
				}
				fake.ServeHTTP(w, r)
			}))
			defer srv.Close()

			c := NewClient(srv.URL, "admin", "password")
			result, err := c.ReconcileProjectMembers(context.Background(), "test-project",
				[]ProjectMember{devTeam, ops, bob})
			if err != nil {
				t.Fatalf("the members already read should come back without an error, got: %v", err)
			}

			assertFailures(t, result, tt.wantFailed...)
			if slices.ContainsFunc(fake.members, func(m existingMember) bool { return m.Name == left.Name }) {
				t.Errorf("%s is still in the project, want the removal sent first", left)
			}
			if msg := result.Failed[len(result.Failed)-1].Err.Error(); !strings.HasPrefix(msg, tt.wantNotSent) {
				t.Errorf("error = %q, want it to start with %q", msg, tt.wantNotSent)
			}
		})
	}
}

func TestReconcileProjectMembers_ListFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
	})
	if err == nil {
		t.Fatal("a failed member list should be an error")
	}
}

func TestReconcileProjectMembers_LaterPageFailureIsAnErrorAndChangesNothing(t *testing.T) {
	fake := newFakeHarborMembers(t, fakeHarborMemberUsers(150, RoleDeveloper)...)
	srv := httptest.NewServer(harborMemberRequestsFailing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("sent %s %s although the member list is incomplete", r.Method, r.URL)
		}
		fake.ServeHTTP(w, r)
	}), func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Query().Get("page") == "2"
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "user-001", RoleID: RoleDeveloper},
		{Kind: MemberUser, Name: "user-150", RoleID: RoleGuest},
	})
	if err == nil {
		t.Fatal("a member list that fails on its second page should be an error")
	}
}

// harborMemberListPage is one page of a project's members as Harbor v2.15.4
// writes it: the fields of ProjectMemberEntity in api/v2.0/swagger.yaml, filled
// in by toProjectMemberResp in src/server/v2.0/handler/member.go.
const harborMemberListPage = `[
	{"entity_id":7,"entity_name":"ops","entity_type":"u","id":1,"project_id":4,"role_id":2,"role_name":"developer"},
	{"entity_id":5,"entity_name":"ops","entity_type":"g","id":2,"project_id":4,"role_id":3,"role_name":"guest"}
]`

func TestReconcileProjectMembers_ReadsHarborsMemberFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, harborMemberListPage)
			return
		}
		t.Errorf("unexpected request: %s %s (the members already match)", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "ops", RoleID: 2},
		{Kind: MemberGroup, Name: "ops", RoleID: 3},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	if len(result.MissingUsers) != 0 || len(result.Failed) != 0 {
		t.Errorf("sync left members out of line: %+v", result)
	}
}

func TestReconcileProjectMembers_ReRolesAtHarborsMemberID(t *testing.T) {
	var updatedRoleIDs []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, harborMemberListPage)
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == membersPath+"/2" {
			var body struct {
				RoleID int `json:"role_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding role body: %v", err)
			}
			updatedRoleIDs = append(updatedRoleIDs, body.RoleID)
			w.WriteHeader(http.StatusOK)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "ops", RoleID: 2},
		{Kind: MemberGroup, Name: "ops", RoleID: 1},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}
	if len(updatedRoleIDs) != 1 || updatedRoleIDs[0] != 1 {
		t.Errorf("re-roled member 2 to %v, want one update to role 1", updatedRoleIDs)
	}
}

// The request for a group, written out as Harbor reads it: member_group is a
// UserGroup, whose group_type is 3 for an OIDC group (api/v2.0/swagger.yaml and
// OIDCGroupType in src/common/const.go, both at v2.15.4).
func TestReconcileProjectMembers_AddsGroupByNameAndOIDCType(t *testing.T) {
	var bodies []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			var body any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding member body: %v", err)
			}
			bodies = append(bodies, body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	_, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("ReconcileProjectMembers returned error: %v", err)
	}

	const wantBody = `{"member_group":{"group_name":"dev-team","group_type":3},"role_id":2}`
	var want any
	if err := json.Unmarshal([]byte(wantBody), &want); err != nil {
		t.Fatalf("decoding the expected body: %v", err)
	}
	if len(bodies) != 1 || !reflect.DeepEqual(bodies[0], want) {
		t.Errorf("add bodies = %v, want [%s]", bodies, wantBody)
	}
}

// harborMemberRequestsFailing passes requests on to harbor, except the ones
// failing picks: those never reach it and get the 500 Harbor v2.15.4 answers
// with whenever it has no better status for an error, the cause left out
// (SendError in src/lib/http/error.go).
func harborMemberRequestsFailing(harbor http.Handler, failing func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !failing(r) {
			harbor.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"errors":[{"code":"UNKNOWN","message":"internal server error"}]}`+"\n")
	})
}

func TestReconcileProjectMembers_FailedReRoleAndRemovalLeaveTheRestSynced(t *testing.T) {
	fake := newFakeHarborMembers(t,
		existingMember{ID: 1, Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		existingMember{ID: 2, Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper},
		existingMember{ID: 3, Kind: MemberGroup, Name: "dev-team", RoleID: RoleGuest},
		existingMember{ID: 4, Kind: MemberGroup, Name: "added-by-hand", RoleID: RoleDeveloper},
		existingMember{ID: 5, Kind: MemberUser, Name: "removed-user", RoleID: RoleDeveloper},
	)
	srv := httptest.NewServer(harborMemberRequestsFailing(fake, func(r *http.Request) bool {
		reRoleOfBob := r.Method == http.MethodPut && r.URL.Path == membersPath+"/2"
		removalOfAddedByHand := r.Method == http.MethodDelete && r.URL.Path == membersPath+"/4"
		return reRoleOfBob || removalOfAddedByHand
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		{Kind: MemberUser, Name: "bob", RoleID: RoleGuest},
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
		{Kind: MemberUser, Name: "carol", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}

	fake.assertMembers(
		ProjectMember{Kind: MemberUser, Name: "alice", RoleID: RoleProjectAdmin},
		ProjectMember{Kind: MemberUser, Name: "bob", RoleID: RoleDeveloper},
		ProjectMember{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
		ProjectMember{Kind: MemberUser, Name: "carol", RoleID: RoleDeveloper},
		ProjectMember{Kind: MemberGroup, Name: "added-by-hand", RoleID: RoleDeveloper},
	)
	assertFailedMembers(t, result,
		memberKey{MemberUser, "bob"}, memberKey{MemberGroup, "added-by-hand"})
	if len(result.MissingUsers) != 0 {
		t.Errorf("MissingUsers = %v, want none", result.MissingUsers)
	}
}

func assertFailedMembers(t *testing.T, sync MemberSync, want ...memberKey) {
	t.Helper()
	got := make([]memberKey, 0, len(sync.Failed))
	for _, failure := range sync.Failed {
		got = append(got, memberKey{failure.Member.Kind, failure.Member.Name})
	}
	if len(got) != len(want) {
		t.Errorf("failed members = %v, want %v", got, want)
		return
	}
	for _, key := range want {
		if !slices.Contains(got, key) {
			t.Errorf("failed members = %v, want %v", got, want)
			return
		}
	}
}

// Harbor creates a group on the spot, so a 404 on adding one does not mean
// "not provisioned yet" as it does for a user: reported as a missing user it
// would be retried forever without an error. The 404 Harbor v2.15.4 does give
// to a group add is for a project that is gone (GetByName in
// src/pkg/project/dao/dao.go, reached from Create in
// src/controller/member/controller.go).
func TestReconcileProjectMembers_GroupAddNotFoundIsAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == membersPath {
			_, _ = w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == membersPath {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[{"code":"NOT_FOUND","message":"project test-project not found"}]}`+"\n")
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "admin", "password")
	result, err := c.ReconcileProjectMembers(context.Background(), "test-project", []ProjectMember{
		{Kind: MemberGroup, Name: "dev-team", RoleID: RoleDeveloper},
	})
	if err != nil {
		t.Fatalf("a failed member should not fail the sync, got: %v", err)
	}
	if len(result.MissingUsers) != 0 {
		t.Errorf("MissingUsers = %v, want none: a group is not a user awaiting first login", result.MissingUsers)
	}
	assertFailedMembers(t, result, memberKey{MemberGroup, "dev-team"})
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

// Without a timeout of its own, a request to a Harbor that hangs would never
// end, and with it the sync of every workspace.
func TestNewClient_LimitsHowLongARequestWaits(t *testing.T) {
	c := NewClient("https://harbor.example.com", "admin", "password").(*httpClient)
	if c.httpClient.Timeout <= 0 {
		t.Errorf("Timeout = %v, want a limit", c.httpClient.Timeout)
	}
}
