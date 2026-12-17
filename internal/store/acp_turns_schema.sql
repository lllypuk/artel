CREATE TABLE IF NOT EXISTS acp_turns (
 claim_id TEXT PRIMARY KEY NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 participant TEXT NOT NULL,
 role TEXT NOT NULL CHECK(role IN ('coordinator','developer')),
 card_id TEXT,
 status TEXT NOT NULL CHECK(status IN ('open','closed')),
 phase TEXT NOT NULL CHECK(phase IN ('setup','running')),
 claimed_at TEXT NOT NULL,
 prompt_started_at TEXT,
 ended_at TEXT,
 reconciled_at TEXT,
 duration_ms INTEGER CHECK(duration_ms IS NULL OR duration_ms >= 0),
 setup_ms INTEGER CHECK(setup_ms IS NULL OR setup_ms >= 0),
 prompt_ms INTEGER CHECK(prompt_ms IS NULL OR prompt_ms >= 0),
 outcome TEXT CHECK(outcome IS NULL OR outcome IN ('completed','stalled','failed_start','timeout','interrupted','released')),
 failure_kind TEXT CHECK(failure_kind IS NULL OR failure_kind IN ('preflight','spawn','init','session','config','timeout','non_end_turn','rpc_error','wire_error','no_handoff','no_longer_ready','daemon_restart')),
 stop_reason TEXT CHECK(stop_reason IS NULL OR stop_reason IN ('end_turn','max_tokens','max_turn_requests','refusal','cancelled')),
 handed_off INTEGER NOT NULL DEFAULT 0 CHECK(handed_off IN (0,1,2)),
 blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1)),
 unblocked_at TEXT,
 session_reused INTEGER CHECK(session_reused IS NULL OR session_reused IN (0,1)),
 adapter TEXT CHECK(adapter IS NULL OR adapter IN ('codex','agy','pi','claude')),
 adapter_version TEXT,
 profile_key TEXT,
 configured_model TEXT,
 configured_level_id TEXT,
 configured_level_value TEXT,
 usage_model_calls INTEGER CHECK(usage_model_calls IS NULL OR usage_model_calls >= 0),
 usage_input_tokens INTEGER CHECK(usage_input_tokens IS NULL OR usage_input_tokens >= 0),
 usage_output_tokens INTEGER CHECK(usage_output_tokens IS NULL OR usage_output_tokens >= 0),
 usage_cached_read_tokens INTEGER CHECK(usage_cached_read_tokens IS NULL OR usage_cached_read_tokens >= 0),
 usage_cached_write_tokens INTEGER CHECK(usage_cached_write_tokens IS NULL OR usage_cached_write_tokens >= 0),
 usage_thought_tokens INTEGER CHECK(usage_thought_tokens IS NULL OR usage_thought_tokens >= 0),
 usage_total_tokens INTEGER CHECK(usage_total_tokens IS NULL OR usage_total_tokens >= 0),
 usage_cost_amount REAL CHECK(usage_cost_amount IS NULL OR usage_cost_amount >= 0),
 usage_cost_currency TEXT CHECK(usage_cost_currency IS NULL OR length(usage_cost_currency) = 3),
 FOREIGN KEY(request_id, card_id) REFERENCES request_cards(request_id, id),
 CHECK((role = 'coordinator' AND card_id IS NULL) OR (role = 'developer' AND card_id = participant)),
 CHECK((status = 'open' AND outcome IS NULL AND ended_at IS NULL AND reconciled_at IS NULL) OR (status = 'closed' AND outcome IS NOT NULL AND (ended_at IS NOT NULL OR reconciled_at IS NOT NULL))),
 CHECK((usage_cost_amount IS NULL) = (usage_cost_currency IS NULL))
);
CREATE INDEX IF NOT EXISTS acp_turns_project_claimed ON acp_turns(project_id, claimed_at);
CREATE INDEX IF NOT EXISTS acp_turns_request_claimed ON acp_turns(request_id, claimed_at);
CREATE INDEX IF NOT EXISTS acp_turns_card_claimed ON acp_turns(request_id, card_id, claimed_at) WHERE card_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS acp_turns_open ON acp_turns(status, claimed_at) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS acp_turns_blocked_open ON acp_turns(request_id, participant) WHERE blocked = 1 AND unblocked_at IS NULL;

CREATE TABLE IF NOT EXISTS acp_session_usage (
 request_id TEXT NOT NULL,
 participant TEXT NOT NULL,
 session_key TEXT NOT NULL,
 cumulative_cost_amount REAL CHECK(cumulative_cost_amount IS NULL OR cumulative_cost_amount >= 0),
 cumulative_cost_currency TEXT CHECK(cumulative_cost_currency IS NULL OR length(cumulative_cost_currency) = 3),
 clean INTEGER NOT NULL DEFAULT 0 CHECK(clean IN (0,1)),
 PRIMARY KEY(request_id, participant),
 FOREIGN KEY(request_id, participant) REFERENCES acp_assignments(request_id, participant),
 CHECK((cumulative_cost_amount IS NULL) = (cumulative_cost_currency IS NULL))
);
PRAGMA user_version=10;
