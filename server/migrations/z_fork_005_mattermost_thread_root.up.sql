CREATE UNIQUE INDEX CONCURRENTLY idx_mattermost_thread_root
ON mattermost_issue_thread (installation_id, app_id, channel_id, root_id);
