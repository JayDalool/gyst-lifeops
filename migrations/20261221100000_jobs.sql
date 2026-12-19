-- Job engine (GYST-200 J1, plan round 2 plus the technical review's C1 to C8). Additive: four new tables, no change to an old one.
-- Rollback: an older binary ignores these tables and they stay. Never delete rows or data/jobs.mark (docs/runbooks/restore.md).
-- Rows hold code words, row ids, hashes, counters and instants. Never a title, text, name, address, endpoint, amount,
-- health value, key, session or provider error text. Instants are clock.FormatInstant (30 characters, UTC); no SQL clock.
CREATE TABLE jobs (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    kind TEXT NOT NULL CHECK (length(kind) BETWEEN 1 AND 48 AND kind NOT GLOB '*[^a-z0-9_.]*'),
    lane TEXT NOT NULL CHECK (lane IN ('critical', 'normal', 'ai')),
    class TEXT NOT NULL CHECK (class IN ('internal', 'read', 'effect')),
    dedupe_key TEXT NOT NULL UNIQUE CHECK (length(dedupe_key) BETWEEN 1 AND 120 AND dedupe_key NOT GLOB '*[^a-z0-9_.:-]*'),
    subject_id INTEGER CHECK (subject_id IS NULL OR subject_id > 0),
    origin TEXT NOT NULL CHECK (origin IN ('schedule', 'catch_up', 'service', 'webhook')),
    state TEXT NOT NULL CHECK (state IN ('ready', 'running', 'done', 'failed', 'unknown', 'held', 'expired')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (typeof(attempts) = 'integer' AND attempts BETWEEN 0 AND 1000),
    missed INTEGER NOT NULL DEFAULT 0 CHECK (typeof(missed) = 'integer' AND missed >= 0),
    -- C6: reported errors and panics (six end the job); lost leases are counted by attempts and do not use these tries.
    failures INTEGER NOT NULL DEFAULT 0 CHECK (typeof(failures) = 'integer' AND failures BETWEEN 0 AND 6),
    due_at TEXT NOT NULL CHECK (length(due_at) = 30 AND due_at GLOB '????-??-??T??:??:??.?????????Z'),
    next_at TEXT NOT NULL CHECK (length(next_at) = 30 AND next_at GLOB '????-??-??T??:??:??.?????????Z'),
    expires_at TEXT CHECK (expires_at IS NULL OR (length(expires_at) = 30 AND expires_at GLOB '????-??-??T??:??:??.?????????Z')),
    claim_token TEXT CHECK (claim_token IS NULL OR (length(claim_token) = 32 AND claim_token NOT GLOB '*[^a-f0-9]*')),
    lease_until TEXT CHECK (lease_until IS NULL OR (length(lease_until) = 30 AND lease_until GLOB '????-??-??T??:??:??.?????????Z')),
    code TEXT CHECK (code IS NULL OR (length(code) BETWEEN 1 AND 32 AND code NOT GLOB '*[^a-z_]*')),
    created_at TEXT NOT NULL CHECK (length(created_at) = 30 AND created_at GLOB '????-??-??T??:??:??.?????????Z'),
    finished_at TEXT CHECK (finished_at IS NULL OR (length(finished_at) = 30 AND finished_at GLOB '????-??-??T??:??:??.?????????Z')),
    CHECK (class <> 'effect' OR expires_at IS NOT NULL),
    CHECK ((state = 'running') = (claim_token IS NOT NULL)),
    CHECK ((state = 'running') = (lease_until IS NOT NULL)),
    CHECK ((state IN ('done', 'failed', 'unknown', 'held', 'expired')) = (finished_at IS NOT NULL))
);
CREATE INDEX idx_jobs_claim ON jobs(lane, state, next_at);

-- One row per attempt of one external call. The row is committed as 'sending' BEFORE the call. Where a code may come from:
-- planned: expired, cancelled, held. sending: not_connected, rejected (web_push 404/410 only, J4), refused (ai only). unknown: absent.
-- Only not_connected allows another attempt.
CREATE TABLE job_effects (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    effect_key TEXT NOT NULL CHECK (length(effect_key) BETWEEN 1 AND 140 AND effect_key NOT GLOB '*[^a-z0-9_.:-]*'),
    attempt INTEGER NOT NULL CHECK (typeof(attempt) = 'integer' AND attempt BETWEEN 1 AND 100),
    client_key TEXT NOT NULL CHECK (length(client_key) = 32 AND client_key NOT GLOB '*[^a-f0-9]*'),
    adapter TEXT NOT NULL CHECK (length(adapter) BETWEEN 1 AND 32 AND adapter NOT GLOB '*[^a-z_]*'),
    state TEXT NOT NULL CHECK (state IN ('planned', 'sending', 'sent', 'not_sent', 'unknown')),
    seq INTEGER UNIQUE CHECK (seq IS NULL OR (typeof(seq) = 'integer' AND seq > 0)),
    claim_token TEXT CHECK (claim_token IS NULL OR (length(claim_token) = 32 AND claim_token NOT GLOB '*[^a-f0-9]*')),
    code TEXT CHECK (code IS NULL OR (length(code) BETWEEN 1 AND 32 AND code NOT GLOB '*[^a-z_]*')),
    checks INTEGER NOT NULL DEFAULT 0 CHECK (typeof(checks) = 'integer' AND checks BETWEEN 0 AND 1000),
    sending_at TEXT CHECK (sending_at IS NULL OR (length(sending_at) = 30 AND sending_at GLOB '????-??-??T??:??:??.?????????Z')),
    settled_at TEXT CHECK (settled_at IS NULL OR (length(settled_at) = 30 AND settled_at GLOB '????-??-??T??:??:??.?????????Z')),
    UNIQUE (effect_key, attempt),
    UNIQUE (client_key, attempt),
    CHECK (state <> 'not_sent' OR (code IS NOT NULL AND code IN ('not_connected', 'rejected', 'refused', 'absent', 'expired', 'cancelled', 'held'))),
    CHECK (code IS NULL OR code <> 'rejected' OR adapter = 'web_push'),
    CHECK (code IS NULL OR code <> 'refused' OR adapter = 'ai'),
    CHECK ((state IN ('sent', 'not_sent', 'unknown')) = (settled_at IS NOT NULL)),
    CHECK ((state IN ('sending', 'sent', 'unknown') OR (state = 'not_sent' AND code IN ('not_connected', 'rejected', 'refused', 'absent')))
           = (seq IS NOT NULL AND claim_token IS NOT NULL AND sending_at IS NOT NULL))
);
CREATE INDEX idx_job_effects_job ON job_effects(job_id, state);

-- Not WITHOUT ROWID: master's health_migrate_test.go:64 reads rowid from every table.
CREATE TABLE job_webhook_events (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    source TEXT NOT NULL CHECK (length(source) BETWEEN 1 AND 32 AND source NOT GLOB '*[^a-z0-9_]*'),
    event_hash TEXT NOT NULL CHECK (length(event_hash) = 64 AND event_hash NOT GLOB '*[^a-f0-9]*'),
    event_at TEXT NOT NULL CHECK (length(event_at) = 30 AND event_at GLOB '????-??-??T??:??:??.?????????Z'),
    received_at TEXT NOT NULL CHECK (length(received_at) = 30 AND received_at GLOB '????-??-??T??:??:??.?????????Z'),
    job_id INTEGER REFERENCES jobs(id) ON DELETE SET NULL,
    UNIQUE (source, event_hash)
);
CREATE INDEX idx_job_webhook_events_received ON job_webhook_events(received_at);
CREATE INDEX idx_job_webhook_events_job ON job_webhook_events(job_id);

-- effect_seq and mark_id are compared at start with data/jobs.mark (restored or copied database). restored_at: effect jobs due
-- before it and webhook events older than it are refused, because their keys may be lost.
CREATE TABLE job_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    effect_seq INTEGER NOT NULL CHECK (typeof(effect_seq) = 'integer' AND effect_seq >= 0),
    mark_id TEXT CHECK (mark_id IS NULL OR (length(mark_id) = 32 AND mark_id NOT GLOB '*[^a-f0-9]*')),
    restored_at TEXT CHECK (restored_at IS NULL OR (length(restored_at) = 30 AND restored_at GLOB '????-??-??T??:??:??.?????????Z')),
    -- C5: the number a restore or adoption raised the counter to. A send needs a number above it, taken after it.
    floor_seq INTEGER NOT NULL DEFAULT 0 CHECK (typeof(floor_seq) = 'integer' AND floor_seq >= 0 AND floor_seq <= effect_seq)
);
INSERT INTO job_state (id, effect_seq) VALUES (1, 0);
CREATE TRIGGER job_state_one BEFORE INSERT ON job_state BEGIN SELECT RAISE(ABORT, 'job_state has one row'); END;
CREATE TRIGGER job_state_keep BEFORE DELETE ON job_state BEGIN SELECT RAISE(ABORT, 'job_state stays'); END;
-- Grows by one, or jumps only together with a new, later restored_at.
CREATE TRIGGER job_state_step BEFORE UPDATE ON job_state
WHEN NEW.id IS NOT OLD.id
  OR (OLD.restored_at IS NOT NULL AND (NEW.restored_at IS NULL OR (NEW.restored_at IS NOT OLD.restored_at AND NEW.restored_at <= OLD.restored_at)))
  OR (NEW.floor_seq IS NOT OLD.floor_seq AND (NEW.restored_at IS OLD.restored_at OR NEW.floor_seq < OLD.floor_seq))
  OR (NEW.effect_seq NOT IN (OLD.effect_seq, OLD.effect_seq + 1) AND (NEW.effect_seq < OLD.effect_seq OR NEW.restored_at IS OLD.restored_at))
  OR (NEW.mark_id IS NULL AND OLD.mark_id IS NOT NULL)
  OR (NEW.mark_id IS NOT OLD.mark_id AND OLD.mark_id IS NOT NULL AND NEW.restored_at IS OLD.restored_at)
BEGIN SELECT RAISE(ABORT, 'job_state step refused'); END;

CREATE TRIGGER jobs_insert BEFORE INSERT ON jobs
WHEN NEW.state <> 'ready' OR NEW.attempts <> 0
  OR EXISTS (SELECT 1 FROM jobs WHERE id = NEW.id OR dedupe_key = NEW.dedupe_key)
  OR (NEW.class = 'effect' AND EXISTS (SELECT 1 FROM job_state WHERE restored_at IS NOT NULL AND NEW.due_at < restored_at))
BEGIN SELECT RAISE(ABORT, 'job insert refused'); END;
CREATE TRIGGER jobs_identity BEFORE UPDATE ON jobs
WHEN NEW.id IS NOT OLD.id OR NEW.kind IS NOT OLD.kind OR NEW.lane IS NOT OLD.lane OR NEW.class IS NOT OLD.class OR NEW.dedupe_key IS NOT OLD.dedupe_key
  OR NEW.subject_id IS NOT OLD.subject_id OR NEW.origin IS NOT OLD.origin OR NEW.due_at IS NOT OLD.due_at OR NEW.expires_at IS NOT OLD.expires_at
  OR NEW.created_at IS NOT OLD.created_at OR NEW.missed IS NOT OLD.missed
BEGIN SELECT RAISE(ABORT, 'job identity is fixed'); END;
CREATE TRIGGER jobs_failures BEFORE UPDATE ON jobs
WHEN NEW.failures NOT IN (OLD.failures, OLD.failures + 1)
BEGIN SELECT RAISE(ABORT, 'job failures step refused'); END;
-- A claim, and only a claim, adds one attempt. A new token is a new claim.
CREATE TRIGGER jobs_attempts BEFORE UPDATE ON jobs
WHEN NEW.attempts <> OLD.attempts + (NEW.state = 'running' AND NEW.claim_token IS NOT OLD.claim_token)
BEGIN SELECT RAISE(ABORT, 'job attempts step refused'); END;
CREATE TRIGGER jobs_step BEFORE UPDATE ON jobs
WHEN NOT (OLD.state = 'ready' AND NEW.state IN ('ready', 'running', 'held', 'expired'))
  AND NOT (OLD.state = 'running')
  AND NOT (OLD.state = 'unknown' AND NEW.state IN ('done', 'failed'))
BEGIN SELECT RAISE(ABORT, 'job step refused'); END;
-- A finished job has no open effect; unknown wins over every other end.
CREATE TRIGGER jobs_end BEFORE UPDATE ON jobs
WHEN NEW.state IN ('done', 'failed', 'held', 'expired', 'unknown') AND (
  EXISTS (SELECT 1 FROM job_effects WHERE job_id = OLD.id AND state IN ('planned', 'sending'))
  OR (NEW.state <> 'unknown' AND EXISTS (SELECT 1 FROM job_effects WHERE job_id = OLD.id AND state = 'unknown'))
  OR (NEW.state = 'unknown' AND NOT EXISTS (SELECT 1 FROM job_effects WHERE job_id = OLD.id AND state = 'unknown')))
BEGIN SELECT RAISE(ABORT, 'job has open effects'); END;
-- Back to ready only with nothing in doubt.
-- C5: an effect job is done only with an effect, every key's last attempt sent.
CREATE TRIGGER jobs_done BEFORE UPDATE ON jobs
WHEN NEW.state = 'done' AND OLD.class = 'effect' AND (
  NOT EXISTS (SELECT 1 FROM job_effects WHERE job_id = OLD.id AND state = 'sent')
  OR EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id = OLD.id AND e.state <> 'sent'
             AND e.attempt = (SELECT max(attempt) FROM job_effects WHERE effect_key = e.effect_key)))
BEGIN SELECT RAISE(ABORT, 'effect job done without a sent effect'); END;
CREATE TRIGGER jobs_again BEFORE UPDATE ON jobs
WHEN NEW.state = 'ready' AND EXISTS (SELECT 1 FROM job_effects WHERE job_id = OLD.id AND state IN ('sending', 'unknown'))
BEGIN SELECT RAISE(ABORT, 'job has an effect in doubt'); END;
CREATE TRIGGER jobs_keep BEFORE DELETE ON jobs WHEN OLD.state NOT IN ('done', 'failed', 'expired')
BEGIN SELECT RAISE(ABORT, 'open jobs are kept'); END;

CREATE TRIGGER job_effects_insert BEFORE INSERT ON job_effects
WHEN NEW.state <> 'planned' OR NEW.seq IS NOT NULL OR NEW.claim_token IS NOT NULL OR NEW.code IS NOT NULL
  OR EXISTS (SELECT 1 FROM job_effects WHERE id = NEW.id)
  OR NOT EXISTS (SELECT 1 FROM jobs WHERE id = NEW.job_id AND class = 'effect' AND state IN ('ready', 'running'))
  OR EXISTS (SELECT 1 FROM job_effects WHERE effect_key = NEW.effect_key AND (state <> 'not_sent' OR code <> 'not_connected'
       OR client_key <> NEW.client_key OR job_id <> NEW.job_id OR adapter <> NEW.adapter))
  OR NEW.attempt <> 1 + (SELECT count(*) FROM job_effects WHERE effect_key = NEW.effect_key)
  OR EXISTS (SELECT 1 FROM job_effects WHERE client_key = NEW.client_key AND effect_key <> NEW.effect_key)
  OR EXISTS (SELECT 1 FROM job_effects e JOIN jobs j ON j.id = e.job_id WHERE e.job_id = NEW.job_id AND j.lane IN ('critical', 'ai') AND e.effect_key <> NEW.effect_key)
BEGIN SELECT RAISE(ABORT, 'effect insert refused'); END;
CREATE TRIGGER job_effects_checks BEFORE UPDATE ON job_effects
WHEN NEW.checks NOT IN (OLD.checks, OLD.checks + 1)
BEGIN SELECT RAISE(ABORT, 'effect checks never fall'); END;
CREATE TRIGGER job_effects_step BEFORE UPDATE ON job_effects
WHEN NOT (NEW.state = OLD.state AND OLD.state IN ('planned', 'sending', 'unknown') AND NEW.code IS OLD.code)
  AND NOT (OLD.state = 'planned' AND NEW.state = 'sending')
  AND NOT (OLD.state = 'planned' AND NEW.state = 'not_sent' AND NEW.code IN ('expired', 'cancelled', 'held'))
  AND NOT (OLD.state = 'sending' AND NEW.state IN ('sent', 'unknown'))
  AND NOT (OLD.state = 'sending' AND NEW.state = 'not_sent' AND NEW.code IN ('not_connected', 'rejected', 'refused'))
  AND NOT (OLD.state = 'unknown' AND NEW.state = 'sent')
  AND NOT (OLD.state = 'unknown' AND NEW.state = 'not_sent' AND NEW.code = 'absent')
BEGIN SELECT RAISE(ABORT, 'effect step refused'); END;
-- The sending step: the job is running, the token is the claim's, before expiry and lease end, and seq is the counter just taken.
CREATE TRIGGER job_effects_send BEFORE UPDATE ON job_effects
WHEN OLD.state = 'planned' AND NEW.state = 'sending' AND (
  NOT EXISTS (SELECT 1 FROM jobs WHERE id = OLD.job_id AND state = 'running' AND claim_token = NEW.claim_token
              AND NEW.sending_at < expires_at AND NEW.sending_at < lease_until)
  OR NEW.seq IS NOT (SELECT effect_seq FROM job_state WHERE id = 1)
  OR NEW.seq <= (SELECT floor_seq FROM job_state WHERE id = 1)
  OR EXISTS (SELECT 1 FROM job_effects WHERE seq = NEW.seq))
BEGIN SELECT RAISE(ABORT, 'sending refused'); END;
CREATE TRIGGER job_effects_identity BEFORE UPDATE ON job_effects
WHEN NEW.id IS NOT OLD.id OR NEW.job_id IS NOT OLD.job_id OR NEW.effect_key IS NOT OLD.effect_key OR NEW.attempt IS NOT OLD.attempt
  OR NEW.client_key IS NOT OLD.client_key OR NEW.adapter IS NOT OLD.adapter
  OR (NOT (OLD.state = 'planned' AND NEW.state = 'sending')
      AND (NEW.seq IS NOT OLD.seq OR NEW.claim_token IS NOT OLD.claim_token OR NEW.sending_at IS NOT OLD.sending_at))
BEGIN SELECT RAISE(ABORT, 'effect identity is fixed'); END;
CREATE TRIGGER job_effects_keep BEFORE DELETE ON job_effects
WHEN OLD.state NOT IN ('sent', 'not_sent') OR EXISTS (SELECT 1 FROM jobs WHERE id = OLD.job_id AND state NOT IN ('done', 'failed', 'expired'))
BEGIN SELECT RAISE(ABORT, 'effects are kept'); END;
-- When the last unknown effect is answered, its unknown job is done.
CREATE TRIGGER job_effects_resolved AFTER UPDATE ON job_effects
WHEN OLD.state = 'unknown' AND NEW.state IN ('sent', 'not_sent')
  AND NOT EXISTS (SELECT 1 FROM job_effects WHERE job_id = NEW.job_id AND state = 'unknown')
BEGIN
  UPDATE jobs SET state = 'done', code = 'resolved' WHERE id = NEW.job_id AND state = 'unknown'
    AND NOT EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id = NEW.job_id AND e.state <> 'sent'
                    AND e.attempt = (SELECT max(attempt) FROM job_effects WHERE effect_key = e.effect_key));
  UPDATE jobs SET state = 'failed', code = 'absent' WHERE id = NEW.job_id AND state = 'unknown';
END;

CREATE TRIGGER job_webhook_events_insert BEFORE INSERT ON job_webhook_events
WHEN EXISTS (SELECT 1 FROM job_webhook_events WHERE id = NEW.id OR (source = NEW.source AND event_hash = NEW.event_hash))
  OR EXISTS (SELECT 1 FROM job_state WHERE restored_at IS NOT NULL AND NEW.event_at < restored_at)
BEGIN SELECT RAISE(ABORT, 'webhook event refused'); END;
CREATE TRIGGER job_webhook_events_fixed BEFORE UPDATE ON job_webhook_events
WHEN NEW.id IS NOT OLD.id OR NEW.source IS NOT OLD.source OR NEW.event_hash IS NOT OLD.event_hash OR NEW.event_at IS NOT OLD.event_at OR NEW.received_at IS NOT OLD.received_at
  OR NEW.job_id IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'webhook event is fixed'); END;
-- Back: no down migration. The older binary ignores the tables; they stay.
