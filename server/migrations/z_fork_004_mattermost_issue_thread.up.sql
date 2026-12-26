CREATE TABLE mattermost_issue_thread (
    installation_id uuid NOT NULL,
    app_id text NOT NULL,
    channel_id text NOT NULL,
    root_id text NOT NULL,
    issue_id uuid NOT NULL
);
