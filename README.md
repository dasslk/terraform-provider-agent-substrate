# OpenTofu / Terraform provider for Agent Substrate

Manage the objects of [Agent Substrate](https://github.com/agent-substrate/substrate) that exist only in its
gRPC API, not in Kubernetes.

> Community provider, not affiliated with or endorsed by the Agent Substrate project.

**Status: early (v0.x).** Built against Substrate v1.1.0. Expect breaking changes before 1.0; see
the [releases](https://github.com/dasslk/terraform-provider-agent-substrate/releases).

| Resource | Description |
|---|---|
| `substrate_atespace` | An atespace |
| `substrate_atespace_access_policy` | Who has which role on an atespace; changes made by hand are undone |
| `substrate_actor_template` | An actor template; every change replaces it |
| `substrate_actor` | An actor, protected from deletion and from template changes by default |
| `substrate_egress_policy` | What an actor may reach; changes made by hand are undone |

It is made for unattended runs: what could lose an actor's data is an
error unless the configuration allows it. [DESIGN.md](DESIGN.md) explains how, and why.

## Installation

```hcl
terraform {
  required_providers {
    substrate = {
      source  = "dasslk/agent-substrate"
      version = "~> 0.1"
    }
  }
}
```

Keep the local name `substrate`: it is the prefix of the resources, so none of them needs a `provider`
argument.

## Connecting

The provider needs the server's address, the CA that signed its certificate, and a bearer token. In the
Substrate cluster, a pod gets the last two from a projected volume; see
[Pods in the Substrate cluster](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/authentication.md#pods-in-the-substrate-cluster).
Its namespace needs the label `ate.dev/api-access=true`.

| Argument | Environment variable |
|---|---|
| `endpoint` | `SUBSTRATE_ENDPOINT` |
| `server_name` | `SUBSTRATE_SERVER_NAME` |
| `ca_file` | `SUBSTRATE_CA_FILE` |
| `token_file` | `SUBSTRATE_TOKEN_FILE` |
| `preview` | `SUBSTRATE_PREVIEW` |

The token's principal needs a role in an
[access policy](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/authorization.md):
global owner to create atespaces.

## Development

`make test` runs all tests. They need OpenTofu, but no cluster: they run against an in-process server that
follows the rules of the real one. `make test-kind` creates, changes and deletes every resource on a real
Substrate; CI runs it on a kind cluster. `make lint` needs golangci-lint, and `make docs` regenerates `docs/`.

## License

[MPL-2.0](LICENSE)
