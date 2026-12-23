CREATE TABLE workspaces (
  id text PRIMARY KEY,
  name text NOT NULL,
  plan text NOT NULL DEFAULT 'team',
  policy jsonb NOT NULL DEFAULT '{}',
  sso jsonb NOT NULL DEFAULT '{}',
  scim_token_hash bytea,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE workspace_domains (
  domain text PRIMARY KEY,
  workspace_id text NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  verify_token text NOT NULL,
  verified_at timestamptz
);
CREATE TABLE users (
  id text PRIMARY KEY,
  email text NOT NULL,
  name text NOT NULL DEFAULT '',
  plan text NOT NULL DEFAULT 'free',
  workspace_id text REFERENCES workspaces ON DELETE SET NULL,
  role text NOT NULL DEFAULT 'member',            -- owner | admin | member
  active boolean NOT NULL DEFAULT true,
  external_id text,
  settings jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email ON users (lower(email));
CREATE INDEX users_workspace ON users (workspace_id);
CREATE TABLE invitations (
  workspace_id text NOT NULL REFERENCES workspaces ON DELETE CASCADE,
  email text NOT NULL,
  role text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (workspace_id, email)
);
-- Access, refresh, web session and API tokens. Only hashes are stored.
CREATE TABLE tokens (
  hash bytea PRIMARY KEY,
  id text NOT NULL UNIQUE,
  kind text NOT NULL,                              -- access | refresh | web | api
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  family text NOT NULL DEFAULT '',                 -- all tokens of one sign-in
  name text NOT NULL DEFAULT '',
  scope text NOT NULL DEFAULT 'write',             -- read | write
  used boolean NOT NULL DEFAULT false,             -- rotated refresh token
  created_at timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  expires_at timestamptz
);
CREATE INDEX tokens_family ON tokens (family);
CREATE INDEX tokens_user ON tokens (user_id, kind);
CREATE TABLE oauth_codes (
  hash bytea PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  client_id text NOT NULL,
  redirect_uri text NOT NULL,
  challenge text NOT NULL,
  scope text NOT NULL DEFAULT 'write',
  expires_at timestamptz NOT NULL
);
CREATE TABLE oauth_clients (                       -- dynamic registration, for MCP clients
  id text PRIMARY KEY,
  name text NOT NULL,
  redirect_uris text[] NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE login_codes (
  email text PRIMARY KEY,
  hash bytea NOT NULL,
  attempts int NOT NULL DEFAULT 0,
  expires_at timestamptz NOT NULL
);
CREATE TABLE folders (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  workspace_id text REFERENCES workspaces ON DELETE CASCADE,  -- set when shared with the team
  parent_id text REFERENCES folders ON DELETE CASCADE,
  name text NOT NULL,
  team_can_edit boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE meetings (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  client_meeting_id text NOT NULL,
  title text NOT NULL,
  status text NOT NULL,
  source text NOT NULL DEFAULT 'cloud',            -- cloud | local | import
  platform text NOT NULL,
  detection text NOT NULL DEFAULT 'manual',
  language_hint text NOT NULL DEFAULT 'auto',
  language text NOT NULL DEFAULT '',
  template text NOT NULL DEFAULT 'general',
  calendar_event_id text NOT NULL DEFAULT '',
  participants jsonb NOT NULL DEFAULT '[]',
  notes jsonb NOT NULL DEFAULT '[]',
  started_at timestamptz NOT NULL,
  ended_at timestamptz,
  duration_ms bigint NOT NULL DEFAULT 0,
  progress jsonb,
  error jsonb,
  redactions jsonb NOT NULL DEFAULT '[]',
  summary jsonb,
  transcript jsonb,
  speakers jsonb NOT NULL DEFAULT '{}',            -- label -> participant, set by the user
  voices jsonb NOT NULL DEFAULT '{}',              -- label -> voiceprint of this meeting
  folder_id text REFERENCES folders ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (user_id, client_meeting_id)
);
CREATE INDEX meetings_list ON meetings (user_id, started_at DESC, id DESC);
CREATE INDEX meetings_folder ON meetings (folder_id);
CREATE INDEX meetings_people ON meetings USING gin (participants jsonb_path_ops);
CREATE TABLE chunks (
  meeting_id text NOT NULL REFERENCES meetings ON DELETE CASCADE,
  track text NOT NULL,
  seq int NOT NULL,
  start_ms bigint NOT NULL,
  duration_ms bigint NOT NULL,
  sha256 text NOT NULL,
  blob_key text NOT NULL,                          -- empty once the audio is deleted
  PRIMARY KEY (meeting_id, track, seq)
);
-- Incremental recognition: what has been transcribed so far of each track.
CREATE TABLE tracks (
  meeting_id text NOT NULL REFERENCES meetings ON DELETE CASCADE,
  track text NOT NULL,
  next_seq int NOT NULL DEFAULT 0,                 -- first chunk not fully transcribed
  pos_ms bigint NOT NULL DEFAULT 0,                -- everything before is transcribed
  segments jsonb NOT NULL DEFAULT '[]',
  PRIMARY KEY (meeting_id, track)
);
CREATE TABLE jobs (
  id bigserial PRIMARY KEY,
  kind text NOT NULL,
  key text NOT NULL,
  payload jsonb NOT NULL DEFAULT '{}',
  run_at timestamptz NOT NULL DEFAULT now(),
  attempts int NOT NULL DEFAULT 0,
  locked_until timestamptz,
  again boolean NOT NULL DEFAULT false,            -- asked for while running
  last_error text NOT NULL DEFAULT '',
  UNIQUE (kind, key)
);
CREATE INDEX jobs_due ON jobs (run_at);
CREATE TABLE notes (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  title text NOT NULL DEFAULT '',
  body text NOT NULL DEFAULT '',
  meeting_id text REFERENCES meetings ON DELETE SET NULL,
  folder_id text REFERENCES folders ON DELETE SET NULL,
  source text NOT NULL DEFAULT '',
  source_id text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX notes_source ON notes (user_id, source, source_id) WHERE source_id IS NOT NULL;
CREATE INDEX notes_list ON notes (user_id, updated_at DESC);
-- What search looks at: pieces of transcripts, summaries and notes.
CREATE TABLE passages (
  id bigserial PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  meeting_id text REFERENCES meetings ON DELETE CASCADE,
  note_id text REFERENCES notes ON DELETE CASCADE,
  kind text NOT NULL,                              -- transcript | summary | note
  start_ms bigint NOT NULL DEFAULT 0,
  end_ms bigint NOT NULL DEFAULT 0,
  text text NOT NULL,
  tsv tsvector GENERATED ALWAYS AS (to_tsvector('italian', text) || to_tsvector('english', text) || to_tsvector('simple', text)) STORED,
  embedding real[]
);
CREATE INDEX passages_tsv ON passages USING gin (tsv);
CREATE INDEX passages_meeting ON passages (meeting_id);
CREATE INDEX passages_note ON passages (note_id);
CREATE INDEX passages_user ON passages (user_id);
CREATE TABLE templates (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  workspace_id text REFERENCES workspaces ON DELETE CASCADE,  -- set when shared with the team
  body jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE shares (
  id text PRIMARY KEY,
  token text NOT NULL UNIQUE,
  meeting_id text NOT NULL REFERENCES meetings ON DELETE CASCADE,
  kind text NOT NULL,                              -- link | domain | invite
  target text NOT NULL DEFAULT '',                 -- domain or email
  include_transcript boolean NOT NULL DEFAULT false,
  expires_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX shares_meeting ON shares (meeting_id);
CREATE TABLE dictionary (
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  word text NOT NULL,
  replaces text[] NOT NULL DEFAULT '{}',           -- wrong spellings to correct
  PRIMARY KEY (user_id, word)
);
CREATE TABLE voiceprints (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  name text NOT NULL,
  email text NOT NULL DEFAULT '',
  embedding real[] NOT NULL,
  samples int NOT NULL DEFAULT 1,
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX voiceprints_user ON voiceprints (user_id);
CREATE TABLE webhooks (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  url text NOT NULL,
  secret bytea NOT NULL,
  events text[] NOT NULL,
  active boolean NOT NULL DEFAULT true,
  last_status text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE connections (                         -- calendars, CRMs, trackers
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  provider text NOT NULL,
  secret bytea NOT NULL,                           -- encrypted credentials
  account text NOT NULL DEFAULT '',
  settings jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'ok',
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, provider)
);
CREATE TABLE exports (
  id bigserial PRIMARY KEY,
  meeting_id text NOT NULL REFERENCES meetings ON DELETE CASCADE,
  user_id text NOT NULL,
  provider text NOT NULL,
  item text NOT NULL,                              -- summary, or action:<n>
  url text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (meeting_id, user_id, provider, item)
);
CREATE TABLE chats (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users ON DELETE CASCADE,
  title text NOT NULL DEFAULT '',
  meeting_id text REFERENCES meetings ON DELETE CASCADE,
  messages jsonb NOT NULL DEFAULT '[]',
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE audit (
  id bigserial PRIMARY KEY,
  workspace_id text,
  user_id text,
  action text NOT NULL,
  target text NOT NULL DEFAULT '',
  ip text NOT NULL DEFAULT '',
  at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_workspace ON audit (workspace_id, at DESC);
