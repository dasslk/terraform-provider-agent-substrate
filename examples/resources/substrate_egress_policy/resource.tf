# Recommended when nobody watches the runs: a configuration and state of its
# own, which does not contain the actor.
resource "substrate_egress_policy" "example" {
  atespace = "team-a"
  actor    = "workspace"

  rules_json = jsonencode([
    {
      # HTTPS, with a credential that the actor itself never sees.
      https = {
        hostnames = ["api.example.com"]
        effects = {
          replaceHeaders = [{
            header        = "Authorization"
            prefix        = "Bearer "
            credentialUri = "ate-secret://k8s.io/example/team-a/api-token/value"
          }]
        }
      }
    },
    { http = { hostnames = ["*.example.org"], ports = { numbers = [80, 8080] } } },
    { tlsPassthrough = { hostnames = ["db.example.com"], ports = { numbers = [5432] } } },
  ])
}

# In the same configuration as the actor.
resource "substrate_egress_policy" "shared" {
  atespace   = substrate_actor.example.atespace
  actor      = substrate_actor.example.name
  rules_json = jsonencode([{ https = { hostnames = ["api.example.com"] } }])

  lifecycle {
    # The policy is deleted together with its actor.
    replace_triggered_by = [substrate_actor.example.uid]
  }
}
