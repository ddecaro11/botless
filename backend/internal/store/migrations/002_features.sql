ALTER TABLE shares ADD COLUMN role text NOT NULL DEFAULT 'viewer';      -- viewer | editor
ALTER TABLE dictionary ADD COLUMN workspace_id text REFERENCES workspaces ON DELETE CASCADE;  -- set when shared with the team
ALTER TABLE workspaces ADD COLUMN llm jsonb NOT NULL DEFAULT '{}';      -- the company's own language model
ALTER TABLE meetings ADD COLUMN import_url text NOT NULL DEFAULT '';
CREATE INDEX shares_target ON shares (target) WHERE target <> '';
CREATE TABLE sso_requests (
  id text PRIMARY KEY,
  workspace_id text NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  request_id text NOT NULL,
  next text NOT NULL,
  expires_at timestamptz NOT NULL
);
