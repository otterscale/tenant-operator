# OtterScale Tenant Operator

[![Tests](https://github.com/otterscale/tenant-operator/actions/workflows/test.yml/badge.svg)](https://github.com/otterscale/tenant-operator/actions/workflows/test.yml)
[![Lint](https://github.com/otterscale/tenant-operator/actions/workflows/lint.yml/badge.svg)](https://github.com/otterscale/tenant-operator/actions/workflows/lint.yml)
[![codecov](https://codecov.io/gh/otterscale/tenant-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/otterscale/tenant-operator)
[![Go Report Card](https://goreportcard.com/badge/github.com/otterscale/tenant-operator)](https://goreportcard.com/report/github.com/otterscale/tenant-operator)
[![Release](https://img.shields.io/github/v/release/otterscale/tenant-operator)](https://github.com/otterscale/tenant-operator/releases/latest)
[![License](https://img.shields.io/github/license/otterscale/tenant-operator)](LICENSE)

**A Kubernetes operator that turns a single `Workspace` resource into a fully isolated multi-tenant environment.**

The OtterScale Tenant Operator reconciles the `Workspace` custom resource (`tenant.otterscale.io/v1alpha1`) and provisions everything a tenant needs: a dedicated namespace, RBAC bindings, resource quotas, network isolation, and optional image-registry access. The controller stays thin — it fetches the desired state, syncs each concern, and lets Kubernetes garbage collection clean up owned resources when a workspace is removed.

## What It Manages

For every `Workspace`, the operator reconciles:

- **Namespace** — created with Pod Security Standards labels applied.
- **RBAC** — RoleBindings for admin, edit, and view roles, binding the members and groups that hold each role.
- **Resource constraints** — ResourceQuota and LimitRange when specified.
- **Network isolation** — default-deny NetworkPolicies with allow rules for the workspace and approved namespaces.
- **Harbor integration** _(optional)_ — projects, robot accounts, image-pull secrets, and a Flux `HelmRepository` pointing at the registry.
- **Configuration** — a workspace-level ConfigMap for service-discovery endpoint overrides.

Admission webhooks default and validate `Workspace` resources — auto-generating namespace names, syncing members to labels, and enforcing creation authorization.

## Granting Access to Groups

Besides individual `members`, a `Workspace` can grant a role to every member of a group through the optional `spec.groups` list:

```yaml
spec:
  members:
    - subject: alice@example.com
      role: admin
  groups:
    - subject: dev-team   # the group name as the identity provider issues it
      role: edit          # admin, edit or view, as for members
```

- **Subject**: `subject` identifies the group, as it identifies a member. Write the group name exactly as the identity provider issues it, without any prefix. In OtterScale this is the name of a client role of the dashboard's Keycloak client, assigned to the Keycloak groups that should get the access. Each subject may appear only once per workspace, must not be empty or whitespace only, must not start or end with whitespace, and is at most 255 characters; Kubernetes naming rules do not apply. A workspace lists at most 256 groups. The API server rejects a list that breaks these rules when it is written, naming the offending entry.
- **Prefix**: the operator, not the user, adds the prefix. Each group becomes a `Group` subject named `<prefix><subject>` in the role's RoleBinding, next to that role's members. A subject that already starts with the prefix (`oidc:dev-team` for `dev-team`) would be bound under the prefix twice and match nobody, so the operator's webhook refuses to create or update a workspace that lists one, naming the entry. While the webhook cannot read the operator's configuration, it refuses every workspace that lists groups. The prefix defaults to `oidc:`, which is what the OtterScale server prepends to the groups and client roles it forwards from the user's token. To change it, set the `GroupPrefix` key of the `tenant-operator-config` ConfigMap in `otterscale-system`; every workspace is re-bound when the value changes, and an empty value means the default. When the OtterScale agent chart installs the operator with `tenantOperator.rancherProjectID` set, the chart creates and owns that ConfigMap without a `GroupPrefix`: a value added by hand goes with the ConfigMap once `rancherProjectID` is cleared or the chart is uninstalled. Without `rancherProjectID` the chart creates no ConfigMap, and one made by hand makes a later chart upgrade that sets `rancherProjectID` fail, because Helm does not take over objects it did not create.
- **Keycloak groups of the same name**: in OtterScale a group name stands for a client role only while the dashboard client's token carries no `groups` claim. The OtterScale server puts the entries of the token's `groups` claim under the same prefix as the client roles. With a group-membership mapper on that client, a Keycloak group that the claim lists under the same name gets the same access as the client role, including updating and deleting the workspace when the group is an admin.
- **Harbor**: each group also becomes a group member of the workspace's Harbor project, under its `subject` without the prefix, with the same role mapping as members: `admin` is Project Admin, `edit` is Developer and `view` is Guest. The operator manages the project's members as a whole, so users and groups not in the workspace are removed. It syncs the RoleBindings before it turns to Harbor, so access in the cluster is granted and revoked while Harbor is down or rejects the operator's credentials; the workspace then reports `Ready` as `False` until Harbor answers.
- **Harbor members that fail to sync**: when Harbor fails to add, re-role or remove a member, the operator syncs the other members, sets the workspace's `Ready` condition to `False` with the reason `HarborMembersFailed`, raises a `Warning` event of the same reason that carries the errors, and retries. The `Ready` message names the failed members. It lists failed removals in a sentence of their own, because such a member is no longer in the workspace and still has access to the project. Each list names at most ten members and gives the total when there are more.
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
