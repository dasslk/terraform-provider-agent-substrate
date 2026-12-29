terraform {
  required_providers {
    # The local name must be "substrate", the prefix of the resources. Then no
    # resource needs a "provider" argument.
    substrate = {
      source = "dasslk/agent-substrate"
    }
  }
}

# In a pod with the projected volume from Substrate's authentication guide.
provider "substrate" {
  endpoint   = "api.ate-system.svc:443"
  ca_file    = "/var/run/ate/ca.crt"
  token_file = "/var/run/ate/token"
}
