# A shared PostgreSQL cluster in the account's storage pool
resource "ybm_amp_cluster" "example" {
  cluster_name = "orders"
  region       = "us-east-1"

  # Optional
  pg_version = 18

  # The main branch: PostgreSQL settings for every endpoint on it, and extensions,
  # which can be added in place but not removed
  main_branch = {
    pg_settings = {
      max_connections = "200"
    }
    extensions = ["vector"]
  }
}

# The read-write endpoint on main, which sets the cluster's password
resource "ybm_amp_endpoint" "primary" {
  cluster_name  = ybm_amp_cluster.example.cluster_name
  cluster_id    = ybm_amp_cluster.example.cluster_id
  endpoint_name = "primary"
  role          = "read_write"

  # An endpoint of a shared cluster is public: nlb_external or ingress_external
  connectivity_mode = "nlb_external"

  credentials = {
    password = var.pg_password # 8 to 128 printable ASCII characters
  }

  # Optional
  cpu           = "2"
  memory        = "16Gi" # at least 8Gi per vCPU
  allowed_cidrs = ["203.0.113.0/24"]
}

output "connection" {
  value = "postgresql://${ybm_amp_endpoint.primary.username}@${ybm_amp_endpoint.primary.host}:${ybm_amp_endpoint.primary.port}/${ybm_amp_endpoint.primary.database}"
}
