mock_provider "azurerm" {}

mock_provider "azurerm" {
  alias = "dns"
}

mock_provider "azapi" {}

mock_provider "random" {}

mock_provider "time" {}

variables {
  resource_group = {
    name     = "test"
    location = "North Europe"
  }
  app_url = "https://kommodity.dev.example.com"
  dns = {
    zone              = "example.com"
    az_resource_group = "infra-dns"
  }
  oidc_configuration = {
    issuer_url  = "https://login.microsoftonline.com/tid/v2.0"
    client_id   = "cid"
    admin_group = "gid"
  }
}

run "validate" {
  command = plan
}

run "ingress_ip_restrictions_empty_default_allows_all" {
  command = plan

  assert {
    condition     = length(azurerm_container_app.kommodity-app.ingress[0].ip_security_restriction) == 0
    error_message = "Default (empty list) must produce no IP security restrictions."
  }
}

run "cluster_info_readers_reach_container_env" {
  command = plan

  variables {
    kommodity_container = {
      image_version        = "vtest"
      cluster_info_readers = "d084529c-b3ab-42da-8446-78c7dae58d39"
    }
  }

  assert {
    condition = contains(
      [for e in azurerm_container_app.kommodity-app.template[0].container[0].env : "${e.name}=${e.value}"],
      "KOMMODITY_CLUSTER_INFO_READERS=d084529c-b3ab-42da-8446-78c7dae58d39",
    )
    error_message = "cluster_info_readers must reach the container as KOMMODITY_CLUSTER_INFO_READERS."
  }
}

run "liveness_probe_initial_delay_reaches_probe" {
  command = plan

  variables {
    kommodity_container = {
      image_version                        = "vtest"
      liveness_probe_initial_delay_seconds = 60
    }
  }

  assert {
    condition     = azurerm_container_app.kommodity-app.template[0].container[0].liveness_probe[0].initial_delay == 60
    error_message = "liveness_probe_initial_delay_seconds must set the liveness probe initial_delay."
  }
}

run "startup_probe_defaults_applied" {
  command = plan

  variables {
    kommodity_container = {
      image_version = "vtest"
    }
  }

  assert {
    condition = alltrue([
      for p in azurerm_container_app.kommodity-app.template[0].container[0].startup_probe : true
    ]) && length(azurerm_container_app.kommodity-app.template[0].container[0].startup_probe) == 1
    error_message = "startup probe must be configured by default."
  }
}

run "startup_probe_disabled" {
  command = plan

  variables {
    kommodity_container = {
      image_version         = "vtest"
      startup_probe_enabled = false
    }
  }

  assert {
    condition     = length(azurerm_container_app.kommodity-app.template[0].container[0].startup_probe) == 0
    error_message = "startup_probe_enabled=false must remove the startup probe."
  }
}
