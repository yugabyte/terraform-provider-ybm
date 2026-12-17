# The read-write endpoint on main, which sets the cluster's password
resource "ybm_amp_endpoint" "primary" {
  cluster_name  = ybm_amp_cluster.example.cluster_name
  cluster_id    = ybm_amp_cluster.example.cluster_id
  endpoint_name = "primary"
  role          = "read_write"

  # An endpoint of a shared cluster is public: nlb_external or ingress_external.
  # Without allowed_cidrs it accepts connections from any address.
  connectivity_mode = "nlb_external"
  allowed_cidrs     = ["203.0.113.0/24"]

  credentials = {
    password = var.pg_password # 8 to 128 printable ASCII characters
  }
}

# A read-only replica of main
resource "ybm_amp_endpoint" "replica" {
  cluster_name      = ybm_amp_cluster.example.cluster_name
  cluster_id        = ybm_amp_cluster.example.cluster_id
  endpoint_name     = "replica"
  connectivity_mode = "nlb_external"
  allowed_cidrs     = ["203.0.113.0/24"]
  cpu               = "2"
  memory            = "16Gi"

  # Advanced storage settings; changing them restarts the endpoint
  pageserver_settings = {
    "tenant_config.pitr_interval" = "7 days"
  }
  safekeeper_settings = {
    heartbeat_timeout = "10s"
  }
}

# The read-write endpoint of a branch, which uses the cluster's password
resource "ybm_amp_endpoint" "dev" {
  cluster_name      = ybm_amp_cluster.example.cluster_name
  cluster_id        = ybm_amp_cluster.example.cluster_id
  branch_name       = ybm_amp_branch.dev.branch_name
  endpoint_name     = "rw"
  role              = "read_write"
  connectivity_mode = "ingress_external"
  allowed_cidrs     = ["203.0.113.0/24"]

  # Overrides the branch's settings for this endpoint
  pg_settings = {
    work_mem = "64MB"
  }
}

# An endpoint of a BYOC cluster, placed on tainted nodes and spread over zones
resource "ybm_amp_endpoint" "byoc_replica" {
  environment_id = ybm_amp_byoc_cluster.example.environment_id
  storage_pool   = ybm_amp_byoc_cluster.example.storage_pool
  cluster_name   = ybm_amp_byoc_cluster.example.cluster_name
  cluster_id     = ybm_amp_byoc_cluster.example.cluster_id
  endpoint_name  = "replica"

  tolerations = [{
    key      = "dedicated"
    operator = "Equal"
    value    = "postgres"
    effect   = "NoSchedule"
  }]

  topology_spread_constraints = [{
    max_skew           = 1
    topology_key       = "topology.kubernetes.io/zone"
    when_unsatisfiable = "ScheduleAnyway"
    label_selector = {
      # Every endpoint pod of the cluster carries this label
      match_labels = {
        "amp.yugabyte.com/cluster-id" = ybm_amp_byoc_cluster.example.cluster_id
      }
    }
  }]
}
