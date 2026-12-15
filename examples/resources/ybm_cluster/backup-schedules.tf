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
