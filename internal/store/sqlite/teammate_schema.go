package sqlite

func teammateSchemaStatements() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS teammate_generations (
			singleton       INTEGER PRIMARY KEY CHECK(singleton = 1),
			last_generation INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS teammate_claims (
			namespace           TEXT NOT NULL,
			teammate_uid        TEXT NOT NULL,
			issuer              TEXT NOT NULL,
			subject             TEXT NOT NULL,
			agent_uid           TEXT NOT NULL,
			service_account_uid TEXT NOT NULL,
			state               TEXT NOT NULL CHECK(state IN ('Pending', 'Held', 'Suspended', 'Retiring')),
			generation          INTEGER NOT NULL CHECK(generation > 0),
			stop_generation     INTEGER NOT NULL CHECK(stop_generation > 0),
			hourly_limit        INTEGER NOT NULL,
			wake_hourly_limit   INTEGER NOT NULL,
			wake_daily_limit    INTEGER NOT NULL,
			rotate_at_messages  INTEGER NOT NULL,
			retain_epochs       INTEGER NOT NULL,
			max_age_ns          INTEGER NOT NULL,
			last_wake_at_ns     INTEGER NOT NULL DEFAULT 0,
			purged              INTEGER NOT NULL DEFAULT 0 CHECK(purged IN (0, 1)),
			created_at_ns       INTEGER NOT NULL,
			updated_at_ns       INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_teammate_claims_agent
			ON teammate_claims(agent_uid)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_teammate_claims_service_account
			ON teammate_claims(service_account_uid)`,
		`CREATE TABLE IF NOT EXISTS teammate_conversations (
			namespace             TEXT NOT NULL,
			teammate_uid          TEXT NOT NULL,
			epoch                 INTEGER NOT NULL,
			next_order            INTEGER NOT NULL,
			completed_sequence    INTEGER NOT NULL DEFAULT 0,
			last_claim_generation INTEGER NOT NULL DEFAULT 0,
			created_at_ns         INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid)
		)`,
		`CREATE TABLE IF NOT EXISTS teammate_epochs (
			namespace      TEXT NOT NULL,
			teammate_uid   TEXT NOT NULL,
			epoch          INTEGER NOT NULL,
			charter_digest TEXT NOT NULL DEFAULT '',
			soul_digest    TEXT NOT NULL DEFAULT '',
			soul_pinned    INTEGER NOT NULL DEFAULT 0 CHECK(soul_pinned IN (0, 1)),
			end_order      INTEGER NOT NULL DEFAULT 0,
			created_at_ns  INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid, epoch)
		)`,
		`CREATE TABLE IF NOT EXISTS teammate_entries (
			namespace          TEXT NOT NULL,
			teammate_uid       TEXT NOT NULL,
			entry_id           TEXT NOT NULL,
			kind               TEXT NOT NULL CHECK(kind IN ('message', 'wake')),
			state              TEXT NOT NULL CHECK(state IN ('Queued', 'Claimed', 'Bound', 'Running', 'Staged', 'Completed')),
			outcome            TEXT NOT NULL DEFAULT '',
			epoch              INTEGER NOT NULL,
			input_id           TEXT NOT NULL,
			input_order        INTEGER NOT NULL,
			reply_id           TEXT NOT NULL DEFAULT '',
			task_name          TEXT NOT NULL DEFAULT '',
			task_uid           TEXT NOT NULL DEFAULT '',
			attempt_id         TEXT NOT NULL DEFAULT '',
			claim_generation   INTEGER NOT NULL DEFAULT 0,
			stop_generation    INTEGER NOT NULL DEFAULT 0,
			replay_boundary    INTEGER NOT NULL DEFAULT 0,
			completed_sequence INTEGER NOT NULL DEFAULT 0,
			lease_until_ns     INTEGER NOT NULL DEFAULT 0,
			soul_digest        TEXT NOT NULL DEFAULT '',
			charter_digest     TEXT NOT NULL DEFAULT '',
			created_at_ns      INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid, entry_id)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_teammate_entries_active
			ON teammate_entries(namespace, teammate_uid) WHERE state IN ('Claimed', 'Bound', 'Running', 'Staged')`,
		`CREATE INDEX IF NOT EXISTS idx_teammate_entries_queue
			ON teammate_entries(namespace, teammate_uid, state, input_order)`,
		`CREATE INDEX IF NOT EXISTS idx_teammate_entries_completed
			ON teammate_entries(namespace, teammate_uid, epoch, completed_sequence)`,
		`CREATE TABLE IF NOT EXISTS teammate_messages (
			namespace      TEXT NOT NULL,
			teammate_uid   TEXT NOT NULL,
			message_id     TEXT NOT NULL,
			entry_id       TEXT NOT NULL,
			reply_to       TEXT NOT NULL DEFAULT '',
			message_order  INTEGER NOT NULL,
			epoch          INTEGER NOT NULL,
			kind           TEXT NOT NULL,
			role           TEXT NOT NULL,
			sender_issuer  TEXT NOT NULL DEFAULT '',
			sender_subject TEXT NOT NULL DEFAULT '',
			sender_method  TEXT NOT NULL DEFAULT '',
			channel        TEXT NOT NULL,
			schema_version INTEGER NOT NULL,
			body           TEXT NOT NULL,
			created_at_ns  INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid, message_id)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_teammate_messages_order
			ON teammate_messages(namespace, teammate_uid, message_order)`,
		`CREATE INDEX IF NOT EXISTS idx_teammate_messages_entry
			ON teammate_messages(namespace, teammate_uid, entry_id)`,
		`CREATE TABLE IF NOT EXISTS teammate_stages (
			namespace        TEXT NOT NULL,
			teammate_uid     TEXT NOT NULL,
			entry_id         TEXT NOT NULL,
			attempt_id       TEXT NOT NULL,
			claim_generation INTEGER NOT NULL,
			body             TEXT NOT NULL,
			created_at_ns    INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid, entry_id)
		)`,
		`CREATE TABLE IF NOT EXISTS teammate_receipts (
			namespace      TEXT NOT NULL,
			teammate_uid   TEXT NOT NULL,
			key_digest     TEXT NOT NULL,
			request_digest TEXT NOT NULL,
			entry_id       TEXT NOT NULL DEFAULT '',
			kind           TEXT NOT NULL,
			outcome        TEXT NOT NULL DEFAULT '',
			accepted       INTEGER NOT NULL CHECK(accepted IN (0, 1)),
			created_at_ns  INTEGER NOT NULL,
			PRIMARY KEY (namespace, teammate_uid, key_digest)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_teammate_receipts_quota
			ON teammate_receipts(namespace, teammate_uid, kind, accepted, created_at_ns)`,
		`CREATE INDEX IF NOT EXISTS idx_teammate_receipts_entry
			ON teammate_receipts(namespace, teammate_uid, entry_id) WHERE entry_id <> ''`,
	}
}
