#!/usr/bin/env bash
# Generates docs/ from the provider's schema and examples/.
#
# tfplugindocs would download Terraform to read the schema. OpenTofu can print
# it as well, so it is taken from there. The generator finds a resource's files
# by removing the provider's name from the resource's, so it is given the
# resources' prefix, "substrate", not the repository's name.
set -euo pipefail
cd "$(dirname "$0")/.."

tofu=${TOFU:-tofu}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

"$tofu" fmt -recursive examples >/dev/null
go build -o "$tmp/terraform-provider-agent-substrate" .
cat >"$tmp/tofurc" <<EOF
provider_installation {
  dev_overrides { "dasslk/agent-substrate" = "$tmp" }
  direct {}
}
EOF
cat >"$tmp/main.tf" <<'EOF'
terraform {
  required_providers {
    substrate = { source = "dasslk/agent-substrate" }
  }
}
EOF
TF_CLI_CONFIG_FILE="$tmp/tofurc" "$tofu" -chdir="$tmp" providers schema -json |
  sed 's|"registry.opentofu.org/dasslk/agent-substrate"|"substrate"|' >"$tmp/schema.json"

for command in generate validate; do
  go tool tfplugindocs "$command" --provider-name substrate --providers-schema "$tmp/schema.json"
done
