# OpenStack Drydock (Nova/KVM)

<a href="#contributors"><img src="https://img.shields.io/badge/all_contributors-0-orange.svg?style=flat-square" alt="All Contributors"></a>

Provisions Kubernetes nodes as OpenStack servers via hand-rolled REST calls to Keystone (auth), Nova (compute), Neutron (networking), Glance (images) and Cinder (data volumes) — no gophercloud dependency, pure Go like the other drydocks.

The deploy form's **template** is a Glance image ID or name. CPU/RAM come from the deploy form (mapped to the smallest fitting flavor unless pinned); extra disks become Cinder volumes attached to the server.

## Installation via HarborMaster CLI

Install this drydock into HarborMaster from its GitHub release
(SHA-256-verified) with one command:

```bash
harbormaster drydock install goharbormaster/drydock-openstack
# or by bare name via the plugin index (latest release):
harbormaster drydock install openstack
```

Requires the `drydocks:manage` permission on the HarborMaster server.
Afterwards the plugin appears in the Drydocks view with its connection
settings. Building from source is covered below.

## Prerequisites

1. A reachable Keystone v3 endpoint and a user with `compute:create` + `volume:create/attach` in the project.
2. A Glance image with systemd + SSH + containerd (cloud-init or static network config — nodes need a fixed IP HarborMaster can SSH to; see Networking).
3. A Neutron network the nodes attach to (created beforehand; the drydock only resolves it).

## Connection fields

| Field | Required | Description |
|---|---|---|
| `authURL` | yes (defaulted) | Keystone v3 endpoint, e.g. `https://cloud.example:5000/v3` |
| `username` / `password` | yes | Keystone user credentials |
| `projectName` | no | Project scope name (defaults to the username) |
| `userDomainName` / `projectDomainName` | no | Keystone domains (default `Default`) |
| `region` | no | Preferred catalog region (empty = any) |

Authentication is a Keystone v3 password token scoped to the project, cached per plugin process and refreshed on expiry/401. Service endpoints (compute/network/image/volume) come from the token catalog.

## Additional fields

| Field | Default | Description |
|---|---|---|
| `image` | — | Fallback image ID or Glance image name when the deploy form sets no template |
| `flavor` | smallest fitting | Nova flavor ID or name (empty = smallest flavor fitting the requested CPU/RAM) |
| `networks` (list field) | — (required) | Neutron network IDs/names, one per row — servers rotate round-robin across them by node number |
| `availabilityZones` (list field) | — | Nova availability zones rotated round-robin across nodes (empty = scheduler default) |
| `maxConcurrentVMOperations` | `1` | Host-level cap on parallel VM operations |

Per-node fields: `network` (per-node network override) and `volume` (explicit Cinder volume name for a data disk).

## Plugin settings (Settings → Drydocks)

`operationTimeoutSeconds` (300), `ipLookupTimeoutSeconds` (120), `ipPollIntervalSeconds` (3).

## Behavior & limitations

- **CreateVM** resolves flavor (smallest fitting unless pinned), image (Glance name → ID) and network (Neutron name → ID), posts the server with HarborMaster metadata tags, and polls until `ACTIVE` (Nova `ERROR` surfaces the fault message). Data disks (disk 1+) are Cinder volumes created in `available` state and attached (`/dev/vdX`). Re-running without `force` resumes (starts) the existing server; `force` deletes and recreates.
- **GetVMIP** polls the server's addresses, preferring a floating IP over a fixed one.
- **StopVM** issues `os-stop` and waits for `SHUTOFF`; **StartVM** issues `os-start`.
- **DeleteVM** deletes the server and its attached Cinder volumes.
- **Floating IPs are not allocated** (v1): nodes are reached at their fixed network IPs. For a control-plane VIP, pre-allocate/associate externally or use kube-vip on the nodes themselves.
- Root disk size comes from the flavor/image (ephemeral-backed by default); grow in the guest or use a volume-backed image.

## Build & install

Built by `cmd/tools/buildplugins` into `plugins/drydocks/<os>/<arch>/openstack.hdp` (+ this README as `openstack.md`) like every plugin, or upload the binary in the Drydocks view / `harbormaster drydock install`.


## Contributors

<!-- ALL-CONTRIBUTORS-LIST:START - Do not remove or modify this section -->
<!-- prettier-ignore-start -->
<!-- markdownlint-disable -->
<!-- markdownlint-restore -->
<!-- prettier-ignore-end -->

<!-- ALL-CONTRIBUTORS-LIST:END -->

This project follows the [all-contributors](https://github.com/all-contributors/all-contributors) specification. Contributions of any kind welcome!
