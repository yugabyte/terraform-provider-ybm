resource "ybm_read_replicas" "example_read_replica" {
  read_replicas_info = [
    {
      cloud_type   = "GCP"
      num_replicas = 1
      num_nodes    = 1
      region       = "us-east4"
      vpc_id       = ybm_vpc.example-vpc.vpc_id
      node_config = {
        num_cores    = 2
        disk_size_gb = 10
      }
    }
  ]
  primary_cluster_id = "example-primary-cluster-id"
}
