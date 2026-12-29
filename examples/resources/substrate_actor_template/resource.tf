locals {
  # An ActorTemplate in JSON, without its metadata and status.
  workspace = jsonencode({
    containers = [{
      name  = "main"
      image = "registry.example.com/workspace@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
      wakeupProbe = {
        httpGet = { port = 80 }
      }
    }]
    resources = {
      limits = { cpuMillicores = 500, memoryBytes = 536870912 }
    }
  })
}

resource "substrate_actor_template" "example" {
  atespace = "team-a"

  # Templates are immutable: other content needs another name.
  name      = "workspace-${substr(sha256(local.workspace), 0, 8)}"
  spec_json = local.workspace

  lifecycle {
    create_before_destroy = true
  }
}
