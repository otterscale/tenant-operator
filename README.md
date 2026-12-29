# OtterScale Tenant Operator

[![Tests](https://github.com/otterscale/tenant-operator/actions/workflows/test.yml/badge.svg)](https://github.com/otterscale/tenant-operator/actions/workflows/test.yml)
[![Lint](https://github.com/otterscale/tenant-operator/actions/workflows/lint.yml/badge.svg)](https://github.com/otterscale/tenant-operator/actions/workflows/lint.yml)
[![codecov](https://codecov.io/gh/otterscale/tenant-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/otterscale/tenant-operator)
[![Go Report Card](https://goreportcard.com/badge/github.com/otterscale/tenant-operator)](https://goreportcard.com/report/github.com/otterscale/tenant-operator)
[![Release](https://img.shields.io/github/v/release/otterscale/tenant-operator)](https://github.com/otterscale/tenant-operator/releases/latest)
[![License](https://img.shields.io/github/license/otterscale/tenant-operator)](LICENSE)

**A Kubernetes operator that turns a single `Workspace` resource into a fully isolated multi-tenant environment.**

The OtterScale Tenant Operator reconciles the `Workspace` custom resource (`tenant.otterscale.io/v1alpha1`) and provisions everything a tenant needs: a dedicated namespace, RBAC bindings, resource quotas, network isolation, and image-registry access. The controller stays thin — it fetches the desired state, syncs each concern, and lets Kubernetes garbage collection clean up owned resources when a workspace is removed.

## What It Manages

For every `Workspace`, the operator reconciles:

- **Namespace** — created with Pod Security Standards labels applied.
- **RBAC** — RoleBindings for admin, edit, and view roles, binding the members and groups that hold each role.
- **Resource constraints** — ResourceQuota and LimitRange when specified.
- **Network isolation** — default-deny NetworkPolicies with allow rules for the workspace and approved namespaces.
- **Harbor integration** — projects, robot accounts, image-pull secrets, and a Flux `HelmRepository` pointing at the registry.

Admission webhooks default and validate `Workspace` resources — auto-generating namespace names, syncing members to labels, and checking who may create, update or delete a workspace.

## Granting Access to Groups

Besides individual `members`, a `Workspace` can grant a role to every member of a group through the optional `spec.groups` list:

```yaml
spec:
  members:
    - subject: alice
      role: admin
  groups:
    - subject: 3f2b8c1e-7a4d-4e9b-9c65-0d1e2f3a4b5c   # the group's id in Keycloak
      name: dev-team                                  # optional, only for display
      role: edit                                      # admin, edit or view, as for members
```

- **Subject**: `subject` is the id Keycloak gave the group, a lowercase UUID, and never the group's name. The id stays the same when the group is renamed. A group that is deleted and created again under the same name has a new id, and so no access. The API server refuses anything else when the workspace is written, naming the entry, so a built-in group of the cluster such as `system:masters` cannot be listed. Each id may appear only once per workspace, and a workspace lists at most 256 groups.
- **Name**: `name` is optional and only for display. Nothing checks it and it has no effect on access, so an outdated name does no harm and two groups may have the same one.
- **In the cluster**: each group becomes a `Group` subject in the role's RoleBinding, next to that role's members, under its id and without a prefix. The OtterScale server takes the ids of a user's groups from the `groups` claim of their token. The client roles of a user reach the cluster as `oidc:<role>`, so they never match a group id.
- **Harbor**: each group also becomes a group member of the workspace's Harbor project, with its id as the group name and the same role mapping as members: `admin` is Project Admin, `edit` is Developer and `view` is Guest. Harbor has to read the same ids from the user's token. The operator manages the project's members as a whole, so users and groups not in the workspace are removed. It syncs the RoleBindings before it turns to Harbor, so access in the cluster is granted and revoked while Harbor is down or rejects the operator's credentials; the workspace then reports `Ready` as `False` until a sync with Harbor succeeds.
- **Users Harbor does not know yet**: Harbor creates a user when they first log in to it, and cannot add them to a project before that. This is not a failure. The workspace's `Ready` condition is `False` with the reason `HarborMembersPending`, its message names the users, and the operator tries again after five minutes.
- **Harbor members that fail to sync**: when Harbor answers a request to add, re-role or remove a member with any other error, the operator goes on with the other members. When a request gets no answer at all, it sends no more of them, and the members it still had to change count as failed too. Removals go first, then role changes, then additions, so a request without an answer holds up as few removals as possible. In both cases the operator retries after a delay that grows with each failure. If the rest of the reconcile succeeds, it sets `Ready` to `False` with the reason `HarborMembersFailed` and raises a `Warning` event of the same reason. Users Harbor does not know yet are then named in the same message and wait for the same retry.
- **What a failed sync reports**: the `Ready` message names the failed members in up to three sentences, a group by its name in Harbor, which is the id for a group the operator added. Failed removals come first, because such a member is no longer in the workspace and may still have access to the project. Failed role changes come next, whose members may still have the old role, and failed additions last. Each sentence names at most ten members and gives the total when there are more. The event carries the errors in the same order and is cut at 1024 bytes; the operator's log has all of them. When a later step of the same reconcile fails too, as it usually does while Harbor gives no answer, the condition and the event have the reason `ReconcileError` instead, and give that step's error followed by the same sentences. The same happens when the sync left only users that Harbor does not know yet. A write conflict in a later step is the exception: the operator tries again soon and until then leaves the condition as it was, without an event.
- **Existence**: the operator does not check that a group exists in Keycloak. An id nobody carries grants nothing.
- **Admins**: a workspace still needs at least one admin in `members`; an admin group does not count.
- **Modifying the workspace**: members of a group with the `admin` role can update and delete the workspace, as admin members can; edit and view groups cannot. The check reads the workspace as it was before the request, so nobody can make their own group admin and use it in the same request. Creating a workspace is stricter: a creator without cluster-wide access must list themselves as an admin in `members`, and belonging to an admin group is not enough.
- Groups do not get the `user.otterscale.io/` labels that members get.

## Built With

Go and [kubebuilder](https://book.kubebuilder.io/) on top of `controller-runtime`.

## Documentation

Installation, the full `Workspace` spec, and operational guides will be published in the project documentation.

## Ecosystem

The Tenant Operator is one component of the OtterScale platform. See the [otterscale](https://github.com/otterscale/otterscale) repository for an overview of the full project and its components.

## Contributing

Contributions are welcome. A contribution guide (`CONTRIBUTING.md`) will follow; until then, please open an issue or a pull request to get involved.

## License

This project is licensed under the [Apache License 2.0](LICENSE).

[![FOSSA Status](https://app.fossa.com/api/projects/git%2Bgithub.com%2Fotterscale%2Ftenant-operator.svg?type=large&issueType=license)](https://app.fossa.com/projects/git%2Bgithub.com%2Fotterscale%2Ftenant-operator?ref=badge_large&issueType=license)
