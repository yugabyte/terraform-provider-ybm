# A branch of a shared cluster, forked from main
resource "ybm_amp_branch" "dev" {
  cluster_name = ybm_amp_cluster.example.cluster_name
  cluster_id   = ybm_amp_cluster.example.cluster_id
  branch_name  = "dev"

  # AMP forks a branch from its parent's read_write endpoint. When that endpoint is created in the
  # same apply, refer to it here, so that the branch is created after it. Not needed when the
  # parent already has one.
  # The branch then depends on the endpoint: a targeted destroy of the endpoint destroys the branch
  # too. Remove this line once the branch exists to avoid that; removing it changes nothing in AMP.
  parent_endpoint_id = ybm_amp_endpoint.primary.endpoint_id

  # Optional; both can be changed in place, and extensions can only be added
  pg_settings = {
    work_mem = "128MB"
  }
  extensions = ["vector"]

  # Optional; how long the branch holds the right to write, and how often that is renewed
  write_lease = {
    ttl_ms        = 15000
    renew_seconds = 5
  }
}

# A branch forked from another branch at a given LSN, which needs no endpoint on that branch
resource "ybm_amp_branch" "feature" {
  cluster_name   = ybm_amp_cluster.example.cluster_name
  cluster_id     = ybm_amp_cluster.example.cluster_id
  branch_name    = "feature"
  parent_branch  = ybm_amp_branch.dev.branch_name
  fork_point_lsn = "0/16B3748"
}

# A branch of a cluster in a BYOC environment
resource "ybm_amp_branch" "byoc_dev" {
  environment_id = ybm_amp_byoc_cluster.example.environment_id
  storage_pool   = ybm_amp_byoc_cluster.example.storage_pool
  cluster_name   = ybm_amp_byoc_cluster.example.cluster_name
  cluster_id     = ybm_amp_byoc_cluster.example.cluster_id
  branch_name    = "dev"

  # The read_write endpoint on main of the BYOC cluster, when it is created in the same apply
  parent_endpoint_id = ybm_amp_endpoint.byoc_primary.endpoint_id
}
