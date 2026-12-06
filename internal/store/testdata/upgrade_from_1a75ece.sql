-- fedisum 1a75ece (2026-12-05) SQLite database, made by its store API.
-- Schema from sqlite_master, then every row. Used by TestUpgradeFrom1a75ece.
BEGIN;
CREATE TABLE accounts (
  id VARCHAR(32) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  remote_user_id VARCHAR(32) NOT NULL,
  username VARCHAR(128) NOT NULL,
  token_enc TEXT NOT NULL,
  settings_json TEXT NOT NULL,
  last_until_ms BIGINT,
  filters_json TEXT,
  filters_ms BIGINT,
  created_ms BIGINT NOT NULL,
  UNIQUE (host, remote_user_id)
);
CREATE TABLE author_cache (
  host VARCHAR(255) NOT NULL,
  user_id VARCHAR(32) NOT NULL,
  nobot SMALLINT NOT NULL,
  fetched_ms BIGINT NOT NULL,
  PRIMARY KEY (host, user_id)
);
CREATE TABLE bot_seen (
  note_id VARCHAR(32) PRIMARY KEY,
  created_ms BIGINT NOT NULL,
  done SMALLINT NOT NULL DEFAULT 1,
  lease_ms BIGINT
);
CREATE TABLE bot_state (
  k VARCHAR(32) PRIMARY KEY,
  v TEXT NOT NULL
);
CREATE TABLE llm_state (
  provider VARCHAR(64) PRIMARY KEY,
  state TEXT NOT NULL
);
CREATE TABLE miauth_sessions (
  session VARCHAR(64) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  created_ms BIGINT NOT NULL
);
CREATE TABLE passive_users (
  id VARCHAR(32) PRIMARY KEY,
  host VARCHAR(255) NOT NULL,
  username VARCHAR(128) NOT NULL,
  bot_user_id VARCHAR(32) NOT NULL,
  following_count INT,
  created_ms BIGINT NOT NULL,
  UNIQUE (bot_user_id)
);
CREATE TABLE run_chunks (
  run_id VARCHAR(32) NOT NULL,
  idx INT NOT NULL,
  note_ids TEXT NOT NULL,
  state VARCHAR(16) NOT NULL,
  result_json TEXT,
  PRIMARY KEY (run_id, idx)
);
CREATE TABLE run_followees (
  run_id VARCHAR(32) NOT NULL,
  user_id VARCHAR(32) NOT NULL,
  acct VARCHAR(300) NOT NULL,
  is_local SMALLINT NOT NULL,
  skip VARCHAR(16),
  state VARCHAR(8) NOT NULL,
  `cursor` VARCHAR(64),
  notes INT NOT NULL,
  frontier_ms BIGINT,
  PRIMARY KEY (run_id, user_id)
);
CREATE TABLE run_notes (
  run_id VARCHAR(32) NOT NULL,
  note_id VARCHAR(32) NOT NULL,
  kind VARCHAR(8) NOT NULL,
  created_ms BIGINT NOT NULL,
  author_id VARCHAR(32) NOT NULL,
  norm_json TEXT NOT NULL,
  excluded VARCHAR(16),
  PRIMARY KEY (run_id, note_id, kind)
);
CREATE TABLE run_quota (
  run_id VARCHAR(32) PRIMARY KEY,
  owner_key VARCHAR(300) NOT NULL,
  created_ms BIGINT NOT NULL,
  counted SMALLINT NOT NULL
);
CREATE TABLE runs (
  id VARCHAR(32) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  since_ms BIGINT NOT NULL,
  until_ms BIGINT NOT NULL,
  state VARCHAR(16) NOT NULL,
  `cursor` VARCHAR(64),
  next_ms BIGINT NOT NULL,
  attempts INT NOT NULL,
  error TEXT,
  public_id VARCHAR(32) UNIQUE,
  stats_json TEXT,
  result_json TEXT,
  trigger_kind VARCHAR(8) NOT NULL DEFAULT 'web',
  reply_note_id VARCHAR(32),
  reply_user_id VARCHAR(32),
  reply_acct VARCHAR(300),
  mode VARCHAR(8) NOT NULL DEFAULT 'active',
  owner_key VARCHAR(300),
  active_key VARCHAR(300),
  lease_until BIGINT,
  lease_owner VARCHAR(32),
  dm_state VARCHAR(8),
  notice VARCHAR(16),
  lang VARCHAR(8),
  period_kind VARCHAR(12),
  finished_ms BIGINT,
  created_ms BIGINT NOT NULL,
  updated_ms BIGINT NOT NULL
);
CREATE TABLE web_sessions (
  id VARCHAR(64) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  created_ms BIGINT NOT NULL,
  expires_ms BIGINT NOT NULL
);
INSERT INTO accounts("id","host","remote_user_id","username","token_enc","settings_json","last_until_ms","filters_json","filters_ms","created_ms") VALUES('acc-old','mi.example','uid-old','olduser','NTo8rsQTzWLQgXQoQGfqmbkYojs92VGCM23WvPHO9HMibl5sUQ','{}',1764986400000,'qX30wIOH0I0FasANtrgyNi9XLf9XacOp22frn7GcQ78cA/GFFD7w1rf8CY3Jh27MOW3fOwfTiL6H',1796558314585,1796558314584);
INSERT INTO author_cache("host","user_id","nobot","fetched_ms") VALUES('mi.example','a1',0,1796558314586);
INSERT INTO bot_state("k","v") VALUES('bot_since','n0');
INSERT INTO llm_state("provider","state") VALUES('local','{"until":0}');
INSERT INTO passive_users("id","host","username","bot_user_id","following_count","created_ms") VALUES('pas-old','mi.example','passive','bot-u1',NULL,1796558314586);
INSERT INTO run_chunks("run_id","idx","note_ids","state","result_json") VALUES('run-open',0,'["n2"]','pending',NULL);
INSERT INTO run_notes("run_id","note_id","kind","created_ms","author_id","norm_json","excluded") VALUES('run-open','n2','tl',1764990000000,'a1','{"id":"n2","text":"ノート2"}',NULL);
INSERT INTO run_notes("run_id","note_id","kind","created_ms","author_id","norm_json","excluded") VALUES('run-open','n3','mention',1764990001000,'a2','{"id":"n3","text":"メンション"}',NULL);
INSERT INTO runs("id","account_id","since_ms","until_ms","state","cursor","next_ms","attempts","error","public_id","stats_json","result_json","trigger_kind","reply_note_id","reply_user_id","reply_acct","mode","owner_key","active_key","lease_until","lease_owner","dm_state","notice","lang","period_kind","finished_ms","created_ms","updated_ms") VALUES('run-done','acc-old',1764900000000,1764986400000,'done',NULL,1796558314585,0,NULL,'pub-old','{"fetched":3}','{"version":2,"run_id":"run-done","period":{"since_ms":1764900000000,"until_ms":1764986400000},"private":false,"lang":"ja","account":"@olduser@mi.example","stats":{"fetched":3,"summarized":2,"excluded_private":0,"excluded_bot":0,"excluded_low":0,"merged_replies":0,"truncated":false,"mentions":0,"mentions_hidden":0},"headline":"旧版で作ったまとめ","topics":[{"title":"旧版の話題","summary":"アップグレード試験用","notes":[{"url":"https://mi.example/notes/n1","excerpt":"こんにちは","author":"@u1","acct":"u1@mi.example"}],"importance":2}],"notable":[],"mentions":[]}','web',NULL,NULL,NULL,'active','mi.example/uid-old',NULL,NULL,NULL,NULL,NULL,'ja','since_last',1796558314585,1796558314585,1796558314585);
INSERT INTO runs("id","account_id","since_ms","until_ms","state","cursor","next_ms","attempts","error","public_id","stats_json","result_json","trigger_kind","reply_note_id","reply_user_id","reply_acct","mode","owner_key","active_key","lease_until","lease_owner","dm_state","notice","lang","period_kind","finished_ms","created_ms","updated_ms") VALUES('run-failed','acc-old',1,2,'failed',NULL,1796558314586,1,'llm: http 500',NULL,NULL,NULL,'web',NULL,NULL,NULL,'active','mi.example/uid-old',NULL,NULL,NULL,NULL,NULL,NULL,NULL,1796558314586,1796558314586,1796558314586);
INSERT INTO runs("id","account_id","since_ms","until_ms","state","cursor","next_ms","attempts","error","public_id","stats_json","result_json","trigger_kind","reply_note_id","reply_user_id","reply_acct","mode","owner_key","active_key","lease_until","lease_owner","dm_state","notice","lang","period_kind","finished_ms","created_ms","updated_ms") VALUES('run-open','acc-old',1764986400000,1765000000000,'mapping','n9',1796558314585,0,NULL,NULL,NULL,NULL,'web',NULL,NULL,NULL,'active','mi.example/uid-old',NULL,NULL,NULL,NULL,NULL,NULL,'explicit',NULL,1796558314585,1796558314585);
INSERT INTO web_sessions("id","account_id","created_ms","expires_ms") VALUES('sess-old','acc-old',1796558314586,1796561914586);
CREATE INDEX accounts_acct ON accounts (host, username);
CREATE INDEX run_quota_owner ON run_quota (owner_key, created_ms);
CREATE INDEX runs_account ON runs (account_id);
CREATE UNIQUE INDEX runs_active ON runs (active_key);
CREATE INDEX runs_due ON runs (state, next_ms);
CREATE INDEX runs_finished ON runs (finished_ms);
CREATE INDEX runs_trigger ON runs (reply_note_id);
COMMIT;
