# Auth0 for ritesh sign-in: an API for the terminal, an API for MCP, a
# browser client, an organization, and an Action that adds roles to access
# tokens. `tofu output -raw oidc_config` prints the server's oidc config.
#
# The provider reads AUTH0_DOMAIN, AUTH0_CLIENT_ID, and AUTH0_CLIENT_SECRET
# (a machine-to-machine client authorized for the Management API).

terraform {
  required_version = ">= 1.8"
  required_providers {
    auth0 = {
      source  = "auth0/auth0"
      version = "1.64.0"
    }
  }
}

provider "auth0" {}

variable "page" {
  description = "The terminal page's URL without query or fragment, such as https://hub.example/. Sign-in returns and sign-out lands here."
  type        = string
}

variable "api" {
  description = "The terminal's API identifier: the audience the browser asks for."
  type        = string
}

variable "mcp" {
  description = "The MCP endpoint URL, used as the MCP API's identifier (the resource agents send)."
  type        = string
}

variable "organization" {
  description = "The first organization's name, used in sign-in URLs and `login <organization>`."
  type        = string
}

variable "connection" {
  description = "The connection people sign in with."
  type        = string
  default     = "Username-Password-Authentication"
}

variable "agent_callbacks" {
  description = "Redirect URIs of the preregistered agent client, such as http://127.0.0.1:33418/callback."
  type        = list(string)
  default     = []
}

data "auth0_tenant" "current" {}

data "auth0_connection" "people" {
  name = var.connection
}

locals {
  issuer     = "https://${data.auth0_tenant.current.domain}/"
  roles      = "${var.api}/roles"
  origin     = regex("^https?://[^/]+", var.page)
  has_agents = length(var.agent_callbacks) > 0
}

# Tenant settings: tokens for the MCP API when an agent sends only resource
# (RFC 8707), organization names in sign-in URLs, and the end-session
# endpoint in discovery for sign-out. These change the whole tenant.
resource "auth0_tenant" "tenant" {
  resource_parameter_profile                    = "compatibility"
  allow_organization_name_in_authentication_api = true

  oidc_logout {
    rp_logout_end_session_endpoint_discovery = true
  }
}

# The APIs. RFC 9068 tokens carry typ at+jwt, which server/oidc requires.
resource "auth0_resource_server" "terminal" {
  name                 = "ritesh terminal"
  identifier           = var.api
  signing_alg          = "RS256"
  token_dialect        = "rfc9068_profile"
  token_lifetime       = 600
  allow_offline_access = true

  skip_consent_for_verifiable_first_party_clients = true
}

resource "auth0_resource_server" "mcp" {
  name                 = "ritesh MCP"
  identifier           = var.mcp
  signing_alg          = "RS256"
  token_dialect        = "rfc9068_profile"
  token_lifetime       = 600
  allow_offline_access = true

  skip_consent_for_verifiable_first_party_clients = true
}

# The browser client: public, PKCE, rotating refresh tokens with reuse
# detection.
resource "auth0_client" "browser" {
  name                = "ritesh terminal"
  app_type            = "spa"
  is_first_party      = true
  oidc_conformant     = true
  grant_types         = ["authorization_code", "refresh_token"]
  callbacks           = [var.page]
  allowed_logout_urls = [var.page]
  web_origins         = [local.origin]
  allowed_origins     = [local.origin]

  organization_usage            = "require"
  organization_require_behavior = "pre_login_prompt"

  refresh_token {
    rotation_type                = "rotating"
    expiration_type              = "expiring"
    leeway                       = 0
    token_lifetime               = 2592000
    infinite_token_lifetime      = false
    idle_token_lifetime          = 604800
    infinite_idle_token_lifetime = false
  }
}

resource "auth0_client_credentials" "browser" {
  client_id             = auth0_client.browser.client_id
  authentication_method = "none"
}

resource "auth0_client_grant" "browser" {
  client_id    = auth0_client.browser.client_id
  audience     = auth0_resource_server.terminal.identifier
  subject_type = "user"
  scopes       = []
}

resource "auth0_connection_client" "browser" {
  connection_id = data.auth0_connection.people.id
  client_id     = auth0_client.browser.client_id
}

# A preregistered agent client for MCP, made when agent_callbacks is set.
# Agents that register themselves need dynamic client registration or client
# ID metadata documents turned on in the tenant instead.
resource "auth0_client" "agent" {
  count           = local.has_agents ? 1 : 0
  name            = "ritesh MCP agent"
  app_type        = "native"
  is_first_party  = true
  oidc_conformant = true
  grant_types     = ["authorization_code", "refresh_token"]
  callbacks       = var.agent_callbacks

  organization_usage            = "require"
  organization_require_behavior = "pre_login_prompt"

  refresh_token {
    rotation_type                = "rotating"
    expiration_type              = "expiring"
    leeway                       = 0
    token_lifetime               = 2592000
    infinite_token_lifetime      = false
    idle_token_lifetime          = 604800
    infinite_idle_token_lifetime = false
  }
}

resource "auth0_client_credentials" "agent" {
  count                 = local.has_agents ? 1 : 0
  client_id             = auth0_client.agent[0].client_id
  authentication_method = "none"
}

resource "auth0_client_grant" "agent" {
  count        = local.has_agents ? 1 : 0
  client_id    = auth0_client.agent[0].client_id
  audience     = auth0_resource_server.mcp.identifier
  subject_type = "user"
  scopes       = []
}

resource "auth0_connection_client" "agent" {
  count         = local.has_agents ? 1 : 0
  connection_id = data.auth0_connection.people.id
  client_id     = auth0_client.agent[0].client_id
}

# The organization: its ID is the token's org_id, ritesh's tenant.
resource "auth0_organization" "first" {
  name         = var.organization
  display_name = var.organization
}

resource "auth0_organization_connection" "first" {
  organization_id = auth0_organization.first.id
  connection_id   = data.auth0_connection.people.id
}

# Roles, as assigned to the person in the organization, under a namespaced
# claim in the access token.
resource "auth0_action" "roles" {
  name    = "ritesh roles"
  runtime = "node22"
  deploy  = true
  code    = <<-EOT
    exports.onExecutePostLogin = async (event, api) => {
      if (event.authorization) {
        api.accessToken.setCustomClaim("${local.roles}", event.authorization.roles)
      }
    }
  EOT

  supported_triggers {
    id      = "post-login"
    version = "v3"
  }
}

resource "auth0_trigger_action" "roles" {
  trigger   = "post-login"
  action_id = auth0_action.roles.id
}

output "oidc_config" {
  description = "server/oidc config: rite.1 checks tokens for var.api, MCP for var.mcp."
  value = jsonencode({
    issuers = [{
      issuer    = local.issuer
      audiences = [var.api, var.mcp]
      tenant    = "org_id"
      claims    = { roles = local.roles }
      signin = {
        client       = auth0_client.browser.client_id
        audience     = var.api
        organization = "organization"
      }
    }]
  })
}

output "agent_client_id" {
  description = "The preregistered agent client, when agent_callbacks is set."
  value       = local.has_agents ? auth0_client.agent[0].client_id : null
}
