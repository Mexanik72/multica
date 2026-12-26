-- name: RecordMattermostIssueThread :exec
-- Only an issue run of the installed agent can supply the issue ID.
INSERT INTO mattermost_issue_thread (installation_id, app_id, channel_id, root_id, issue_id)
SELECT ci.id, ci.config->>'app_id', sqlc.arg(channel_id), sqlc.arg(root_id), i.id
FROM channel_installation ci
JOIN agent_task_queue t ON t.agent_id = ci.agent_id AND t.id = sqlc.arg(task_id)
JOIN issue i ON i.id = t.issue_id AND i.workspace_id = ci.workspace_id
WHERE ci.id = sqlc.arg(installation_id) AND ci.workspace_id = sqlc.arg(workspace_id)
  AND ci.channel_type = 'mattermost' AND ci.status = 'active'
  AND ci.config->>'app_id' = sqlc.arg(app_id)::text
FOR KEY SHARE OF i, ci
ON CONFLICT DO NOTHING;

-- name: GetMattermostThreadIssue :one
SELECT i.* FROM mattermost_issue_thread mt
JOIN channel_installation ci ON ci.id = mt.installation_id AND ci.config->>'app_id' = mt.app_id
JOIN issue i ON i.id = mt.issue_id AND i.workspace_id = ci.workspace_id
WHERE ci.workspace_id = sqlc.arg(workspace_id) AND ci.agent_id = sqlc.arg(agent_id)
  AND ci.channel_type = 'mattermost' AND ci.status = 'active'
  AND mt.installation_id = sqlc.arg(installation_id) AND mt.app_id = sqlc.arg(app_id)
  AND mt.channel_id = sqlc.arg(channel_id) AND mt.root_id = sqlc.arg(root_id);

-- name: GetActiveMattermostInstallation :one
SELECT ci.* FROM channel_installation ci
JOIN agent a ON a.id = ci.agent_id AND a.workspace_id = ci.workspace_id
WHERE ci.workspace_id = $1 AND ci.agent_id = $2 AND ci.channel_type = 'mattermost'
  AND ci.status = 'active' AND a.archived_at IS NULL;

-- name: SetMattermostPolicy :one
UPDATE channel_installation SET
  config = config || jsonb_build_object('channel_policy', sqlc.arg(policy)::jsonb,
                                        'direct_messages', sqlc.arg(direct_messages)::boolean),
  updated_at = now()
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id)
  AND channel_type = 'mattermost' AND status = 'active'
  AND config->>'app_id' = sqlc.arg(app_id)::text
RETURNING *;

-- name: LatestMattermostRefusal :one
SELECT a.channel_chat_id, a.drop_reason, a.received_at
FROM channel_inbound_audit a
JOIN channel_installation ci ON ci.id = a.installation_id
WHERE ci.workspace_id = $1 AND ci.id = $2 AND ci.channel_type = 'mattermost'
  AND a.event_type = 'reply_denied' AND a.received_at >= ci.installed_at
ORDER BY a.received_at DESC LIMIT 1;

-- name: UpsertMattermostInstallation :one
-- Rotate the same bot's credential without replacing a concurrent policy
-- edit. A different bot or server must never inherit the old bot's grants.
INSERT INTO channel_installation (workspace_id, agent_id, channel_type, config, installer_user_id)
VALUES ($1, $2, 'mattermost', $3, $4)
ON CONFLICT (workspace_id, agent_id, channel_type) DO UPDATE SET
    config = CASE
      WHEN channel_installation.config->>'app_id' = EXCLUDED.config->>'app_id'
        THEN (EXCLUDED.config - 'channel_policy') ||
          jsonb_build_object('direct_messages', COALESCE(channel_installation.config->'direct_messages','false'::jsonb)) ||
          CASE WHEN channel_installation.config ? 'channel_policy'
            THEN jsonb_build_object('channel_policy', channel_installation.config->'channel_policy')
            ELSE '{}'::jsonb END
      ELSE EXCLUDED.config || '{"channel_policy":[]}'::jsonb
    END,
    installer_user_id = EXCLUDED.installer_user_id,
    status = 'active',
    installed_at = now(),
    updated_at = now()
RETURNING *;
