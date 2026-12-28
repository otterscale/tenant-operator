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

Admission webhooks default and validate `Workspace` resources — auto-generating namespace names, syncing members to labels, checking who may create, update or delete a workspace, and refusing group subjects that already carry the group prefix.

## Granting Access to Groups

Besides individual `members`, a `Workspace` can grant a role to every member of a group through the optional `spec.groups` list:

```yaml
spec:
  members:
    - subject: alice
      role: admin
  groups:
    - subject: dev-team   # the group name as the identity provider issues it
      role: edit          # admin, edit or view, as for members
```

- **Subject**: `subject` identifies the group, as it identifies a member. Write the group name exactly as the identity provider issues it, without any prefix. In OtterScale this is the name of a client role of the dashboard's Keycloak client, assigned to the Keycloak groups that should get the access. Each subject may appear only once per workspace, must not be empty or whitespace only, must not start or end with whitespace, and is at most 255 characters; Kubernetes naming rules do not apply. A workspace lists at most 256 groups. The API server rejects a list that breaks these rules when it is written, naming the offending entry, or only `spec.groups` when the list is too long.
- **Prefix**: the operator, not the user, adds the prefix. Each group becomes a `Group` subject named `<prefix><subject>` in the role's RoleBinding, next to that role's members. A subject that already starts with the prefix (`oidc:dev-team` for `dev-team`) would be bound under the prefix twice and match nobody, so the operator's webhook refuses to create or update a workspace that lists one, naming the entry. While the webhook cannot read the operator's configuration, it refuses every workspace that lists groups. The prefix defaults to `oidc:`, which is what the OtterScale server puts in front of the client roles it takes from the user's token. To change it, set the `GroupPrefix` key of the `tenant-operator-config` ConfigMap in `otterscale-system`; every workspace is re-bound when the value changes, and an empty value means the default. A value that starts or ends with whitespace is an error. Until it is corrected, the webhook refuses to create or update a workspace that lists groups, and an existing one keeps the RoleBindings it has and reports `Ready` as `False` with a message that names the key. Members of an admin group cannot update or delete their workspace either; admins listed in `members` can still delete it. When the OtterScale agent chart installs the operator with `tenantOperator.rancherProjectID` set, the chart creates and owns that ConfigMap without a `GroupPrefix`: a value added by hand goes with the ConfigMap once `rancherProjectID` is cleared or the chart is uninstalled. Without `rancherProjectID` the chart creates no ConfigMap, and one made by hand makes a later chart upgrade that sets `rancherProjectID` fail, because Helm does not take over objects it did not create.
- **Keycloak group names**: in OtterScale a Keycloak group gives access only through a client role assigned to it. The OtterScale server takes groups only from the client roles in the user's token and ignores its `groups` claim, so a subject that is the name of a Keycloak group but of no client role matches nobody.
- **Harbor**: each group also becomes a group member of the workspace's Harbor project, under its `subject` without the prefix, with the same role mapping as members: `admin` is Project Admin, `edit` is Developer and `view` is Guest. The operator manages the project's members as a whole, so users and groups not in the workspace are removed. It syncs the RoleBindings before it turns to Harbor, so access in the cluster is granted and revoked while Harbor is down or rejects the operator's credentials; the workspace then reports `Ready` as `False` until a sync with Harbor succeeds.
- **Users Harbor does not know yet**: Harbor creates a user when they first log in to it, and cannot add them to a project before that. This is not a failure. The workspace's `Ready` condition is `False` with the reason `HarborMembersPending`, its message names the users, and the operator tries again after five minutes.
- **Harbor members that fail to sync**: when Harbor answers a request to add, re-role or remove a member with any other error, the operator goes on with the other members. When a request gets no answer at all, it sends no more of them, and the members it still had to change count as failed too. Removals go first, then role changes, then additions, so a request without an answer holds up as few removals as possible. In both cases the operator retries after a delay that grows with each failure. If the rest of the reconcile succeeds, it sets `Ready` to `False` with the reason `HarborMembersFailed` and raises a `Warning` event of the same reason. Users Harbor does not know yet are then named in the same message and wait for the same retry.
- **What a failed sync reports**: the `Ready` message names the failed members in up to three sentences. Failed removals come first, because such a member is no longer in the workspace and may still have access to the project. Failed role changes come next, whose members may still have the old role, and failed additions last. Each sentence names at most ten members and gives the total when there are more. The event carries the errors in the same order and is cut at 1024 bytes; the operator's log has all of them. When a later step of the same reconcile fails too, as it usually does while Harbor gives no answer, the condition and the event have the reason `ReconcileError` instead, and give that step's error followed by the same sentences. The same happens when the sync left only users that Harbor does not know yet. A write conflict in a later step is the exception: the operator tries again soon and until then leaves the condition as it was, without an event.
- **Existence**: the operator does not check that a group exists in the identity provider. A subject nobody carries grants nothing.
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
