---
page_title: "ybm_cluster Resource - YugabyteDB Aeon"
description: |-
  The resource to create a YugabyteDB cluster. Use this resource to create both
  single- and multi-region clusters. You can also use this resource to bind allow lists to the cluster
  being created; restore previously taken backups to the cluster being created;
  and modify the backup schedule of the cluster being created.
---

# ybm_cluster (Resource)

The resource to create a YugabyteDB cluster. Use this resource to create both 
single- and multi-region clusters. You can also use this resource to bind allow lists to the cluster 
being created; restore previously taken backups to the cluster being created; 
and modify the backup schedule of the cluster being created.


## Example Usage

To create a single region cluster by using common credentials for both YSQL and YCQL API

```terraform
variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}

# Single Region Cluster
resource "ybm_cluster" "single_region_cluster" {
  cluster_name = "single-region-cluster"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    }
  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = ["example-allow-list-id-1", "example-allow-list-id-2"] #Optional
  fault_tolerance        = "ZONE"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50 #Optional
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    username = "example_user"
    password = var.password
  }

}
```

To create a single region cluster by using distinct credentials for both YSQL and YCQL API

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# Single Region Cluster
resource "ybm_cluster" "single_region_cluster" {
  cluster_name = "single-region-cluster"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    }
  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = ["example-allow-list-id-1", "example-allow-list-id-2"] #Optional
  fault_tolerance        = "ZONE"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50 #Optional
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }

}
```

To create a multi region cluster by using common credentials for both YSQL and YCQL API

```terraform
variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}

# Multi Region Cluster
resource "ybm_cluster" "multi_region_cluster" {
  cluster_name = "multi-region-cluster"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "asia-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "europe-central2"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    }
  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = ["example-allow-list-id-1", "example-allow-list-id-2"] #Optional
  restore_backup_id      = "example-backup-id"                                    #Optional
  fault_tolerance        = "REGION"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50 #Optional
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    username = "example_user"
    password = var.password
  }
}
```

To create a single region cluster in a dedicated VPC with public access

```terraform
# Cluster with single region

variable "password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

resource "ybm_vpc" "example-vpc" {
  name  = "example-vpc"
  cloud = "AWS"
  region_cidr_info = [
    {
      region = "us-east-1"
      cidr   = "10.231.0.0/24"
    }
  ]
}

resource "ybm_allow_list" "example_allow_list" {
  allow_list_name        = "allow-nobody"
  allow_list_description = "allow 192.168.0.1"
  cidr_list              = ["192.168.0.1/32"]
}


resource "ybm_cluster" "single_region_cluster" {
  cluster_name = "single-region-cluster"
  cloud_type   = "AWS"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region        = "us-east-1"
      num_nodes     = 1
      vpc_id        = ybm_vpc.example-vpc.vpc_id
      public_access = true
    }
  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = [ybm_allow_list.example_allow_list.allow_list_id]
  fault_tolerance        = "NONE"
  node_config = {
    num_cores    = 4
    disk_size_gb = 50
  }
  credentials = {
    username = "example_ysql_user"
    password = var.password
  }

}
```

To create a multi-region cluster which supports up to 2 domain faults (RF 5)

```terraform
variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}

# Multi Region Cluster
resource "ybm_cluster" "multi_region_cluster" {
  cluster_name = "multi-region-cluster"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "asia-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "europe-central2"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "us-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "us-west4"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    }

  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = ["example-allow-list-id-1", "example-allow-list-id-2"] #Optional
  restore_backup_id      = "example-backup-id"                                    #Optional
  fault_tolerance        = "REGION"
  num_faults_to_tolerate = 2
  node_config = {
    num_cores    = 2
    disk_size_gb = 50 #Optional
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    username = "example_user"
    password = var.password
  }
}
```

To create a multi region cluster by using distinct credentials for both YSQL and YCQL API

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# Multi Region Cluster
resource "ybm_cluster" "multi_region_cluster" {
  cluster_name = "multi-region-cluster"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "asia-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    },
    {
      region    = "europe-central2"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc.vpc_id #Optional
      #vpc_name = "example-vpc-name" #Optional You can also use the VPC Name in place of vpc_id
    }
  ]
  cluster_tier           = "PAID"
  cluster_allow_list_ids = ["example-allow-list-id-1", "example-allow-list-id-2"] #Optional
  restore_backup_id      = "example-backup-id"                                    #Optional
  fault_tolerance        = "REGION"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50 #Optional
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To create an AWS Cluster with Customer Managed Keys

```terraform
# EAR enabled single region cluster
# The same cmk_spec can be used for multi region/read replica clusters as well
# Encryption at rest is supported on clusters with database version 2.16.7.0 or later

variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

resource "ybm_cluster" "single_region" {
  cluster_name = "test-cluster-with-aws-cmk"
  # The cloud provider for the cluster is indepedent of the CMK Provider
  # eg. GCP cluster with AWS CMK is supported
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 6
    }
  ]
  cluster_tier = "PAID"
  # fault tolerance cannot be NONE for CMK enabled cluster
  fault_tolerance = "ZONE"

  cmk_spec = {
    provider_type = "AWS"
    aws_cmk_spec = {
      access_key = "AKIAIOSFODNN7EXAMPLE"
      secret_key = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
      arn_list = [
        "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
      ]
    }
    is_enabled = true
  }

  node_config = {
    num_cores    = 4
    disk_size_gb = 50
  }
  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To create a GCP Cluster with Customer Managed Keys

```terraform
# EAR enabled single region cluster
# The same cmk_spec can be used for multi region/read replica clusters as well
# Encryption at rest is supported on clusters with database version 2.16.7.0 or later

variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

resource "ybm_cluster" "single_region" {
  cluster_name = "test-cluster-with-gcp-cmk"
  # The cloud provider for the cluster is indepedent of the CMK Provider
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 6
    }
  ]
  cluster_tier = "PAID"
  # fault tolerance cannot be NONE for CMK enabled cluster
  fault_tolerance = "ZONE"

  cmk_spec = {
    provider_type = "GCP"
    gcp_cmk_spec = {
      location         = "global"
      key_ring_name    = "example_cmk_key_ring"
      key_name         = "example_cmk_key"
      protection_level = "software"
      gcp_service_account = {
        type                        = "service_account"
        project_id                  = "your-project-id"
        private_key_id              = "your-private-key-id"
        private_key                 = "-----BEGIN PRIVATE KEY-----\nYourPrivateRSAKey\n-----END PRIVATE KEY-----\n"
        client_email                = "your-service-account-email@your-project-id.iam.gserviceaccount.com"
        client_id                   = "your-client-id"
        auth_uri                    = "https://accounts.google.com/o/oauth2/auth"
        token_uri                   = "https://accounts.google.com/o/oauth2/token"
        auth_provider_x509_cert_url = "https://www.googleapis.com/oauth2/v1/certs"
        client_x509_cert_url        = "https://www.googleapis.com/.../your-service-account-email%40your-project-id.iam.gserviceaccount.com"
        universe_domain             = "googleapis.com"
    } }
    is_enabled = true
  }
  node_config = {
    num_cores    = 4
    disk_size_gb = 50
  }
  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To create an Azure Cluster

```terraform
variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}

resource "ybm_cluster" "single_region_cluster" {
  cluster_name = "single-region-cluster"
  cloud_type   = "AZURE"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "eastus"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id # Azure requires a VPC
      #vpc_name = "example-vpc-name" # You can also use the VPC Name in place of vpc_id
    }
  ]
  cluster_tier           = "PAID" # Azure only supports PAID tier
  cluster_allow_list_ids = []     # Optional
  fault_tolerance        = "ZONE"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    username = "example_user"
    password = var.password
  }

}
```

To create an Azure Cluster , VPC and service endpoint all together

```terraform
## Create an Azure VPC
resource "ybm_vpc" "example-vpc" {
  name  = "example-vpc"
  cloud = "AZURE"
  region_cidr_info = [
    {
      region = "eastus"
    }
  ]
}

variable "password" {
  type        = string
  description = "YSQL and YCQL Password."
  sensitive   = true
}


# Create single region cluster on Azure 
resource "ybm_cluster" "single_region_cluster" {
  cluster_name = "single-region-cluster"
  cloud_type   = "AZURE"
  cluster_type = "SYNCHRONOUS"
  cluster_region_info = [
    {
      region    = "eastus"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id # Azure requires a VPC
    }
  ]
  cluster_tier           = "PAID" # Azure only supports PAID tier
  cluster_allow_list_ids = []     # Optional
  fault_tolerance        = "ZONE"
  node_config = {
    num_cores    = 2
    disk_size_gb = 50
  }
  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 10
      time_interval_in_days    = 10
    }
  ] #Optional
  credentials = {
    username = "example_user"
    password = var.password
  }
  depends_on = [ybm_vpc.example-vpc]
}


# Create Private Service endpoint
resource "ybm_private_service_endpoint" "npsenonok-region" {
  cluster_id          = ybm_cluster.single_region_cluster.cluster_id
  region              = "eastus"
  security_principals = ["your_azure_subscriptions_id"]
  depends_on          = [ybm_cluster.single_region_cluster]
}
```


To create a single region SYNCHRONOUS cluster with backup replication

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# Single Region SYNCHRONOUS Cluster with Backup Replication
# This example shows how to configure backup replication for a single-region cluster
resource "ybm_cluster" "single_region_backup_replication" {
  cluster_name = "single-region-backup-replication"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "ZONE"

  # Backup replication configuration
  backup_replication_spec = {
    gcp_spec = {
      enabled = true
      sync_cluster_spec = {
        replication_config = {
          target = "my-backup-bucket"
        }
      }
    }
  }

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To create a multi-region SYNCHRONOUS cluster with backup replication

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# Multi-Region SYNCHRONOUS Cluster with Backup Replication
# For SYNCHRONOUS clusters, a backup region is automatically assigned
resource "ybm_cluster" "multi_region_sync_backup_replication" {
  cluster_name = "multi-region-sync-backup-replication"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-1.vpc_id
      num_cores = 2
    },
    {
      region    = "us-central1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-2.vpc_id
      num_cores = 2
    },
    {
      region    = "us-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-3.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "REGION"

  # Backup replication configuration
  # For SYNCHRONOUS clusters, all regions backup to the same GCS bucket present in the "backup region"
  backup_replication_spec = {
    gcp_spec = {
      enabled = true
      sync_cluster_spec = {
        replication_config = {
          target = "centralized-backup-bucket"
        }
      }
    }
  }

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To create a GEO_PARTITIONED cluster with region-specific backup replication (each region can have its own backup target)

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# GEO_PARTITIONED Cluster with Region-Specific Backup Replication
# Each region can have its own backup replication target
resource "ybm_cluster" "geo_partitioned_backup_replication" {
  cluster_name = "geo-partitioned-backup-replication"
  cloud_type   = "GCP"
  cluster_type = "GEO_PARTITIONED"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-1.vpc_id
      num_cores = 2
    },
    {
      region    = "asia-east1"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-2.vpc_id
      num_cores = 2
    },
    {
      region    = "europe-central2"
      num_nodes = 1
      vpc_id    = ybm_vpc.example-vpc-3.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "REGION"

  # Backup replication configuration
  # For GEO_PARTITIONED clusters, each region can have its own backup target
  backup_replication_spec = {
    gcp_spec = {
      enabled = true
      geo_partitioned_cluster_spec = {
        replication_configs = [
          {
            desired_region = "us-west1"
            target         = "us-west-backup-bucket"
          },
          {
            desired_region = "asia-east1"
            target         = "asia-east-backup-bucket"
          },
          {
            desired_region = "europe-central2"
            target         = "europe-central-backup-bucket"
          }
        ]
      }
    }
  }

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

To enable or disable backup replication on a cluster

```terraform
variable "ysql_password" {
  type        = string
  description = "YSQL Password."
  sensitive   = true
}

variable "ycql_password" {
  type        = string
  description = "YCQL Password."
  sensitive   = true
}

# Example: Cluster with Backup Replication Initially Disabled
# You can enable backup replication later by setting enabled = true
resource "ybm_cluster" "cluster_with_backup_replication_disabled" {
  cluster_name = "cluster-backup-replication-disabled"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "ZONE"

  # Backup replication is disabled
  backup_replication_spec = {
    gcp_spec = {
      enabled = false
    }
  }

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}

# Example: Enable Backup Replication Later
# To enable backup replication, update the configuration:
# 1. Set enabled = true
# 2. Provide the sync_cluster_spec or geo_partitioned_cluster_spec with target bucket
resource "ybm_cluster" "cluster_with_backup_replication_enabled" {
  cluster_name = "cluster-backup-replication-enabled"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "ZONE"

  # Backup replication is enabled with target bucket
  backup_replication_spec = {
    gcp_spec = {
      enabled = true
      sync_cluster_spec = {
        replication_config = {
          target = "my-backup-bucket"
        }
      }
    }
  }

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}

# Example: Cluster without backup_replication_spec block
# If you don't specify backup_replication_spec, backup replication will not be configured
resource "ybm_cluster" "cluster_without_backup_replication" {
  cluster_name = "cluster-without-backup-replication"
  cloud_type   = "GCP"
  cluster_type = "SYNCHRONOUS"
  cluster_tier = "PAID"

  cluster_region_info = [
    {
      region    = "us-west1"
      num_nodes = 3
      vpc_id    = ybm_vpc.example-vpc.vpc_id
      num_cores = 2
    }
  ]

  cluster_allow_list_ids = ["example-allow-list-id"]
  fault_tolerance        = "ZONE"

  # No backup_replication_spec block - backup replication is not configured

  backup_schedules = [
    {
      state                    = "ACTIVE"
      retention_period_in_days = 30
      time_interval_in_days    = 7
    }
  ]

  credentials = {
    ysql_username = "example_ysql_user"
    ysql_password = var.ysql_password
    ycql_username = "example_ycql_user"
    ycql_password = var.ycql_password
  }
}
```

### Disk IOPS

Set `disk_iops` in `cluster_region_info` to change the disk IOPS of a region's nodes. PAID clusters support it on these disk types:

| Cloud | Disk type          | Range          |
| ----- | ------------------ | -------------- |
| AWS   | gp3                | 3000 to 16000  |
| GCP   | Hyperdisk Balanced | 3000 to 160000 |
| Azure | Premium SSD v2     | 3000 to 80000  |

The value must be a multiple of 1000. The disk size and number of vCPUs can lower the maximum. You can't set `disk_iops` on GCP and Azure nodes that use other disk types, and custom disk IOPS on GCP and Azure may not be enabled for your account yet. Disk throughput follows from the IOPS and can't be set.

After you change a cluster's disk IOPS, you must wait several hours before you can change them again.

If you don't set `disk_iops`, YugabyteDB Aeon chooses the value, which may not be a multiple of 1000. Don't set `disk_iops = 0` on GCP or Azure, for example in a configuration generated by an import. Leave it out instead.

```terraform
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
```

### Backup schedules

A cluster has one backup schedule. To customize it, set these fields in `backup_schedules`:

- `state` and `retention_period_in_days`: both are required when `backup_schedules` is set.
- `cron_expression` or `time_interval_in_days`: how often to take a full backup. Set exactly one of them. Full backups must be 1 to 31 days apart.
- `incremental_interval_in_mins`: optional, and works with either of the two. Incremental backups run at this interval between full backups. It must be at least 60 and shorter than the time between full backups. If you omit it, only full backups are taken.

`cron_expression` is a five-field UNIX cron expression, evaluated in UTC:

| Field        | Values                   |
| ------------ | ------------------------ |
| Minute       | 0-59                     |
| Hour         | 0-23                     |
| Day of month | 1-31                     |
| Month        | 1-12                     |
| Day of week  | 0-7 (0 and 7 are Sunday) |

For example, `0 2 * * 0` runs every Sunday at 02:00 UTC, and `30 1 * * 1,4` runs every Monday and Thursday at 01:30 UTC.

```terraform
# Full backup every Sunday at 02:00 UTC, with an incremental backup every 4 hours in between
backup_schedules = [
  {
    state                    = "ACTIVE"
    retention_period_in_days = 14
    cron_expression          = "0 2 * * 0"
    #time_interval_in_days = 7 # Use in place of cron_expression to take a full backup every 7 days
    incremental_interval_in_mins = 240 #Optional
  }
]
```

### Autoscaler drift handling

When a region has an ACTIVE autoscaler policy, set `ignore_num_nodes_changes = true` on the corresponding `cluster_region_info` entry. This prevents node count changes made by the autoscaler from being treated as Terraform drift.

`terraform plan` warns about each region that has an ACTIVE policy, or activates one, without this setting.

Setting `ignore_num_nodes_changes = true` does not prevent intentional node count changes made in the Terraform configuration. If `num_nodes` is explicitly changed in the configuration, Terraform will apply the new value.

To resume managing `num_nodes` with Terraform, set `ignore_num_nodes_changes = false` and review the resulting Terraform plan before applying.

```terraform
# Example: ignore autoscaler-driven num_nodes drift for a region under autoscaling.
#
# When ybm_autoscaler_policy.status = "ACTIVE", set ignore_num_nodes_changes = true
# on the matching ybm_cluster region. This prevents autoscaler-driven runtime
# num_nodes changes from being treated as Terraform drift.
#
# Explicit num_nodes changes made in the Terraform configuration are still applied.
#
# Resizing outside the currently active autoscaling policy [min, max] requires
# two applies:
# 1) update the policy min/max and run terraform apply
# 2) update the cluster num_nodes and run terraform apply again
resource "ybm_cluster" "example_autoscaler_drift" {
  cluster_name    = "example-autoscaler-drift"
  cluster_type    = "SYNCHRONOUS"
  cloud_type      = "GCP"
  cluster_tier    = "PAID"
  fault_tolerance = "NODE"
  database_track  = "Stable"

  cluster_region_info = [
    {
      region                   = "us-west1"
      num_nodes                = 3
      ignore_num_nodes_changes = true
      num_cores                = 4
      disk_size_gb             = 50
    },
    {
      region    = "asia-east1"
      num_nodes = 1
      num_cores = 4
    }
  ]
}

resource "ybm_autoscaler_policy" "example_us_west1" {
  cluster_id = ybm_cluster.example_autoscaler_drift.cluster_id
  region     = "us-west1"
  type       = "PRIMARY"
  status     = "ACTIVE"
  min        = 3
  max        = 9
}
```

~> **Note:** When resizing a region to a node count outside the currently active autoscaling policy range, first update and apply the `ybm_autoscaler_policy` `min`/`max`. Then update `cluster_region_info[].num_nodes` and apply again. The cluster resize must be within the active policy range.

<!-- schema generated by tfplugindocs -->
## Schema

### Required

- `cluster_name` (String) The name of the cluster.
- `cluster_region_info` (Attributes List) (see [below for nested schema](#nestedatt--cluster_region_info))
- `cluster_tier` (String) FREE (Sandbox) or PAID (Dedicated).
- `cluster_type` (String) The type of the cluster. SYNCHRONOUS or GEO_PARTITIONED

### Optional

- `backup_replication_spec` (Attributes) Configuration for backup replication. Enables replication of cluster backups to offsite buckets. (see [below for nested schema](#nestedatt--backup_replication_spec))
- `backup_schedules` (Attributes List) The backup schedule of the cluster. Only one schedule is supported. When set, state, retention_period_in_days, and either cron_expression or time_interval_in_days are required. (see [below for nested schema](#nestedatt--backup_schedules))
- `cloud_type` (String) The cloud provider where the cluster is deployed: AWS, AZURE or GCP.
- `cluster_allow_list_ids` (List of String) List of IDs of the allow lists assigned to the cluster.
- `cmk_spec` (Attributes) KMS Provider Configuration. (see [below for nested schema](#nestedatt--cmk_spec))
- `credentials` (Attributes) Credentials to be used by the database. Required only at the time of creation. Please provide 'username' and 'password' 
(which would be used in common for both YSQL and YCQL) OR all of 'ysql_username',
'ysql_password', 'ycql_username' and 'ycql_password' but not a mix of both. (see [below for nested schema](#nestedatt--credentials))
- `database_track` (String) Database software release track for the cluster. Supported values are `Extended` and `Rapid`.

> **Note:** Deprecated track names are still accepted for backward compatibility, but should be updated in configuration.
> - `Production` and `Innovation` are deprecated in favor of `Extended`.
> - `Preview` and `Early Access` are deprecated in favor of `Rapid`.
- `desired_connection_pooling_state` (String) The desired connection pooling state of the cluster, Enabled or Disabled. Can be used during or after cluster creation.
- `desired_state` (String) The desired state of the cluster, Active or Paused. This parameter can be used to pause/resume a cluster.
- `enterprise_security` (Boolean) Set to true to enable the advanced security profile (enterprise security) on the cluster. Optional; defaults to false. This value cannot be modified after the cluster is created.
- `fault_tolerance` (String) The fault tolerance of the cluster. NONE, NODE, ZONE or REGION.
- `is_multi_cloud` (Boolean) Set to true to deploy a cluster that spans multiple cloud providers. Optional; defaults to false. This value cannot be modified after the cluster is created.
- `node_config` (Attributes, Deprecated) (see [below for nested schema](#nestedatt--node_config))
- `num_faults_to_tolerate` (Number) The number of domain faults the cluster can tolerate. 0 for NONE, 1 for ZONE and [1-3] for NODE and REGION
- `restore_backup_id` (String, Deprecated) The ID of the backup to be restored to the cluster.

### Read-Only

- `account_id` (String) The ID of the account this cluster belongs to.
- `cluster_certificate` (String) The certificate used to connect to the cluster.
- `cluster_endpoints` (Map of String, Deprecated) The endpoints used to connect to the cluster.
- `cluster_id` (String) The ID of the cluster. Created automatically when a cluster is created. Used to get a specific cluster.
- `cluster_info` (Attributes) (see [below for nested schema](#nestedatt--cluster_info))
- `cluster_version` (String)
- `endpoints` (Attributes List) The endpoints used to connect to the cluster. (see [below for nested schema](#nestedatt--endpoints))
- `project_id` (String) The ID of the project this cluster belongs to.

<a id="nestedatt--cluster_region_info"></a>
### Nested Schema for `cluster_region_info`

Required:

- `num_nodes` (Number)
- `region` (String)

Optional:

- `disk_iops` (Number) The disk IOPS of each node in the region. Can be set on AWS clusters, on GCP clusters whose nodes use Hyperdisk Balanced disks, and on Azure clusters whose nodes use Premium SSD v2 disks. Must be a multiple of 1000 and at least 3000. The maximum depends on the cloud, disk size and number of vCPUs. If unset, YugabyteDB Aeon chooses the value. 0 when the disk type has no configurable IOPS.
- `disk_size_gb` (Number) Disk size of the nodes of the region.
- `ignore_num_nodes_changes` (Boolean) When true, Terraform ignores num_nodes changes made outside Terraform, such as changes made by an ACTIVE autoscaler policy. Explicit num_nodes changes in the Terraform configuration are still applied. Set this to true for regions managed by an ACTIVE autoscaler policy.
- `is_default` (Boolean)
- `is_preferred` (Boolean)
- `num_cores` (Number) Number of CPU cores in the nodes of the region.
- `num_zones` (Number) Number of zones in the region.
- `public_access` (Boolean)
- `vpc_id` (String) The YugabyteDB Aeon ID of the VPC to deploy the region in, for example `ybm_vpc.<name>.vpc_id`. This is not the VPC ID assigned by the cloud provider. To identify the VPC by name, use vpc_name instead. You can't set both.
- `vpc_name` (String) The YugabyteDB Aeon name of the VPC to deploy the region in, for example `ybm_vpc.<name>.name`. Alternative to vpc_id. You can't set both.

Read-Only:

- `backup_region` (Boolean) Indicates whether cluster backup data will be stored in this region.
- `backup_replication_gcp_target` (String) GCS bucket name for backup replication target


<a id="nestedatt--backup_replication_spec"></a>
### Nested Schema for `backup_replication_spec`

Optional:

- `gcp_spec` (Attributes) GCP-specific backup replication configuration. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec))

<a id="nestedatt--backup_replication_spec--gcp_spec"></a>
### Nested Schema for `backup_replication_spec.gcp_spec`

Optional:

- `enabled` (Boolean) Whether GCP backup replication is enabled for this cluster.
- `geo_partitioned_cluster_spec` (Attributes) Backup replication configuration for GEO_PARTITIONED clusters. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec))
- `sync_cluster_spec` (Attributes) Backup replication configuration for SYNCHRONOUS clusters. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec))

<a id="nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.geo_partitioned_cluster_spec`

Optional:

- `replication_configs` (Attributes List) List of replication configurations, one for each region in the geo-partitioned cluster. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--replication_configs))

Read-Only:

- `configs_set_for_expiry` (Attributes List) List of replication configurations that are set to expire. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--configs_set_for_expiry))

<a id="nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--replication_configs"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.geo_partitioned_cluster_spec.replication_configs`

Required:

- `desired_region` (String) The region name for this replication configuration. Must match one of the cluster's regions.
- `target` (String) The GCS bucket name where backups for this region will be replicated.

Read-Only:

- `config_state` (String) The current state of the replication configuration (e.g., ENABLED, DISABLED etc.).
- `expiry_on` (String) Timestamp when this replication configuration expires, if applicable.
- `id` (String) Unique identifier for the replication configuration.
- `latest_transfer_operation_details` (Attributes) Details about the most recent backup transfer operation. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--replication_configs--latest_transfer_operation_details))
- `next_transfer_operation_time` (String) Timestamp of the next scheduled backup transfer operation.

<a id="nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--replication_configs--latest_transfer_operation_details"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.geo_partitioned_cluster_spec.replication_configs.latest_transfer_operation_details`

Read-Only:

- `end_time` (String) End time of the latest transfer operation.
- `start_time` (String) Start time of the latest transfer operation.
- `status` (String) Status of the latest transfer operation (e.g., SUCCESS, FAILED, IN_PROGRESS).



<a id="nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--configs_set_for_expiry"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.geo_partitioned_cluster_spec.configs_set_for_expiry`

Read-Only:

- `config_state` (String) The current state of the replication configuration (e.g., ACTIVE, PENDING, ERROR).
- `expiry_on` (String) Timestamp when this replication configuration expires.
- `id` (String) Unique identifier for the replication configuration.
- `latest_transfer_operation_details` (Attributes) Details about the most recent backup transfer operation. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--configs_set_for_expiry--latest_transfer_operation_details))
- `next_transfer_operation_time` (String) Timestamp of the next scheduled backup transfer operation.
- `region` (String) The region associated with this replication configuration.
- `target` (String) The GCS bucket name for this replication configuration.

<a id="nestedatt--backup_replication_spec--gcp_spec--geo_partitioned_cluster_spec--configs_set_for_expiry--latest_transfer_operation_details"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.geo_partitioned_cluster_spec.configs_set_for_expiry.latest_transfer_operation_details`

Read-Only:

- `end_time` (String) End time of the latest transfer operation.
- `start_time` (String) Start time of the latest transfer operation.
- `status` (String) Status of the latest transfer operation (e.g., SUCCESS, FAILED, IN_PROGRESS).




<a id="nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.sync_cluster_spec`

Required:

- `replication_config` (Attributes) Replication configuration specifying the target GCS bucket and status information. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--replication_config))

Read-Only:

- `configs_set_for_expiry` (Attributes List) List of replication configurations that are set to expire. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--configs_set_for_expiry))

<a id="nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--replication_config"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.sync_cluster_spec.replication_config`

Required:

- `target` (String) The GCS bucket name where backups will be replicated

Read-Only:

- `assigned_region` (String) The desginated backup region from where the backups will be replicated
- `config_state` (String) The current state of the replication configuration (e.g., ENABLED, DISABLED etc.).
- `expiry_on` (String) Timestamp when this replication configuration expires, if applicable.
- `id` (String) Unique identifier for the replication configuration.
- `latest_transfer_operation_details` (Attributes) Details about the most recent backup transfer operation. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--replication_config--latest_transfer_operation_details))
- `next_transfer_operation_time` (String) Timestamp of the next scheduled backup transfer operation.

<a id="nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--replication_config--latest_transfer_operation_details"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.sync_cluster_spec.replication_config.latest_transfer_operation_details`

Read-Only:

- `end_time` (String) End time of the latest transfer operation.
- `start_time` (String) Start time of the latest transfer operation.
- `status` (String) Status of the latest transfer operation (e.g., SUCCESS, FAILED, IN_PROGRESS).



<a id="nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--configs_set_for_expiry"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.sync_cluster_spec.configs_set_for_expiry`

Read-Only:

- `config_state` (String) The current state of the replication configuration (e.g., ENABLED, DISABLED etc.).
- `expiry_on` (String) Timestamp when this replication configuration expires.
- `id` (String) Unique identifier for the replication configuration.
- `latest_transfer_operation_details` (Attributes) Details about the most recent backup transfer operation. (see [below for nested schema](#nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--configs_set_for_expiry--latest_transfer_operation_details))
- `next_transfer_operation_time` (String) Timestamp of the next scheduled backup transfer operation.
- `region` (String) The region associated with this replication configuration.
- `target` (String) The GCS bucket name for this replication configuration

<a id="nestedatt--backup_replication_spec--gcp_spec--sync_cluster_spec--configs_set_for_expiry--latest_transfer_operation_details"></a>
### Nested Schema for `backup_replication_spec.gcp_spec.sync_cluster_spec.configs_set_for_expiry.latest_transfer_operation_details`

Read-Only:

- `end_time` (String) End time of the latest transfer operation.
- `start_time` (String) Start time of the latest transfer operation.
- `status` (String) Status of the latest transfer operation (e.g., SUCCESS, FAILED, IN_PROGRESS).






<a id="nestedatt--backup_schedules"></a>
### Nested Schema for `backup_schedules`

Optional:

- `backup_description` (String) The description of the backup schedule.
- `cron_expression` (String) The schedule of full backups, as a five-field UNIX cron expression (minute, hour, day of month, month, day of week) in UTC. For example, `0 2 * * 0` runs a full backup every Sunday at 02:00 UTC. Full backups must be 1 to 31 days apart. You can't set both cron_expression and time_interval_in_days.
- `incremental_interval_in_mins` (Number) The number of minutes between incremental backups, which run between the full backups set by cron_expression or time_interval_in_days. Must be at least 60 and shorter than the time between full backups. Omit it to take only full backups.
- `retention_period_in_days` (Number) The number of days to retain backups, up to 31. Required when backup_schedules is set.
- `schedule_id` (String) The ID of the backup schedule. Created automatically when the backup schedule is created. Used to get a specific backup schedule.
- `state` (String) The state of the backup schedule. Used to pause or resume the backup schedule. Valid values are ACTIVE or PAUSED. Required when backup_schedules is set.
- `time_interval_in_days` (Number) The number of days between full backups, from 1 to 31. You can't set both time_interval_in_days and cron_expression.
- `use_roles` (Boolean) Backup global YSQL roles in scheduled backups. Defaults to false.


<a id="nestedatt--cmk_spec"></a>
### Nested Schema for `cmk_spec`

Required:

- `is_enabled` (Boolean) Is Enabled
- `provider_type` (String) CMK Provider Type.

Optional:

- `aws_cmk_spec` (Attributes) AWS CMK Provider Configuration. (see [below for nested schema](#nestedatt--cmk_spec--aws_cmk_spec))
- `azure_cmk_spec` (Attributes) AZURE CMK Provider Configuration. (see [below for nested schema](#nestedatt--cmk_spec--azure_cmk_spec))
- `gcp_cmk_spec` (Attributes) GCP CMK Provider Configuration. (see [below for nested schema](#nestedatt--cmk_spec--gcp_cmk_spec))

<a id="nestedatt--cmk_spec--aws_cmk_spec"></a>
### Nested Schema for `cmk_spec.aws_cmk_spec`

Required:

- `access_key` (String) Access Key
- `arn_list` (List of String) AWS ARN List
- `secret_key` (String) Secret Key


<a id="nestedatt--cmk_spec--azure_cmk_spec"></a>
### Nested Schema for `cmk_spec.azure_cmk_spec`

Required:

- `client_id` (String) Azure Active Directory (AD) Client ID for Key Vault service principal.
- `client_secret` (String) Azure AD Client Secret for Key Vault service principal.
- `key_name` (String) Name of cryptographic key in Azure Key Vault.
- `key_vault_uri` (String) URI of Azure Key Vault storing cryptographic keys.
- `tenant_id` (String) Azure AD Tenant ID for Key Vault service principal.


<a id="nestedatt--cmk_spec--gcp_cmk_spec"></a>
### Nested Schema for `cmk_spec.gcp_cmk_spec`

Required:

- `gcp_service_account` (Attributes) GCP Service Account (see [below for nested schema](#nestedatt--cmk_spec--gcp_cmk_spec--gcp_service_account))
- `key_name` (String) Key Name
- `key_ring_name` (String) Key Ring Name
- `location` (String) Location
- `protection_level` (String) Key Protection Level

<a id="nestedatt--cmk_spec--gcp_cmk_spec--gcp_service_account"></a>
### Nested Schema for `cmk_spec.gcp_cmk_spec.gcp_service_account`

Required:

- `auth_provider_x509_cert_url` (String) Auth Provider X509 Cert URL
- `auth_uri` (String) Auth URI
- `client_email` (String) Client Email
- `client_id` (String) Client ID
- `client_x509_cert_url` (String) Client X509 Cert URL
- `private_key` (String) Private Key
- `private_key_id` (String) Private Key ID
- `project_id` (String) GCP Project ID
- `token_uri` (String) Token URI
- `type` (String) Service Account Type

Optional:

- `universe_domain` (String) Google Universe Domain




<a id="nestedatt--credentials"></a>
### Nested Schema for `credentials`

Optional:

- `password` (String, Sensitive) The password to be used for both YSQL and YCQL. Note that this will be stored in the state file.
- `username` (String) The username to be used for both YSQL and YCQL.
- `ycql_password` (String, Sensitive) YCQL password for the database. Note that this will be stored in the state file.
- `ycql_username` (String) YCQL username for the database.
- `ysql_password` (String, Sensitive) YSQL password for the database. Note that this will be stored in the state file.
- `ysql_username` (String) YSQL username for the database.


<a id="nestedatt--node_config"></a>
### Nested Schema for `node_config`

Optional:

- `disk_iops` (Number) The disk IOPS of each node. Can be set on AWS clusters, on GCP clusters whose nodes use Hyperdisk Balanced disks, and on Azure clusters whose nodes use Premium SSD v2 disks. Must be a multiple of 1000 and at least 3000. The maximum depends on the cloud, disk size and number of vCPUs. If unset, YugabyteDB Aeon chooses the value. 0 when the disk type has no configurable IOPS.
- `disk_size_gb` (Number) Disk size of the node.
- `num_cores` (Number) Number of CPU cores in the node.


<a id="nestedatt--cluster_info"></a>
### Nested Schema for `cluster_info`

Read-Only:

- `created_time` (String)
- `software_version` (String)
- `state` (String)
- `updated_time` (String)


<a id="nestedatt--endpoints"></a>
### Nested Schema for `endpoints`

Optional:

- `accessibility_type` (String) The accessibility type of the endpoint. PUBLIC or PRIVATE.
- `host` (String) The host of the endpoint.
- `region` (String) The region of the endpoint.

## Import

Import is supported using the following syntax:

```shell
# Cluster can be imported using the cluster id. 

# Example:
terraform import ybm_cluster.my_cluster_resource cluster_id
```
