locals {
  # This module deploys Kommodity to manage Azure clusters, so the Azure provider
  # must be enabled for the embedded CAPZ/ASO controllers and CRDs to be reconciled.
  # Append "azure" to any explicitly-provided provider list that lacks it; an empty
  # value leaves Kommodity on its defaults (which already include azure).
  infrastructure_providers = (
    var.kommodity_container.infrastructure_providers != "" &&
    !contains([for p in split(",", var.kommodity_container.infrastructure_providers) : trimspace(p)], "azure")
    ? "${var.kommodity_container.infrastructure_providers},azure"
    : var.kommodity_container.infrastructure_providers
  )
}

# Resource Group
resource "azurerm_resource_group" "kommodity-resource-group" {
  name     = var.resource_group.name
  location = var.resource_group.location
}

# Networking resources for DB
resource "azurerm_virtual_network" "kommodity-vn" {
  name                = "${var.resource_group.name}-vn"
  location            = azurerm_resource_group.kommodity-resource-group.location
  resource_group_name = azurerm_resource_group.kommodity-resource-group.name
  address_space       = ["${var.virtual_network.address_space}"]

  depends_on = [azurerm_resource_group.kommodity-resource-group]
}

resource "azurerm_subnet" "kommodity-db-sn" {
  name                 = "${var.resource_group.name}-db-sn"
  resource_group_name  = azurerm_resource_group.kommodity-resource-group.name
  virtual_network_name = azurerm_virtual_network.kommodity-vn.name
  address_prefixes     = ["${var.virtual_network.database_subnet_prefix}"]
  service_endpoints    = ["Microsoft.Storage"]
  delegation {
    name = "fs"
    service_delegation {
      name = "Microsoft.DBforPostgreSQL/flexibleServers"
      actions = [
        "Microsoft.Network/virtualNetworks/subnets/join/action",
      ]
    }
  }

  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_virtual_network.kommodity-vn,
  ]
}

resource "azurerm_private_dns_zone" "kommodity-dns" {
  name                = "${var.resource_group.name}.postgres.database.azure.com"
  resource_group_name = azurerm_resource_group.kommodity-resource-group.name

  depends_on = [azurerm_resource_group.kommodity-resource-group]
}

resource "azurerm_private_dns_zone_virtual_network_link" "kommodity-dns-vnet-link" {
  name                  = "${azurerm_virtual_network.kommodity-vn.name}-link"
  private_dns_zone_name = azurerm_private_dns_zone.kommodity-dns.name
  virtual_network_id    = azurerm_virtual_network.kommodity-vn.id
  resource_group_name   = azurerm_resource_group.kommodity-resource-group.name
  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_virtual_network.kommodity-vn,
    azurerm_subnet.kommodity-db-sn,
    azurerm_private_dns_zone.kommodity-dns,
  ]
}

# Database
resource "random_password" "database-password" {
  length  = var.database_password.length
  special = var.database_password.special
}

resource "azurerm_management_lock" "this" {
  count = var.database.add_lock ? 1 : 0

  name       = "${azurerm_postgresql_flexible_server.kommodity-db.name}-lock"
  scope      = azurerm_postgresql_flexible_server.kommodity-db.id
  lock_level = "CanNotDelete"
  notes      = "Protect accidental deletion of PostgreSQL database resources"
}

resource "azurerm_postgresql_flexible_server" "kommodity-db" {
  name                          = "${var.resource_group.name}-db"
  resource_group_name           = azurerm_resource_group.kommodity-resource-group.name
  location                      = azurerm_resource_group.kommodity-resource-group.location
  version                       = var.database.version
  delegated_subnet_id           = azurerm_subnet.kommodity-db-sn.id
  private_dns_zone_id           = azurerm_private_dns_zone.kommodity-dns.id
  public_network_access_enabled = var.database.public_network_access_enabled
  administrator_login           = "kommodity"
  administrator_password        = random_password.database-password.result

  storage_mb   = var.database.storage_mb
  storage_tier = var.database.storage_tier

  sku_name = var.database.sku_name
  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_private_dns_zone_virtual_network_link.kommodity-dns-vnet-link,
  ]

  geo_redundant_backup_enabled = var.database.storage_georedundant_enabled

  dynamic "high_availability" {
    for_each = var.database.ha_enabled ? [""] : []

    content {
      mode = "ZoneRedundant"
    }
  }

  lifecycle {
    ignore_changes = [
      zone,
      high_availability.0.standby_availability_zone
    ]
  }
}

resource "azurerm_postgresql_flexible_server_database" "this" {
  name      = "kommodity"
  server_id = azurerm_postgresql_flexible_server.kommodity-db.id
  charset   = "UTF8"
  collation = var.database.collation

  depends_on = [azurerm_postgresql_flexible_server.kommodity-db]

  lifecycle {
    prevent_destroy = true
  }
}

# Log Analytics Workspace for Azure Monitor diagnostic settings
resource "azurerm_log_analytics_workspace" "kommodity-log-analytics" {
  name                = "${var.resource_group.name}-log-analytics"
  location            = azurerm_resource_group.kommodity-resource-group.location
  resource_group_name = azurerm_resource_group.kommodity-resource-group.name
  sku                 = var.log_analytics.workspace_sku
  retention_in_days   = var.log_analytics.workspace_retention

  depends_on = [azurerm_resource_group.kommodity-resource-group]
}

# Networking resources for Container App
resource "azurerm_subnet" "kommodity-container-sn" {
  name                 = "${var.resource_group.name}-container-sn"
  resource_group_name  = azurerm_resource_group.kommodity-resource-group.name
  virtual_network_name = azurerm_virtual_network.kommodity-vn.name
  address_prefixes     = ["${var.virtual_network.container_subnet_prefix}"]

  delegation {
    name = "Microsoft.App.environments"
    service_delegation {
      name    = "Microsoft.App/environments"
      actions = ["Microsoft.Network/virtualNetworks/subnets/join/action"]
    }
  }

  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_virtual_network.kommodity-vn,
  ]
}

# Stable egress: public IP + NAT gateway bound to the container subnet.
# Disabled by default; set var.nat_gateway.enabled = true to pin outbound traffic to one IP.
resource "azurerm_public_ip" "egress" {
  count               = var.nat_gateway.enabled ? 1 : 0
  name                = "${var.resource_group.name}-egress-pip"
  location            = azurerm_resource_group.kommodity-resource-group.location
  resource_group_name = azurerm_resource_group.kommodity-resource-group.name
  allocation_method   = "Static"
  sku                 = "Standard"
  zones               = var.nat_gateway.zone == null ? [] : [var.nat_gateway.zone]
}

resource "azurerm_nat_gateway" "this" {
  count                   = var.nat_gateway.enabled ? 1 : 0
  name                    = "${var.resource_group.name}-natgw"
  location                = azurerm_resource_group.kommodity-resource-group.location
  resource_group_name     = azurerm_resource_group.kommodity-resource-group.name
  sku_name                = "Standard"
  idle_timeout_in_minutes = var.nat_gateway.idle_timeout
  zones                   = var.nat_gateway.zone == null ? [] : [var.nat_gateway.zone]
}

resource "azurerm_nat_gateway_public_ip_association" "this" {
  count                = var.nat_gateway.enabled ? 1 : 0
  nat_gateway_id       = azurerm_nat_gateway.this[0].id
  public_ip_address_id = azurerm_public_ip.egress[0].id
}

resource "azurerm_subnet_nat_gateway_association" "container" {
  count          = var.nat_gateway.enabled ? 1 : 0
  subnet_id      = azurerm_subnet.kommodity-container-sn.id
  nat_gateway_id = azurerm_nat_gateway.this[0].id
}

resource "azurerm_container_app_environment" "kommodity-environment" {
  name                     = "${var.resource_group.name}-environment"
  location                 = azurerm_resource_group.kommodity-resource-group.location
  resource_group_name      = azurerm_resource_group.kommodity-resource-group.name
  logs_destination         = "azure-monitor"
  infrastructure_subnet_id = azurerm_subnet.kommodity-container-sn.id

  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_subnet.kommodity-container-sn,
  ]

  lifecycle {
    ignore_changes = [infrastructure_resource_group_name, workload_profile]
  }
}

resource "time_sleep" "wait_for_environment" {
  create_duration = "60s"
  triggers = {
    environment_id = azurerm_container_app_environment.kommodity-environment.id
  }
}

resource "azurerm_monitor_diagnostic_setting" "kommodity-environment" {
  name                           = "${var.resource_group.name}-environment-logs"
  target_resource_id             = azurerm_container_app_environment.kommodity-environment.id
  log_analytics_workspace_id     = azurerm_log_analytics_workspace.kommodity-log-analytics.id
  log_analytics_destination_type = "Dedicated"

  enabled_log {
    category = "ContainerAppConsoleLogs"
  }

  enabled_log {
    category = "ContainerAppSystemLogs"
  }

  enabled_metric {
    category = "AllMetrics"
  }

  depends_on = [
    azurerm_container_app_environment.kommodity-environment,
    azurerm_log_analytics_workspace.kommodity-log-analytics,
  ]
}

# Container App for kommodity service
resource "azurerm_container_app" "kommodity-app" {
  depends_on = [
    azurerm_resource_group.kommodity-resource-group,
    azurerm_container_app_environment.kommodity-environment,
    azurerm_postgresql_flexible_server_database.this,
    time_sleep.wait_for_environment,
  ]
  name                         = "${var.resource_group.name}-app"
  container_app_environment_id = azurerm_container_app_environment.kommodity-environment.id
  resource_group_name          = azurerm_resource_group.kommodity-resource-group.name
  revision_mode                = var.kommodity_container.revision_mode

  ingress {
    external_enabled = true
    target_port      = var.kommodity_container.port
    transport        = "http2"
    # traffic_weight block only applies when revision_mode is set to Multiple
    traffic_weight {
      percentage      = 100
      latest_revision = true
    }

    dynamic "ip_security_restriction" {
      for_each = var.ingress_ip_restrictions
      content {
        ip_address_range = ip_security_restriction.value.cidr
        action           = ip_security_restriction.value.action
        name             = ip_security_restriction.value.name
        description      = ip_security_restriction.value.description
      }
    }
  }

  template {
    min_replicas = var.kommodity_container.min_replicas
    max_replicas = var.kommodity_container.max_replicas
    container {
      name   = "${var.resource_group.name}-container"
      image  = "${var.kommodity_container.image_registry}:${var.kommodity_container.image_version}"
      cpu    = var.kommodity_container.cpu
      memory = var.kommodity_container.memory

      env {
        name  = "KOMMODITY_DB_URI"
        value = "postgres://${azurerm_postgresql_flexible_server.kommodity-db.administrator_login}:${random_password.database-password.result}@${azurerm_postgresql_flexible_server.kommodity-db.fqdn}:5432/kommodity?sslmode=${var.kommodity_container.ssl_mode}"
      }
      env {
        name  = "KOMMODITY_PORT"
        value = var.kommodity_container.port
      }
      env {
        name  = "KOMMODITY_INSECURE_DISABLE_AUTHENTICATION"
        value = var.kommodity_container.insecure_disable_authentication
      }
      env {
        name  = "KOMMODITY_DEVELOPMENT_MODE"
        value = var.kommodity_container.development_mode
      }
      env {
        name  = "KOMMODITY_KINE_URI"
        value = var.kommodity_container.kine_uri
      }
      env {
        name  = "LOG_FORMAT"
        value = var.kommodity_container.log_format
      }
      env {
        name  = "LOG_LEVEL"
        value = var.kommodity_container.log_level
      }
      env {
        name  = "KOMMODITY_OIDC_ISSUER_URL"
        value = var.oidc_configuration.issuer_url
      }
      env {
        name  = "KOMMODITY_OIDC_USERNAME_CLAIM"
        value = var.oidc_configuration.username_claim
      }
      env {
        name  = "KOMMODITY_OIDC_CLIENT_ID"
        value = var.oidc_configuration.client_id
      }
      env {
        name  = "KOMMODITY_BASE_URL"
        value = var.app_url
      }
      env {
        name  = "KOMMODITY_ADMIN_GROUP"
        value = var.oidc_configuration.admin_group
      }
      env {
        name  = "KOMMODITY_INFRASTRUCTURE_PROVIDERS"
        value = local.infrastructure_providers
      }
      env {
        name  = "KOMMODITY_GARBAGE_COLLECTOR_ENABLED"
        value = var.kommodity_container.garbage_collector_enabled
      }
      env {
        name  = "KOMMODITY_AUDIT_ENABLED"
        value = var.kommodity_container.audit_enabled
      }
      env {
        name  = "KOMMODITY_INSTANCE_NAME"
        value = var.kommodity_container.instance_name
      }
      env {
        name  = "KOMMODITY_CLUSTER_INFO_READERS"
        value = var.kommodity_container.cluster_info_readers
      }
      dynamic "env" {
        for_each = var.kommodity_container.azure_default_credential_secret != "" ? [var.kommodity_container.azure_default_credential_secret] : []
        content {
          name  = "KOMMODITY_AZURE_DEFAULT_CREDENTIAL_SECRET"
          value = env.value
        }
      }

      liveness_probe {
        transport     = "HTTP"
        port          = var.kommodity_container.port
        path          = "/livez"
        initial_delay = var.kommodity_container.liveness_probe_initial_delay_seconds
      }

      dynamic "startup_probe" {
        for_each = var.kommodity_container.startup_probe_enabled ? [1] : []
        content {
          transport               = "HTTP"
          port                    = var.kommodity_container.port
          path                    = "/livez"
          interval_seconds        = var.kommodity_container.startup_probe_interval_seconds
          failure_count_threshold = var.kommodity_container.startup_probe_failure_threshold
        }
      }
      readiness_probe {
        transport = "HTTP"
        port      = var.kommodity_container.port
        path      = "/readyz"
      }
    }
  }

  lifecycle {
    ignore_changes = [workload_profile_name]
  }
}

resource "azurerm_monitor_diagnostic_setting" "kommodity-app" {
  name                           = "${var.resource_group.name}-app-metrics"
  target_resource_id             = azurerm_container_app.kommodity-app.id
  log_analytics_workspace_id     = azurerm_log_analytics_workspace.kommodity-log-analytics.id
  log_analytics_destination_type = "Dedicated"

  enabled_metric {
    category = "AllMetrics"
  }

  depends_on = [
    azurerm_container_app.kommodity-app,
    azurerm_log_analytics_workspace.kommodity-log-analytics,
  ]
}

# Custom domain DNS + managed certificate for the Container App
locals {
  custom_domain_name = trimsuffix(regex("^(?:https?://)?(.*)$", var.app_url)[0], ".${var.dns.zone}") # e.g. https://kommodity.dev.example.com -> kommodity.dev
}

data "azurerm_dns_zone" "this" {
  provider            = azurerm.dns
  name                = var.dns.zone
  resource_group_name = var.dns.az_resource_group
}

resource "azurerm_dns_cname_record" "kommodity" {
  provider            = azurerm.dns
  name                = local.custom_domain_name
  zone_name           = data.azurerm_dns_zone.this.name
  resource_group_name = var.dns.az_resource_group
  ttl                 = var.dns.ttl
  record              = azurerm_container_app.kommodity-app.ingress[0].fqdn
}

resource "azurerm_management_lock" "cname_lock" {
  provider   = azurerm.dns
  name       = azurerm_dns_cname_record.kommodity.name
  scope      = azurerm_dns_cname_record.kommodity.id
  lock_level = "CanNotDelete"
  notes      = "Locked to prevent accidental deletion"
}

resource "azurerm_dns_txt_record" "verification" {
  provider            = azurerm.dns
  name                = "asuid.${local.custom_domain_name}"
  zone_name           = data.azurerm_dns_zone.this.name
  resource_group_name = var.dns.az_resource_group
  ttl                 = var.dns.ttl

  record {
    value = azurerm_container_app.kommodity-app.custom_domain_verification_id
  }
}

resource "azurerm_management_lock" "txt_lock" {
  provider   = azurerm.dns
  name       = azurerm_dns_txt_record.verification.name
  scope      = azurerm_dns_txt_record.verification.id
  lock_level = "CanNotDelete"
  notes      = "Locked to prevent accidental deletion"
}

resource "azurerm_container_app_custom_domain" "this" {
  name             = trimsuffix(azurerm_dns_cname_record.kommodity.fqdn, ".")
  container_app_id = azurerm_container_app.kommodity-app.id

  depends_on = [azurerm_dns_cname_record.kommodity, azurerm_dns_txt_record.verification]

  lifecycle {
    // When using an Azure created Managed Certificate these values must be added to ignore_changes to prevent resource recreation.
    ignore_changes = [certificate_binding_type, container_app_environment_certificate_id]
  }
}

resource "azurerm_container_app_environment_managed_certificate" "this" {
  name                         = trimsuffix(azurerm_dns_cname_record.kommodity.fqdn, ".")
  container_app_environment_id = azurerm_container_app_environment.kommodity-environment.id
  subject_name                 = trimsuffix(azurerm_dns_cname_record.kommodity.fqdn, ".")
  domain_control_validation    = "CNAME"

  depends_on = [azurerm_container_app_custom_domain.this, time_sleep.wait_for_environment]
}

resource "azapi_update_resource" "bind_cert" {
  type        = "Microsoft.App/containerApps@2024-03-01"
  resource_id = azurerm_container_app.kommodity-app.id
  body = {
    properties = {
      configuration = {
        ingress = {
          customDomains = [{
            name          = trimsuffix(azurerm_dns_cname_record.kommodity.fqdn, ".")
            bindingType   = "SniEnabled"
            certificateId = azurerm_container_app_environment_managed_certificate.this.id
          }]
        }
      }
    }
  }
  depends_on = [azurerm_container_app_environment_managed_certificate.this]
}
