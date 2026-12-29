resource "substrate_actor" "example" {
  atespace = "team-a"
  name     = "workspace"
  template = substrate_actor_template.example.name

  # Pools need these labels to run this actor.
  worker_selector = {
    pool = "large"
  }

  # Another template loses the actor's memory and root filesystem. To allow the
  # change, write down the name of the new template:
  # allow_template_change_to = "workspace-0a1b2c3d"
}
