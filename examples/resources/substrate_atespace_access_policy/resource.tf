resource "substrate_atespace_access_policy" "example" {
  atespace = substrate_atespace.example.name

  bindings = {
    owner  = ["user:system:serviceaccount:example:deployer"]
    editor = ["user:system:serviceaccount:example:ci"]
    viewer = ["user:alice@example.com", "user:bob@example.com"]
  }
}
