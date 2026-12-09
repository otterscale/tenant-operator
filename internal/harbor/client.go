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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ErrUserNotFound is returned when Harbor reports the target user does not
// exist. It is a skip signal, not a hard failure: Harbor provisions users
// asynchronously, on first OIDC login.
var ErrUserNotFound = errors.New("harbor user not found")

// Harbor project role IDs.
const (
	RoleProjectAdmin int = 1
	RoleDeveloper    int = 2
	RoleGuest        int = 3
)

// robotsPath is the collection endpoint for robot accounts. Robots are addressed
// cluster-wide even when they belong to a project, hence not under /projects/{name}.
const robotsPath = "/api/v2.0/robots"

// Client defines the operations needed for workspace Harbor integration.
type Client interface {
	// EnsureProject ensures a Harbor project with the given name exists.
	EnsureProject(ctx context.Context, projectName string) error

	// ReconcileProjectMembers synchronizes the Harbor project membership, users
	// and groups alike, to match desired: adding, re-roling and removing as
	// needed.
	//
	// A member that cannot be brought in line does not abort the rest of the
	// loop: users Harbor does not have yet (404 on add) come back in
	// MissingUsers, and members whose add, re-role or removal failed in Failed,
	// both for a later retry. An error means the membership could not be read,
	// so nothing was synced.
	ReconcileProjectMembers(ctx context.Context, projectName string, desired []ProjectMember) (MemberSync, error)

	// EnsureRobot ensures the project's robot account exists.
	//
	// Credentials come back only when this call created the robot: Harbor reveals
	// a robot secret at the moment it sets one and never again. Nil credentials
	// mean "already there", not "failed" — callers needing credentials for such a
	// robot must ask RefreshRobotSecret.
	EnsureRobot(ctx context.Context, projectName string, robotName string) (*RobotCredentials, error)

	// RefreshRobotSecret has Harbor issue a new secret for an existing robot.
	// This invalidates the robot's previous secret, so it is for rebuilding lost
	// credentials rather than routine use. Refreshing a robot that does not exist
	// is an error.
	RefreshRobotSecret(ctx context.Context, projectName string, robotName string) (*RobotCredentials, error)
}

// MemberKind tells Harbor's two kinds of project member apart. Its values are
// Harbor's entity_type.
type MemberKind string

const (
	MemberUser  MemberKind = "u"
	MemberGroup MemberKind = "g"
)

// oidcGroupType is Harbor's group_type for a group named by the OIDC groups
// claim.
const oidcGroupType = 3

// ProjectMember represents a desired Harbor project member. Harbor tells
// members apart by kind and name together, so a user and a group may share a
// name.
type ProjectMember struct {
	Kind MemberKind
	// Name is a user's username or a group's name.
	Name   string
	RoleID int
}

// MemberSync reports the members a sync left out of line; every other member
// was synced.
type MemberSync struct {
	// MissingUsers are the users Harbor has no account for yet. Harbor creates
	// one on the user's first OIDC login.
	MissingUsers []string
	// Failed are the members whose add, re-role or removal failed: Harbor
	// refused it, the request got no answer, or the client could not build it.
	Failed []MemberFailure
}

// MemberOperation is what a sync does to bring one member in line.
type MemberOperation string

const (
	OperationAdd    MemberOperation = "add"
	OperationReRole MemberOperation = "re-role"
	OperationRemove MemberOperation = "remove"
)

// MemberFailure is a member a sync could not bring in line, and why.
type MemberFailure struct {
	// Operation tells what the failure leaves behind: a member not added has
	// no access, one not re-roled keeps its old role, and one not removed
	// still has the access it had.
	Operation MemberOperation
	// Member carries the desired role, except for a failed removal: there it
	// is the role the member still holds.
	Member ProjectMember
	Err    error
}

// RobotCredentials holds the credentials returned by Harbor for a robot account.
type RobotCredentials struct {
	Name   string // full robot name, e.g. robot$workspace-mynamespace
	Secret string // the token/password
}

// httpClient implements Client using Harbor v2.0 REST API.
type httpClient struct {
	baseURL    string
	username   string
	password   string
	httpClient *http.Client
}

// NewClient creates a new Harbor API client.
func NewClient(baseURL, username, password string) Client {
	return &httpClient{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *httpClient) EnsureProject(ctx context.Context, projectName string) error {
	exists, err := c.projectExists(ctx, projectName)
	if err != nil {
		return fmt.Errorf("checking Harbor project existence: %w", err)
	}
	if exists {
		return nil
	}

	body := map[string]any{
		"project_name": projectName,
		"public":       false,
	}
	resp, err := c.doJSON(ctx, http.MethodPost, "/api/v2.0/projects", body)
	if err != nil {
		return fmt.Errorf("creating Harbor project: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusConflict:
		return nil
	default:
		return c.unexpectedStatus("creating Harbor project", resp)
	}
}

// existingMember represents a member returned by the Harbor API.
type existingMember struct {
	ID     int        `json:"id"`
	RoleID int        `json:"role_id"`
	Kind   MemberKind `json:"entity_type"`
	Name   string     `json:"entity_name"`
}

func (c *httpClient) ReconcileProjectMembers(ctx context.Context, projectName string, desired []ProjectMember) (MemberSync, error) {
	basePath := fmt.Sprintf("/api/v2.0/projects/%s/members", projectName)

	existing, err := c.listProjectMembers(ctx, basePath)
	if err != nil {
		return MemberSync{}, err
	}

	// Members are removed from this lookup as they are found in desired; whatever
	// is left over is no longer wanted and gets deleted.
	existingByKey := make(map[memberKey]existingMember, len(existing))
	for _, m := range existing {
		existingByKey[memberKey{m.Kind, m.Name}] = m
	}

	var result MemberSync
	fail := func(operation MemberOperation, member ProjectMember, err error) {
		result.Failed = append(result.Failed, MemberFailure{Operation: operation, Member: member, Err: err})
	}

	for _, d := range desired {
		key := memberKey{d.Kind, d.Name}
		if cur, ok := existingByKey[key]; ok {
			delete(existingByKey, key)
			if cur.RoleID != d.RoleID {
				if err := c.updateProjectMember(ctx, basePath, cur.ID, d.RoleID); err != nil {
					fail(OperationReRole, d, fmt.Errorf("updating %s: %w", d, err))
				}
			}
			continue
		}
		if err := c.addProjectMember(ctx, basePath, d); err != nil {
			if errors.Is(err, ErrUserNotFound) {
				result.MissingUsers = append(result.MissingUsers, d.Name)
				continue
			}
			fail(OperationAdd, d, fmt.Errorf("adding %s: %w", d, err))
		}
	}

	// Removed in a fixed order, so repeated failures read the same each time.
	unwanted := slices.SortedFunc(maps.Values(existingByKey), func(a, b existingMember) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	for _, cur := range unwanted {
		member := ProjectMember{Kind: cur.Kind, Name: cur.Name, RoleID: cur.RoleID}
		if err := c.deleteProjectMember(ctx, basePath, cur.ID); err != nil {
			fail(OperationRemove, member, fmt.Errorf("removing %s: %w", member, err))
		}
	}

	return result, nil
}

// memberKey identifies a project member the way Harbor does.
type memberKey struct {
	kind MemberKind
	name string
}

// String names the member for errors, e.g. group "dev-team".
func (m ProjectMember) String() string {
	noun := "member"
	switch m.Kind {
	case MemberUser:
		noun = "user"
	case MemberGroup:
		noun = "group"
	}
	return fmt.Sprintf("%s %q", noun, m.Name)
}

// memberPageSize is the largest page Harbor's member list serves.
const memberPageSize = 100

// listProjectMembers reads every page of the project's member list. Harbor
// pages it, ten to a page unless asked otherwise, and a member missed here
// counts as absent: it would never be removed or re-roled.
func (c *httpClient) listProjectMembers(ctx context.Context, basePath string) ([]existingMember, error) {
	var all []existingMember
	for page := 1; ; page++ {
		path := fmt.Sprintf("%s?page=%d&page_size=%d", basePath, page, memberPageSize)
		members, err := c.listProjectMembersPage(ctx, path)
		if err != nil {
			return nil, err
		}
		all = append(all, members...)
		// A short page is the last one; Harbor answers past the end with none.
		if len(members) < memberPageSize {
			return all, nil
		}
	}
}

func (c *httpClient) listProjectMembersPage(ctx context.Context, path string) ([]existingMember, error) {
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("listing project members: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, c.unexpectedStatus("listing project members", resp)
	}

	var members []existingMember
	if err := json.NewDecoder(resp.Body).Decode(&members); err != nil {
		return nil, fmt.Errorf("decoding project members: %w", err)
	}
	return members, nil
}

// addProjectMember adds a user or group to the Harbor project.
//
// A group is named rather than addressed by id: Harbor looks it up by name and
// type and creates it when it has none, so it need not wait for someone carrying
// it to log in.
func (c *httpClient) addProjectMember(ctx context.Context, basePath string, member ProjectMember) error {
	body := map[string]any{
		"role_id": member.RoleID,
	}
	switch member.Kind {
	case MemberUser:
		body["member_user"] = map[string]string{
			"username": member.Name,
		}
	case MemberGroup:
		body["member_group"] = map[string]any{
			"group_name": member.Name,
			"group_type": oidcGroupType,
		}
	default:
		return fmt.Errorf("unknown member kind %q", member.Kind)
	}
	resp, err := c.doJSON(ctx, http.MethodPost, basePath, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	// The member list was read in full, so a 409 means someone else added the
	// member since; there is nothing left to add.
	case resp.StatusCode == http.StatusCreated, resp.StatusCode == http.StatusConflict:
		return nil
	// The user has not been provisioned yet — Harbor creates users on first OIDC
	// login. The sentinel lets callers skip-and-retry. Groups are created on the
	// spot, so for them a 404 is a real failure.
	case resp.StatusCode == http.StatusNotFound && member.Kind == MemberUser:
		return ErrUserNotFound
	default:
		return c.unexpectedStatus("adding project member", resp)
	}
}

// updateProjectMember updates the role of an existing project member.
func (c *httpClient) updateProjectMember(ctx context.Context, basePath string, memberID, roleID int) error {
	path := fmt.Sprintf("%s/%d", basePath, memberID)
	body := map[string]any{
		"role_id": roleID,
	}
	resp, err := c.doJSON(ctx, http.MethodPut, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return c.unexpectedStatus("updating project member role", resp)
	}
	return nil
}

// deleteProjectMember removes a member from the Harbor project.
func (c *httpClient) deleteProjectMember(ctx context.Context, basePath string, memberID int) error {
	path := fmt.Sprintf("%s/%d", basePath, memberID)
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return c.unexpectedStatus("removing project member", resp)
	}
	return nil
}

func (c *httpClient) EnsureRobot(ctx context.Context, projectName string, robotName string) (*RobotCredentials, error) {
	existing, err := c.findRobot(ctx, projectName, robotName)
	if err != nil {
		return nil, fmt.Errorf("checking Harbor robot existence: %w", err)
	}
	if existing != nil {
		return nil, nil
	}

	return c.createRobot(ctx, projectName, robotName)
}

// createRobot creates the project robot and returns the secret Harbor reveals
// once. A 409 means something else created it in the meantime, and that call
// got the secret, so there is none to report.
func (c *httpClient) createRobot(ctx context.Context, projectName string, robotName string) (*RobotCredentials, error) {
	body := map[string]any{
		"name":     robotName,
		"duration": -1,
		"level":    "project",
		"permissions": []map[string]any{
			{
				"kind":      "project",
				"namespace": projectName,
				"access": []map[string]string{
					{"resource": "repository", "action": "pull"},
					{"resource": "repository", "action": "push"},
				},
			},
		},
	}

	resp, err := c.doJSON(ctx, http.MethodPost, robotsPath, body)
	if err != nil {
		return nil, fmt.Errorf("creating Harbor robot account: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusCreated:
		// fall through to decode credentials
	case http.StatusConflict:
		return nil, nil
	default:
		return nil, c.unexpectedStatus("creating Harbor robot account", resp)
	}

	var result struct {
		Name   string `json:"name"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding Harbor robot response: %w", err)
	}
	// An empty secret would reach the image pull Secret and fail every pull with
	// an authentication error far from here, so it is rejected at source.
	if result.Secret == "" {
		return nil, fmt.Errorf("creating Harbor robot account: Harbor returned an empty secret")
	}

	return &RobotCredentials{
		Name:   result.Name,
		Secret: result.Secret,
	}, nil
}

// RefreshRobotSecret rebuilds a robot by deleting and re-creating it.
//
// Harbor's RefreshSec operation would be the direct route, but it is a PATCH on
// the robot and Harbor defines no robot:update permission at either scope — so
// no robot account can perform it, only an administrator. Deleting and creating
// stays within create/read/list/delete, which a scoped robot can hold.
//
// The cost is a window where the robot does not exist and pulls fail. It is
// bounded by these two calls, and this path only runs when the workspace's
// image pull Secret has gone missing, which already broke pulls.
func (c *httpClient) RefreshRobotSecret(ctx context.Context, projectName string, robotName string) (*RobotCredentials, error) {
	existing, err := c.findRobot(ctx, projectName, robotName)
	if err != nil {
		return nil, fmt.Errorf("finding Harbor robot to refresh: %w", err)
	}
	if existing == nil {
		return nil, fmt.Errorf("refreshing Harbor robot secret: robot %q does not exist in project %q",
			robotName, projectName)
	}

	if err := c.deleteRobot(ctx, existing.ID); err != nil {
		return nil, err
	}

	creds, err := c.createRobot(ctx, projectName, robotName)
	if err != nil {
		return nil, fmt.Errorf("re-creating Harbor robot after delete: %w", err)
	}
	if creds == nil {
		// A 409 right after a successful delete means another writer re-created
		// the robot and holds the only copy of its secret.
		return nil, fmt.Errorf("refreshing Harbor robot secret: robot %q in project %q was re-created concurrently",
			robotName, projectName)
	}
	return creds, nil
}

// deleteRobot removes a robot by ID. A robot that is already gone is not an
// error: the goal is that it no longer exists.
func (c *httpClient) deleteRobot(ctx context.Context, robotID int) error {
	path := fmt.Sprintf("%s/%d", robotsPath, robotID)

	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return fmt.Errorf("deleting Harbor robot account: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return c.unexpectedStatus("deleting Harbor robot account", resp)
	}
	return nil
}

// projectExists checks whether a Harbor project with the given name exists.
func (c *httpClient) projectExists(ctx context.Context, projectName string) (bool, error) {
	resp, err := c.do(ctx, http.MethodHead, "/api/v2.0/projects?project_name="+projectName, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, c.unexpectedStatus("checking Harbor project", resp)
	}
}

// getProjectID returns the numeric ID of a Harbor project by name.
func (c *httpClient) getProjectID(ctx context.Context, projectName string) (int, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v2.0/projects/"+url.PathEscape(projectName), nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, c.unexpectedStatus("getting Harbor project", resp)
	}

	var project struct {
		ProjectID int `json:"project_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&project); err != nil {
		return 0, fmt.Errorf("decoding Harbor project response: %w", err)
	}
	return project.ProjectID, nil
}

// robotRef identifies a robot account Harbor already holds. The numeric ID is
// what the per-robot endpoints are addressed by.
type robotRef struct {
	ID   int
	Name string // full name, e.g. robot$myproject+myrobot
}

// findRobot returns the project's robot account, or nil when Harbor has none.
//
// /api/v2.0/robots lists robots cluster-wide and pages them, so the query is
// narrowed server-side — otherwise the robot could sit on a later page and be
// reported missing. The exact-name comparison afterwards is what decides;
// Level/ProjectID only bound what has to be paged through.
func (c *httpClient) findRobot(ctx context.Context, projectName, robotName string) (*robotRef, error) {
	projectID, err := c.getProjectID(ctx, projectName)
	if err != nil {
		return nil, err
	}

	q := fmt.Sprintf("Level=project,ProjectID=%d,name=~%s+%s", projectID, projectName, robotName)
	path := robotsPath + "?q=" + url.QueryEscape(url.QueryEscape(q)) // double escape for query parameter

	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, c.unexpectedStatus("listing Harbor robots", resp)
	}

	var robots []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&robots); err != nil {
		return nil, fmt.Errorf("decoding Harbor robots response: %w", err)
	}

	fullName := fmt.Sprintf("robot$%s+%s", projectName, robotName)
	for _, r := range robots {
		if r.Name == fullName {
			return &robotRef{ID: r.ID, Name: r.Name}, nil
		}
	}
	return nil, nil
}

// do executes an HTTP request against the Harbor API.
func (c *httpClient) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.httpClient.Do(req)
}

// doJSON marshals the body as JSON and executes the request.
func (c *httpClient) doJSON(ctx context.Context, method, path string, body any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request body: %w", err)
	}
	return c.do(ctx, method, path, bytes.NewReader(data))
}

// unexpectedStatus returns an error with the response status and body snippet.
func (c *httpClient) unexpectedStatus(operation string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("%s: unexpected status %d: %s", operation, resp.StatusCode, string(body))
}
