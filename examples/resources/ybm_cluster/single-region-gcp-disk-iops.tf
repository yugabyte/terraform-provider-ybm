variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}

resource "ybm_cluster" "single_region_disk_iops" {
  cluster_name = "single-region-disk-iops"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region       = "us-west1"
      num_nodes    = 3
      num_cores    = 4
      disk_size_gb = 100
      disk_iops    = 6000
      vpc_id       = ybm_vpc.example-vpc.vpc_id
    }
  ]
  cluster_tier    = "PAID"
  fault_tolerance = "ZONE"
  credentials = {
    username = "example_user"
    password = var.password
  }
}
