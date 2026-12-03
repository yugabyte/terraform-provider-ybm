# An environment is imported by its ID, which is its name lowercased with spaces,
# underscores and slashes replaced by hyphens. Its agent_api_key cannot be imported.
# The next apply records the configured name, any one that derives the ID.
terraform import ybm_amp_byoc_environment.example acme-prod
