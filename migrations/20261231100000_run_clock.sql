-- Running-time counter and id marks (GYST-202 R0, plan round 2). Additive: two new tables and triggers, no table rebuilt.
-- Rollback: no down migration. An older binary ignores both tables; the triggers stay in force and keep refusing
-- what they refuse (docs/ARCHITECTURE.md, Audit retention). Never delete rows of run_clock or run_marks by hand: a missing
-- counter row is repaired by the app's next tick, a missing run_marks table makes every audit insert fail (the audit
-- triggers below read it). Repair it with docs/runbooks/run-marks-repair.sql, not from a backup: a backup's marks fit
-- only that file's own ids, so after a restore that reuses ids they could delete audit rows early (GYST-369 L3).
-- Rows hold counters, ids and code words only; no SQL clock is used anywhere.
-- PART R0 (running-time counter) -------------------------------------------------------------------------------------
-- seconds: how long the app has run, summed from monotonic differences inside one process. Never the wall clock.
-- nonce: changes with every write. A process adds its interval only if the nonce is the one it wrote last, so two processes
-- never count the same time.
CREATE TABLE run_clock (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    seconds INTEGER NOT NULL CHECK (typeof(seconds) = 'integer' AND seconds BETWEEN 0 AND 100000000000),
    nonce TEXT NOT NULL CHECK (typeof(nonce) = 'text' AND length(nonce) = 32 AND nonce NOT GLOB '*[^a-f0-9]*')
);
-- max_id: the highest row id of the table that existed when the counter showed these seconds.
CREATE TABLE run_marks (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    type TEXT NOT NULL CHECK (type IN ('audit', 'coach_chat')),
    seconds INTEGER NOT NULL CHECK (typeof(seconds) = 'integer' AND seconds >= 0),
    max_id INTEGER NOT NULL CHECK (typeof(max_id) = 'integer')
);
CREATE INDEX idx_run_marks_seconds ON run_marks(type, seconds);
CREATE INDEX idx_run_marks_max ON run_marks(type, max_id);
INSERT INTO run_clock (id, seconds, nonce) VALUES (1, 0, '00000000000000000000000000000000');
-- A lost row may come back, never above the newest mark.
CREATE TRIGGER run_clock_one BEFORE INSERT ON run_clock
WHEN EXISTS (SELECT 1 FROM run_clock) OR NEW.seconds > coalesce((SELECT max(seconds) FROM run_marks), 0)
BEGIN SELECT RAISE(ABORT, 'run_clock insert refused'); END;
CREATE TRIGGER run_clock_keep BEFORE DELETE ON run_clock BEGIN SELECT RAISE(ABORT, 'run_clock stays'); END;
CREATE TRIGGER run_clock_step BEFORE UPDATE ON run_clock
WHEN NEW.id IS NOT 1 OR NEW.seconds < OLD.seconds OR NEW.seconds > OLD.seconds + 900 OR NEW.nonce IS OLD.nonce
BEGIN SELECT RAISE(ABORT, 'run_clock step refused'); END;
CREATE TRIGGER run_marks_insert BEFORE INSERT ON run_marks
WHEN NEW.seconds IS NOT (SELECT seconds FROM run_clock WHERE id = 1)
  OR NEW.max_id <= coalesce((SELECT max(max_id) FROM run_marks WHERE type = NEW.type), 0)
  OR NEW.max_id IS NOT (CASE NEW.type WHEN 'audit' THEN (SELECT max(id) FROM audit_events) ELSE (SELECT max(id) FROM health_coach_messages) END)
  OR EXISTS (SELECT 1 FROM run_marks WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'run mark refused'); END;
-- A mark can only lose ids, never gain any or get older.
CREATE TRIGGER run_marks_step BEFORE UPDATE ON run_marks
WHEN NEW.id IS NOT OLD.id OR NEW.type IS NOT OLD.type OR NEW.seconds IS NOT OLD.seconds OR NEW.max_id > OLD.max_id
BEGIN SELECT RAISE(ABORT, 'run mark step refused'); END;
-- A row stored under an id a mark already covers (Clear and a reset sequence, a moved table, an explicit id) is not old.
CREATE TRIGGER run_marks_chat AFTER INSERT ON health_coach_messages
WHEN EXISTS (SELECT 1 FROM run_marks WHERE type = 'coach_chat' AND max_id >= NEW.id)
BEGIN UPDATE run_marks SET max_id = NEW.id - 1 WHERE type = 'coach_chat' AND max_id >= NEW.id; END;
CREATE TRIGGER run_marks_audit AFTER INSERT ON audit_events
WHEN EXISTS (SELECT 1 FROM run_marks WHERE type = 'audit' AND max_id >= NEW.id)
BEGIN UPDATE run_marks SET max_id = NEW.id - 1 WHERE type = 'audit' AND max_id >= NEW.id; END;
CREATE TRIGGER chat_id_fixed BEFORE UPDATE ON health_coach_messages WHEN NEW.id IS NOT OLD.id
BEGIN SELECT RAISE(ABORT, 'message id is fixed'); END;
CREATE TRIGGER chat_id_positive AFTER INSERT ON health_coach_messages WHEN NEW.id <= 0
BEGIN SELECT RAISE(ABORT, 'message id'); END;
-- The audit triggers of part W1 that are about ids, not agents, ship here because the marks need them.
CREATE TRIGGER audit_rows_fixed BEFORE UPDATE ON audit_events BEGIN SELECT RAISE(ABORT, 'audit rows are fixed'); END;
CREATE TRIGGER audit_rows_id AFTER INSERT ON audit_events WHEN NEW.id <= 0 BEGIN SELECT RAISE(ABORT, 'audit id'); END;
CREATE TRIGGER audit_rows_replace BEFORE INSERT ON audit_events
WHEN NEW.id > 0 AND EXISTS (SELECT 1 FROM audit_events WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'audit rows are fixed'); END;
