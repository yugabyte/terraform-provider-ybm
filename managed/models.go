/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/yugabyte/terraform-provider-ybm/managed/util"
)

type Cluster struct {
	AccountID                     types.String           `tfsdk:"account_id"`
	ProjectID                     types.String           `tfsdk:"project_id"`
	ClusterID                     types.String           `tfsdk:"cluster_id"`
	ClusterName                   types.String           `tfsdk:"cluster_name"`
	CloudType                     types.String           `tfsdk:"cloud_type"`
	ClusterType                   types.String           `tfsdk:"cluster_type"`
	FaultTolerance                types.String           `tfsdk:"fault_tolerance"`
	NumFaultsToTolerate           types.Int64            `tfsdk:"num_faults_to_tolerate"`
	IsMultiCloud                  types.Bool             `tfsdk:"is_multi_cloud"`
	EnterpriseSecurity            types.Bool             `tfsdk:"enterprise_security"`
	ClusterRegionInfo             []RegionInfo           `tfsdk:"cluster_region_info"`
	DatabaseTrack                 types.String           `tfsdk:"database_track"`
	DesiredState                  types.String           `tfsdk:"desired_state"`
	DesiredConnectionPoolingState types.String           `tfsdk:"desired_connection_pooling_state"`
	ClusterTier                   types.String           `tfsdk:"cluster_tier"`
	ClusterAllowListIDs           []types.String         `tfsdk:"cluster_allow_list_ids"`
	RestoreBackupID               types.String           `tfsdk:"restore_backup_id"`
	NodeConfig                    *NodeConfig            `tfsdk:"node_config"`
	Credentials                   *Credentials           `tfsdk:"credentials"`
	ClusterInfo                   ClusterInfo            `tfsdk:"cluster_info"`
	ClusterVersion                types.String           `tfsdk:"cluster_version"`
	BackupSchedules               []BackupScheduleInfo   `tfsdk:"backup_schedules"`
	ClusterEndpoints              types.Map              `tfsdk:"cluster_endpoints"`
	ClusterEndpointsV2            []ClusterEndpoint      `tfsdk:"endpoints"`
	ClusterCertificate            types.String           `tfsdk:"cluster_certificate"`
	CMKSpec                       *CMKSpec               `tfsdk:"cmk_spec"`
	BackupReplicationSpec         *BackupReplicationSpec `tfsdk:"backup_replication_spec"`
}

type ClusterEndpoint struct {
	AccessibilityType types.String `tfsdk:"accessibility_type"`
	Host              types.String `tfsdk:"host"`
	Region            types.String `tfsdk:"region"`
}

type CMKSpec struct {
	ProviderType types.String  `tfsdk:"provider_type"`
	AWSCMKSpec   *AWSCMKSpec   `tfsdk:"aws_cmk_spec"`
	GCPCMKSpec   *GCPCMKSpec   `tfsdk:"gcp_cmk_spec"`
	AzureCMKSpec *AzureCMKSpec `tfsdk:"azure_cmk_spec"`
	IsEnabled    types.Bool    `tfsdk:"is_enabled"`
}

type AWSCMKSpec struct {
	AccessKey types.String   `tfsdk:"access_key"`
	SecretKey types.String   `tfsdk:"secret_key"`
	ARNList   []types.String `tfsdk:"arn_list"`
}

type GCPCMKSpec struct {
	KeyRingName       types.String      `tfsdk:"key_ring_name"`
	KeyName           types.String      `tfsdk:"key_name"`
	Location          types.String      `tfsdk:"location"`
	ProtectionLevel   types.String      `tfsdk:"protection_level"`
	GcpServiceAccount GCPServiceAccount `tfsdk:"gcp_service_account"`
}

type AzureCMKSpec struct {
	ClientID     types.String `tfsdk:"client_id"`
	ClientSecret types.String `tfsdk:"client_secret"`
	TenantID     types.String `tfsdk:"tenant_id"`
	KeyVaultUri  types.String `tfsdk:"key_vault_uri"`
	KeyName      types.String `tfsdk:"key_name"`
}

// emptyGCPServiceAccount is a service account whose every field is known and empty.
func emptyGCPServiceAccount() GCPServiceAccount {
	empty := types.StringValue("")
	return GCPServiceAccount{
		Type: empty, ProjectId: empty, PrivateKey: empty, PrivateKeyId: empty, ClientEmail: empty, ClientId: empty,
		AuthUri: empty, TokenUri: empty, AuthProviderX509CertUrl: empty, ClientX509CertUrl: empty, UniverseDomain: empty,
	}
}

type GCPServiceAccount struct {
	Type                    types.String `tfsdk:"type"`
	ProjectId               types.String `tfsdk:"project_id"`
	PrivateKey              types.String `tfsdk:"private_key"`
	PrivateKeyId            types.String `tfsdk:"private_key_id"`
	ClientEmail             types.String `tfsdk:"client_email"`
	ClientId                types.String `tfsdk:"client_id"`
	AuthUri                 types.String `tfsdk:"auth_uri"`
	TokenUri                types.String `tfsdk:"token_uri"`
	AuthProviderX509CertUrl types.String `tfsdk:"auth_provider_x509_cert_url"`
	ClientX509CertUrl       types.String `tfsdk:"client_x509_cert_url"`
	UniverseDomain          types.String `tfsdk:"universe_domain"`
}
type BackupScheduleInfo struct {
	State                     types.String `tfsdk:"state"`
	RetentionPeriodInDays     types.Int64  `tfsdk:"retention_period_in_days"`
	ScheduleID                types.String `tfsdk:"schedule_id"`
	BackupDescription         types.String `tfsdk:"backup_description"`
	CronExpression            types.String `tfsdk:"cron_expression"`
	TimeIntervalInDays        types.Int64  `tfsdk:"time_interval_in_days"`
	IncrementalIntervalInMins types.Int64  `tfsdk:"incremental_interval_in_mins"`
	UseRoles                  types.Bool   `tfsdk:"use_roles"`
}
type RegionInfo struct {
	Region                     types.String `tfsdk:"region"`
	NumNodes                   types.Int64  `tfsdk:"num_nodes"`
	IgnoreNumNodesChanges      types.Bool   `tfsdk:"ignore_num_nodes_changes"`
	NumCores                   types.Int64  `tfsdk:"num_cores"`
	NumZones                   types.Int64  `tfsdk:"num_zones"`
	DiskSizeGb                 types.Int64  `tfsdk:"disk_size_gb"`
	DiskIops                   types.Int64  `tfsdk:"disk_iops"`
	VPCID                      types.String `tfsdk:"vpc_id"`
	VPCName                    types.String `tfsdk:"vpc_name"`
	PublicAccess               types.Bool   `tfsdk:"public_access"`
	IsPreferred                types.Bool   `tfsdk:"is_preferred"`
	IsDefault                  types.Bool   `tfsdk:"is_default"`
	BackupReplicationGCPTarget types.String `tfsdk:"backup_replication_gcp_target"`
	BackupRegion               types.Bool   `tfsdk:"backup_region"`
}

type BackupReplicationSpec struct {
	GCPSpec *GcpBackupReplicationSpec `tfsdk:"gcp_spec"`
}

type GcpBackupReplicationSpec struct {
	Enabled                   types.Bool                           `tfsdk:"enabled"`
	SyncClusterSpec           *SyncClusterGcpBackupReplicationSpec `tfsdk:"sync_cluster_spec"`
	GeoPartitionedClusterSpec *GeoClusterGcpBackupReplicationSpec  `tfsdk:"geo_partitioned_cluster_spec"`
}

type SyncClusterGcpBackupReplicationSpec struct {
	ReplicationConfig   *SyncClusterGcpReplicationConfig   `tfsdk:"replication_config"`
	ConfigsSetForExpiry []GcpBackupReplicationExpiryConfig `tfsdk:"configs_set_for_expiry"`
}

type GeoClusterGcpBackupReplicationSpec struct {
	ReplicationConfigs  []GeoClusterGcpReplicationConfig   `tfsdk:"replication_configs"`
	ConfigsSetForExpiry []GcpBackupReplicationExpiryConfig `tfsdk:"configs_set_for_expiry"`
}

type GcpBackupReplicationBaseConfig struct {
	Target                         types.String                                        `tfsdk:"target"`
	ConfigState                    types.String                                        `tfsdk:"config_state"`
	ID                             types.String                                        `tfsdk:"id"`
	NextTransferOperationTime      types.String                                        `tfsdk:"next_transfer_operation_time"`
	LatestTransferOperationDetails *GcpBackupReplicationLatestTransferOperationDetails `tfsdk:"latest_transfer_operation_details"`
	ExpiryOn                       types.String                                        `tfsdk:"expiry_on"`
}

type SyncClusterGcpReplicationConfig struct {
	AssignedRegion                 types.String                                        `tfsdk:"assigned_region"`
	Target                         types.String                                        `tfsdk:"target"`
	ConfigState                    types.String                                        `tfsdk:"config_state"`
	ID                             types.String                                        `tfsdk:"id"`
	NextTransferOperationTime      types.String                                        `tfsdk:"next_transfer_operation_time"`
	LatestTransferOperationDetails *GcpBackupReplicationLatestTransferOperationDetails `tfsdk:"latest_transfer_operation_details"`
	ExpiryOn                       types.String                                        `tfsdk:"expiry_on"`
}

// For geo_partitioned_cluster_spec - includes desired_region
type GeoClusterGcpReplicationConfig struct {
	DesiredRegion                  types.String                                        `tfsdk:"desired_region"`
	Target                         types.String                                        `tfsdk:"target"`
	ConfigState                    types.String                                        `tfsdk:"config_state"`
	ID                             types.String                                        `tfsdk:"id"`
	NextTransferOperationTime      types.String                                        `tfsdk:"next_transfer_operation_time"`
	LatestTransferOperationDetails *GcpBackupReplicationLatestTransferOperationDetails `tfsdk:"latest_transfer_operation_details"`
	ExpiryOn                       types.String                                        `tfsdk:"expiry_on"`
}

type GcpBackupReplicationLatestTransferOperationDetails struct {
	StartTime types.String `tfsdk:"start_time"`
	EndTime   types.String `tfsdk:"end_time"`
	Status    types.String `tfsdk:"status"`
}

type GcpBackupReplicationExpiryConfig struct {
	Region                         types.String                                        `tfsdk:"region"`
	Target                         types.String                                        `tfsdk:"target"`
	ConfigState                    types.String                                        `tfsdk:"config_state"`
	ID                             types.String                                        `tfsdk:"id"`
	NextTransferOperationTime      types.String                                        `tfsdk:"next_transfer_operation_time"`
	LatestTransferOperationDetails *GcpBackupReplicationLatestTransferOperationDetails `tfsdk:"latest_transfer_operation_details"`
	ExpiryOn                       types.String                                        `tfsdk:"expiry_on"`
}

type NodeConfig struct {
	NumCores   types.Int64 `tfsdk:"num_cores"`
	DiskSizeGb types.Int64 `tfsdk:"disk_size_gb"`
	DiskIops   types.Int64 `tfsdk:"disk_iops"`
}

type Credentials struct {
	Username     types.String `tfsdk:"username"`
	Password     types.String `tfsdk:"password"`
	YSQLUsername types.String `tfsdk:"ysql_username"`
	YSQLPassword types.String `tfsdk:"ysql_password"`
	YCQLUsername types.String `tfsdk:"ycql_username"`
	YCQLPassword types.String `tfsdk:"ycql_password"`
}

type ClusterInfo struct {
	State           types.String `tfsdk:"state"`
	SoftwareVersion types.String `tfsdk:"software_version"`
	CreatedTime     types.String `tfsdk:"created_time"`
	UpdatedTime     types.String `tfsdk:"updated_time"`
}

type AllowList struct {
	AccountID            types.String   `tfsdk:"account_id"`
	ProjectID            types.String   `tfsdk:"project_id"`
	AllowListID          types.String   `tfsdk:"allow_list_id"`
	AllowListName        types.String   `tfsdk:"allow_list_name"`
	AllowListDescription types.String   `tfsdk:"allow_list_description"`
	CIDRList             []types.String `tfsdk:"cidr_list"`
	ClusterIDs           []types.String `tfsdk:"cluster_ids"`
}

type Backup struct {
	AccountID             types.String `tfsdk:"account_id"`
	ProjectID             types.String `tfsdk:"project_id"`
	ClusterID             types.String `tfsdk:"cluster_id"`
	BackupID              types.String `tfsdk:"backup_id"`
	BackupDescription     types.String `tfsdk:"backup_description"`
	RetentionPeriodInDays types.Int64  `tfsdk:"retention_period_in_days"`
	MostRecent            types.Bool   `tfsdk:"most_recent"`
	Timestamp             types.String `tfsdk:"timestamp"`
	UseRoles              types.Bool   `tfsdk:"use_roles"`
}

type BackupRestore struct {
	AccountID           types.String          `tfsdk:"account_id"`
	ProjectID           types.String          `tfsdk:"project_id"`
	BackupID            types.String          `tfsdk:"backup_id"`
	TargetClusterID     types.String          `tfsdk:"target_cluster_id"`
	UseRoles            types.Bool            `tfsdk:"use_roles"`
	YSQLDatabases       []types.String        `tfsdk:"ysql_databases"`
	YCQLKeyspaces       []types.String        `tfsdk:"ycql_keyspaces"`
	YSQLDatabasesRename []DatabaseRenameBlock `tfsdk:"ysql_databases_rename"`
	YCQLKeyspacesRename []DatabaseRenameBlock `tfsdk:"ycql_keyspaces_rename"`
	RestoreID           types.String          `tfsdk:"restore_id"`
}

type DatabaseRenameBlock struct {
	BackupDatabase  types.String `tfsdk:"backup_database"`
	RestoreDatabase types.String `tfsdk:"restore_database"`
}

type VPC struct {
	AccountID      types.String    `tfsdk:"account_id"`
	ProjectID      types.String    `tfsdk:"project_id"`
	VPCID          types.String    `tfsdk:"vpc_id"`
	Name           types.String    `tfsdk:"name"`
	Cloud          types.String    `tfsdk:"cloud"`
	GlobalCIDR     types.String    `tfsdk:"global_cidr"`
	ExternalVPCID  types.String    `tfsdk:"external_vpc_id"`
	RegionCIDRInfo []VPCRegionInfo `tfsdk:"region_cidr_info"`
}

type VPCRegionInfo struct {
	Region  types.String `tfsdk:"region"`
	CIDR    types.String `tfsdk:"cidr"`
	ZoneIDs types.List   `tfsdk:"zone_ids"`
	Zones   types.List   `tfsdk:"zones"`
}

type VPCZoneIDs struct {
	AccountID types.String `tfsdk:"account_id"`
	ProjectID types.String `tfsdk:"project_id"`
	Region    types.String `tfsdk:"region"`
	Zones     types.List   `tfsdk:"zones"`
	MaxZones  types.Int64  `tfsdk:"max_zones"`
}

type ReadReplicas struct {
	AccountID        types.String      `tfsdk:"account_id"`
	ProjectID        types.String      `tfsdk:"project_id"`
	ReadReplicasInfo []ReadReplicaInfo `tfsdk:"read_replicas_info"`
	PrimaryClusterID types.String      `tfsdk:"primary_cluster_id"`
}

type ReadReplicaInfo struct {
	CloudType   types.String `tfsdk:"cloud_type"`
	NumNodes    types.Int64  `tfsdk:"num_nodes"`
	NumReplicas types.Int64  `tfsdk:"num_replicas"`
	Region      types.String `tfsdk:"region"`
	VPCID       types.String `tfsdk:"vpc_id"`
	VPCName     types.String `tfsdk:"vpc_name"`
	NodeConfig  NodeConfig   `tfsdk:"node_config"`
	MultiZone   types.Bool   `tfsdk:"multi_zone"`
	Endpoint    types.String `tfsdk:"endpoint"`
}

type VPCPeering struct {
	AccountID          types.String       `tfsdk:"account_id"`
	ProjectID          types.String       `tfsdk:"project_id"`
	Name               types.String       `tfsdk:"name"`
	VPCPeeringID       types.String       `tfsdk:"vpc_peering_id"`
	YugabyteDBVPCID    types.String       `tfsdk:"yugabytedb_vpc_id"`
	ApplicationVPCInfo ApplicationVPCInfo `tfsdk:"application_vpc_info"`
	VPCPeeringState    types.String       `tfsdk:"vpc_peering_state"`
}

type ApplicationVPCInfo struct {
	Cloud     types.String `tfsdk:"cloud"`
	Project   types.String `tfsdk:"project"`
	AccountID types.String `tfsdk:"account_id"`
	Region    types.String `tfsdk:"region"`
	VPCID     types.String `tfsdk:"vpc_id"`
	CIDR      types.String `tfsdk:"cidr"`
}

type User struct {
	AccountID types.String `tfsdk:"account_id"`
	ProjectID types.String `tfsdk:"project_id"`
	Email     types.String `tfsdk:"email"`
	RoleName  types.String `tfsdk:"role_name"`
	UserName  types.String `tfsdk:"user_name"`
	UserState types.String `tfsdk:"user_state"`
	UserID    types.String `tfsdk:"user_id"`
}

type Role struct {
	AccountID               types.String     `tfsdk:"account_id"`
	ProjectID               types.String     `tfsdk:"project_id"`
	RoleID                  types.String     `tfsdk:"role_id"`
	RoleName                types.String     `tfsdk:"role_name"`
	RoleDescription         types.String     `tfsdk:"role_description"`
	PermissionList          []PermissionInfo `tfsdk:"permission_list"`
	EffectivePermissionList []PermissionInfo `tfsdk:"effective_permission_list"`
	Users                   []types.String   `tfsdk:"users"`
	ApiKeys                 []types.String   `tfsdk:"api_keys"`
}

type PermissionInfo struct {
	ResourceType    types.String   `tfsdk:"resource_type"`
	OperationGroups []types.String `tfsdk:"operation_groups"`
}

type PrivateServiceEndpoint struct {
	AccountID                types.String   `tfsdk:"account_id"`
	ProjectID                types.String   `tfsdk:"project_id"`
	ClusterID                types.String   `tfsdk:"cluster_id"`
	PrivateServiceEndpointID types.String   `tfsdk:"endpoint_id"`
	AvailabilityZones        []types.String `tfsdk:"availability_zones"`
	ServiceName              types.String   `tfsdk:"service_name"`
	ClusterRegionInfoId      types.String   `tfsdk:"cluster_region_info_id"`
	Region                   types.String   `tfsdk:"region"`
	SecurityPrincipals       []types.String `tfsdk:"security_principals"`
	Host                     types.String   `tfsdk:"host"`
	State                    types.String   `tfsdk:"state"`
}

type ApiKey struct {
	AccountID    types.String   `tfsdk:"account_id"`
	ProjectID    types.String   `tfsdk:"project_id"`
	Name         types.String   `tfsdk:"name"`
	ApiKey       types.String   `tfsdk:"api_key"`
	Duration     types.Int64    `tfsdk:"duration"`
	Unit         types.String   `tfsdk:"unit"`
	Description  types.String   `tfsdk:"description"`
	RoleName     types.String   `tfsdk:"role_name"`
	AllowListIDs []types.String `tfsdk:"allow_list_ids"`
	Status       types.String   `tfsdk:"status"`
	ApiKeyID     types.String   `tfsdk:"api_key_id"`
	Issuer       types.String   `tfsdk:"issuer"`
	LastUsed     types.String   `tfsdk:"last_used"`
	ExpiryTime   types.String   `tfsdk:"expiration"`
	CreatedAt    types.String   `tfsdk:"date_created"`
}

type MetricsExporter struct {
	AccountID     types.String   `tfsdk:"account_id"`
	ProjectID     types.String   `tfsdk:"project_id"`
	ConfigID      types.String   `tfsdk:"config_id"`
	ConfigName    types.String   `tfsdk:"config_name"`
	Type          types.String   `tfsdk:"type"`
	DataDogSpec   *DataDogSpec   `tfsdk:"datadog_spec"`
	GrafanaSpec   *GrafanaSpec   `tfsdk:"grafana_spec"`
	SumoLogicSpec *SumoLogicSpec `tfsdk:"sumologic_spec"`
}

type DataDogSpec struct {
	Site   types.String `tfsdk:"site"`
	ApiKey types.String `tfsdk:"api_key"`
}

type PrometheusSpec struct {
	Endpoint types.String `tfsdk:"endpoint"`
}

type VictoriaMetricsSpec struct {
	Endpoint types.String `tfsdk:"endpoint"`
}

type GrafanaSpec struct {
	AccessTokenPolicy types.String `tfsdk:"access_policy_token"`
	Zone              types.String `tfsdk:"zone"`
	InstanceId        types.String `tfsdk:"instance_id"`
	OrgSlug           types.String `tfsdk:"org_slug"`
}

type SumoLogicSpec struct {
	AccessKey         types.String `tfsdk:"access_key"`
	AccessId          types.String `tfsdk:"access_id"`
	InstallationToken types.String `tfsdk:"installation_token"`
}

type NewRelicSpec struct {
	Endpoint   types.String `tfsdk:"endpoint"`
	LicenseKey types.String `tfsdk:"license_key"`
}

type TsugaSpec struct {
	Endpoint types.String `tfsdk:"endpoint"`
	ApiToken types.String `tfsdk:"api_token"`
}

type MimirSpec struct {
	Endpoint types.String `tfsdk:"endpoint"`
	ApiToken types.String `tfsdk:"api_token"`
	OrgId    types.String `tfsdk:"org_id"`
}

type AwsS3Spec struct {
	BucketName        types.String `tfsdk:"bucket_name"`
	Region            types.String `tfsdk:"region"`
	AccessKeyId       types.String `tfsdk:"access_key_id"`
	SecretAccessKey   types.String `tfsdk:"secret_access_key"`
	PathPrefix        types.String `tfsdk:"path_prefix"`
	FilePrefix        types.String `tfsdk:"file_prefix"`
	PartitionStrategy types.String `tfsdk:"partition_strategy"`
}

func (d DataDogSpec) EncryptedKey() string {
	return util.ObfuscateString(d.ApiKey.ValueString())
}

func (g GrafanaSpec) EncryptedKey() string {
	return util.ObfuscateStringLenght(g.AccessTokenPolicy.ValueString(), 5)
}

func (s SumoLogicSpec) EncryptedKey(key string) string {
	switch key {

	case "access_key":
		return util.ObfuscateString(s.AccessKey.ValueString())
	case "access_id":
		return util.ObfuscateString(s.AccessId.ValueString())
	case "installation_token":
		return util.ObfuscateString(s.InstallationToken.ValueString())
	}
	return ""
}

func (d NewRelicSpec) EncryptedKey() string {
	return util.ObfuscateString(d.LicenseKey.ValueString())
}

func (a AwsS3Spec) EncryptedKey(key string) string {
	switch key {
	case "access_key_id":
		return util.ObfuscateString(a.AccessKeyId.ValueString())
	case "secret_access_key":
		return util.ObfuscateString(a.SecretAccessKey.ValueString())
	}
	return ""
}

type AssociateMetricsExporterCluster struct {
	AccountID   types.String `tfsdk:"account_id"`
	ProjectID   types.String `tfsdk:"project_id"`
	ConfigID    types.String `tfsdk:"config_id"`
	ConfigName  types.String `tfsdk:"config_name"`
	ClusterID   types.String `tfsdk:"cluster_id"`
	ClusterName types.String `tfsdk:"cluster_name"`
	ExportState types.String `tfsdk:"export_state"`
}

type DbAuditLoggingConfig struct {
	AccountID       types.String `tfsdk:"account_id"`
	ProjectID       types.String `tfsdk:"project_id"`
	ClusterID       types.String `tfsdk:"cluster_id"`
	ClusterName     types.String `tfsdk:"cluster_name"`
	IntegrationId   types.String `tfsdk:"integration_id"`
	IntegrationName types.String `tfsdk:"integration_name"`
	YsqlConfig      *YsqlConfig  `tfsdk:"ysql_config"`
	State           types.String `tfsdk:"state"`
	ConfigID        types.String `tfsdk:"config_id"`
}

type YsqlConfig struct {
	LogSettings      *LogSettings   `tfsdk:"log_settings"`
	StatementClasses []types.String `tfsdk:"statement_classes"`
}

type LogSettings struct {
	LogCatalog       types.Bool   `tfsdk:"log_catalog"`
	LogClient        types.Bool   `tfsdk:"log_client"`
	LogLevel         types.String `tfsdk:"log_level"`
	LogParameter     types.Bool   `tfsdk:"log_parameter"`
	LogRelation      types.Bool   `tfsdk:"log_relation"`
	LogStatementOnce types.Bool   `tfsdk:"log_statement_once"`
}

type TelemetryProvider struct {
	AccountID           types.String         `tfsdk:"account_id"`
	ProjectID           types.String         `tfsdk:"project_id"`
	ConfigID            types.String         `tfsdk:"config_id"`
	ConfigName          types.String         `tfsdk:"config_name"`
	Type                types.String         `tfsdk:"type"`
	DataDogSpec         *DataDogSpec         `tfsdk:"datadog_spec"`
	PrometheusSpec      *PrometheusSpec      `tfsdk:"prometheus_spec"`
	VictoriaMetricsSpec *VictoriaMetricsSpec `tfsdk:"victoriametrics_spec"`
	GrafanaSpec         *GrafanaSpec         `tfsdk:"grafana_spec"`
	SumoLogicSpec       *SumoLogicSpec       `tfsdk:"sumologic_spec"`
	GoogleCloudSpec     *GCPServiceAccount   `tfsdk:"googlecloud_spec"`
	NewRelicSpec        *NewRelicSpec        `tfsdk:"newrelic_spec"`
	AwsS3Spec           *AwsS3Spec           `tfsdk:"aws_s3_spec"`
	TsugaSpec           *TsugaSpec           `tfsdk:"tsuga_spec"`
	MimirSpec           *MimirSpec           `tfsdk:"mimir_spec"`
	IsValid             types.Bool           `tfsdk:"is_valid"`
}

type LogConfig struct {
	LogMinDurationStatement types.Int64  `tfsdk:"log_min_duration_statement"`
	DebugPrintPlan          types.Bool   `tfsdk:"debug_print_plan"`
	LogConnections          types.Bool   `tfsdk:"log_connections"`
	LogDisconnections       types.Bool   `tfsdk:"log_disconnections"`
	LogDuration             types.Bool   `tfsdk:"log_duration"`
	LogErrorVerbosity       types.String `tfsdk:"log_error_verbosity"`
	LogStatement            types.String `tfsdk:"log_statement"`
	LogMinErrorStatement    types.String `tfsdk:"log_min_error_statement"`
	LogLinePrefix           types.String `tfsdk:"log_line_prefix"`
}

type DbQueryLoggingConfig struct {
	AccountID       types.String `tfsdk:"account_id"`
	ProjectID       types.String `tfsdk:"project_id"`
	ClusterID       types.String `tfsdk:"cluster_id"`
	IntegrationName types.String `tfsdk:"integration_name"`
	State           types.String `tfsdk:"state"`
	ConfigID        types.String `tfsdk:"config_id"`
	LogConfig       *LogConfig   `tfsdk:"log_config"`
}

type DrConfig struct {
	AccountId       types.String   `tfsdk:"account_id"`
	ProjectId       types.String   `tfsdk:"project_id"`
	DrConfigId      types.String   `tfsdk:"dr_config_id"`
	Name            types.String   `tfsdk:"name"`
	SourceClusterId types.String   `tfsdk:"source_cluster_id"`
	TargetClusterId types.String   `tfsdk:"target_cluster_id"`
	Databases       []types.String `tfsdk:"databases"`
}

type PitrConfig struct {
	AccountId                  types.String `tfsdk:"account_id"`
	ProjectId                  types.String `tfsdk:"project_id"`
	ClusterId                  types.String `tfsdk:"cluster_id"`
	PitrConfigId               types.String `tfsdk:"pitr_config_id"`
	NamespaceId                types.String `tfsdk:"namespace_id"`
	NamespaceName              types.String `tfsdk:"namespace_name"`
	NamespaceType              types.String `tfsdk:"namespace_type"`
	RetentionPeriodInDays      types.Int64  `tfsdk:"retention_period_in_days"`
	State                      types.String `tfsdk:"state"`
	EarliestRecoveryTimeMillis types.Int64  `tfsdk:"earliest_recovery_time_millis"`
	LatestRecoveryTimeMillis   types.Int64  `tfsdk:"latest_recovery_time_millis"`
}

type PitrClone struct {
	AccountId         types.String `tfsdk:"account_id"`
	ProjectId         types.String `tfsdk:"project_id"`
	ClusterId         types.String `tfsdk:"cluster_id"`
	CloneNamespaceId  types.String `tfsdk:"clone_namespace_id"`
	CloneAs           types.String `tfsdk:"clone_as"`
	SourceNamespaceId types.String `tfsdk:"source_namespace_id"`
	NamespaceName     types.String `tfsdk:"namespace_name"`
	NamespaceType     types.String `tfsdk:"namespace_type"`
	CloneAtMillis     types.Int64  `tfsdk:"clone_at_millis"`
	State             types.String `tfsdk:"state"`
}

type AutoscalerMetadata struct {
	ID        types.String `tfsdk:"id"`
	CreatedAt types.String `tfsdk:"created_at"`
	UpdatedAt types.String `tfsdk:"updated_at"`
}

type AutoscalerPolicy struct {
	AccountID                            types.String           `tfsdk:"account_id"`
	ProjectID                            types.String           `tfsdk:"project_id"`
	ClusterID                            types.String           `tfsdk:"cluster_id"`
	Region                               types.String           `tfsdk:"region"`
	Type                                 types.String           `tfsdk:"type"`
	ScalableResource                     types.String           `tfsdk:"scalable_resource"`
	Min                                  types.Int64            `tfsdk:"min"`
	Max                                  types.Int64            `tfsdk:"max"`
	ScaleInCooldownPeriodMinutes         types.Int64            `tfsdk:"scale_in_cooldown_period_minutes"`
	ScaleOutCooldownPeriodMinutes        types.Int64            `tfsdk:"scale_out_cooldown_period_minutes"`
	PostMaintenanceCooldownPeriodMinutes types.Int64            `tfsdk:"post_maintenance_cooldown_period_minutes"`
	Status                               types.String           `tfsdk:"status"`
	PolicyRules                          []AutoscalerPolicyRule `tfsdk:"policy_rules"`
	PolicyID                             types.String           `tfsdk:"policy_id"`
	CreatedAt                            types.String           `tfsdk:"created_at"`
	UpdatedAt                            types.String           `tfsdk:"updated_at"`
}

type AutoscalerPolicyRule struct {
	ScalingType types.String            `tfsdk:"scaling_type"`
	Clause      types.String            `tfsdk:"clause"`
	Rules       []AutoscalerScalingRule `tfsdk:"rules"`
	Metadata    *AutoscalerMetadata     `tfsdk:"metadata"`
}

type AutoscalerScalingRule struct {
	Name             types.String             `tfsdk:"name"`
	Resource         types.String             `tfsdk:"resource"`
	Condition        types.String             `tfsdk:"condition"`
	Value            types.Float64            `tfsdk:"value"`
	EvaluationWindow types.String             `tfsdk:"evaluation_window"`
	ScalingAction    *AutoscalerScalingAction `tfsdk:"scaling_action"`
	Metadata         *AutoscalerMetadata      `tfsdk:"metadata"`
}

type AutoscalerScalingAction struct {
	Delta types.Int64 `tfsdk:"delta"`
}

// AmpCredentials are the credentials of an AMP endpoint's user.
type AmpCredentials struct {
	Username          types.String `tfsdk:"username"`
	Password          types.String `tfsdk:"password"`
	PasswordWo        types.String `tfsdk:"password_wo"`
	PasswordWoVersion types.Int64  `tfsdk:"password_wo_version"`
}

type AmpCluster struct {
	AccountID     types.String `tfsdk:"account_id"`
	ClusterName   types.String `tfsdk:"cluster_name"`
	Region        types.String `tfsdk:"region"`
	PgVersion     types.Int64  `tfsdk:"pg_version"`
	Engine        types.String `tfsdk:"engine"`
	MainBranch    types.Object `tfsdk:"main_branch"`
	ForceDestroy  types.Bool   `tfsdk:"force_destroy"`
	ClusterID     types.String `tfsdk:"cluster_id"`
	EnvironmentID types.String `tfsdk:"environment_id"`
	State         types.String `tfsdk:"state"`
}

type ByocCluster struct {
	AccountID     types.String `tfsdk:"account_id"`
	EnvironmentID types.String `tfsdk:"environment_id"`
	StoragePool   types.String `tfsdk:"storage_pool"`
	ClusterName   types.String `tfsdk:"cluster_name"`
	PgVersion     types.Int64  `tfsdk:"pg_version"`
	Engine        types.String `tfsdk:"engine"`
	MainBranch    types.Object `tfsdk:"main_branch"`
	ForceDestroy  types.Bool   `tfsdk:"force_destroy"`
	ClusterID     types.String `tfsdk:"cluster_id"`
	State         types.String `tfsdk:"state"`
}

// AmpMainBranch is a cluster's main_branch: the branch the cluster is created with.
type AmpMainBranch struct {
	PgSettings types.Map      `tfsdk:"pg_settings"`
	WriteLease *AmpWriteLease `tfsdk:"write_lease"`
	Extensions []types.String `tfsdk:"extensions"`
	ID         types.String   `tfsdk:"id"`
	State      types.String   `tfsdk:"state"`
}

// AmpWriteLease is a branch's write lease.
type AmpWriteLease struct {
	TtlMs        types.Int64 `tfsdk:"ttl_ms"`
	RenewSeconds types.Int64 `tfsdk:"renew_seconds"`
}

// AmpToleration is a Kubernetes toleration of an endpoint's pod.
type AmpToleration struct {
	Key               types.String `tfsdk:"key"`
	Operator          types.String `tfsdk:"operator"`
	Value             types.String `tfsdk:"value"`
	Effect            types.String `tfsdk:"effect"`
	TolerationSeconds types.Int64  `tfsdk:"toleration_seconds"`
}

type AmpLabelExpression struct {
	Key      types.String   `tfsdk:"key"`
	Operator types.String   `tfsdk:"operator"`
	Values   []types.String `tfsdk:"values"`
}

type AmpLabelSelector struct {
	MatchLabels      types.Map            `tfsdk:"match_labels"`
	MatchExpressions []AmpLabelExpression `tfsdk:"match_expressions"`
}

// AmpTopologySpread is a Kubernetes topology spread constraint of an endpoint's pod.
type AmpTopologySpread struct {
	MaxSkew            types.Int64       `tfsdk:"max_skew"`
	TopologyKey        types.String      `tfsdk:"topology_key"`
	WhenUnsatisfiable  types.String      `tfsdk:"when_unsatisfiable"`
	LabelSelector      *AmpLabelSelector `tfsdk:"label_selector"`
	MinDomains         types.Int64       `tfsdk:"min_domains"`
	NodeAffinityPolicy types.String      `tfsdk:"node_affinity_policy"`
	NodeTaintsPolicy   types.String      `tfsdk:"node_taints_policy"`
	MatchLabelKeys     []types.String    `tfsdk:"match_label_keys"`
}

type ByocStoragePool struct {
	AccountID     types.String `tfsdk:"account_id"`
	EnvironmentID types.String `tfsdk:"environment_id"`
	Name          types.String `tfsdk:"name"`
	OwnerUserID   types.String `tfsdk:"owner_user_id"`
	State         types.String `tfsdk:"state"`
}

type ByocEnvironment struct {
	AccountID       types.String `tfsdk:"account_id"`
	EnvironmentID   types.String `tfsdk:"environment_id"`
	EnvironmentUUID types.String `tfsdk:"environment_uuid"`
	Name            types.String `tfsdk:"name"`
	Region          types.String `tfsdk:"region"`
	Placement       types.String `tfsdk:"placement"`
	State           types.String `tfsdk:"state"`
	Provider        types.String `tfsdk:"cloud_provider"`
	K8sVersion      types.String `tfsdk:"k8s_version"`
	AgentApiKey     types.String `tfsdk:"agent_api_key"`
	InstallHint     types.String `tfsdk:"install_hint"`
}

type AmpBranch struct {
	AccountID        types.String   `tfsdk:"account_id"`
	EnvironmentID    types.String   `tfsdk:"environment_id"`
	StoragePool      types.String   `tfsdk:"storage_pool"`
	ClusterName      types.String   `tfsdk:"cluster_name"`
	ClusterID        types.String   `tfsdk:"cluster_id"`
	BranchName       types.String   `tfsdk:"branch_name"`
	ParentBranch     types.String   `tfsdk:"parent_branch"`
	ForkPointLsn     types.String   `tfsdk:"fork_point_lsn"`
	ParentEndpointID types.String   `tfsdk:"parent_endpoint_id"`
	PgSettings       types.Map      `tfsdk:"pg_settings"`
	WriteLease       *AmpWriteLease `tfsdk:"write_lease"`
	Extensions       []types.String `tfsdk:"extensions"`
	Ttl              types.String   `tfsdk:"ttl"`
	ForceDestroy     types.Bool     `tfsdk:"force_destroy"`
	BranchID         types.String   `tfsdk:"branch_id"`
	State            types.String   `tfsdk:"state"`
}

type AmpEndpoint struct {
	AccountID             types.String        `tfsdk:"account_id"`
	EnvironmentID         types.String        `tfsdk:"environment_id"`
	StoragePool           types.String        `tfsdk:"storage_pool"`
	ClusterName           types.String        `tfsdk:"cluster_name"`
	ClusterID             types.String        `tfsdk:"cluster_id"`
	BranchName            types.String        `tfsdk:"branch_name"`
	EndpointName          types.String        `tfsdk:"endpoint_name"`
	Role                  types.String        `tfsdk:"role"`
	Credentials           *AmpCredentials     `tfsdk:"credentials"`
	Cpu                   types.String        `tfsdk:"cpu"`
	Memory                types.String        `tfsdk:"memory"`
	SuspendTimeoutSeconds types.Int64         `tfsdk:"suspend_timeout_seconds"`
	ConnectivityMode      types.String        `tfsdk:"connectivity_mode"`
	AllowedCidrs          []types.String      `tfsdk:"allowed_cidrs"`
	PgSettings            types.Map           `tfsdk:"pg_settings"`
	PageserverSettings    types.Map           `tfsdk:"pageserver_settings"`
	SafekeeperSettings    types.Map           `tfsdk:"safekeeper_settings"`
	Tolerations           []AmpToleration     `tfsdk:"tolerations"`
	TopologySpread        []AmpTopologySpread `tfsdk:"topology_spread_constraints"`
	EndpointID            types.String        `tfsdk:"endpoint_id"`
	State                 types.String        `tfsdk:"state"`
	Host                  types.String        `tfsdk:"host"`
	Port                  types.String        `tfsdk:"port"`
	Username              types.String        `tfsdk:"username"`
	Database              types.String        `tfsdk:"database"`
	TlsCaCertificate      types.String        `tfsdk:"tls_ca_certificate"`
}

// zeroRegionInfo is a RegionInfo whose fields are known zero values, as an unset RegionInfo was
// before terraform-plugin-framework v1 made unset values null.
func zeroRegionInfo() RegionInfo {
	return RegionInfo{
		Region:                     types.StringValue(""),
		NumNodes:                   types.Int64Value(0),
		IgnoreNumNodesChanges:      types.BoolValue(false),
		NumCores:                   types.Int64Value(0),
		NumZones:                   types.Int64Value(0),
		DiskSizeGb:                 types.Int64Value(0),
		DiskIops:                   types.Int64Value(0),
		VPCID:                      types.StringValue(""),
		VPCName:                    types.StringValue(""),
		PublicAccess:               types.BoolValue(false),
		IsPreferred:                types.BoolValue(false),
		IsDefault:                  types.BoolValue(false),
		BackupReplicationGCPTarget: types.StringValue(""),
		BackupRegion:               types.BoolValue(false),
	}
}
