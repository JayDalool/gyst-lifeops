-- GYST-202 R0 repair step: run_marks lost or damaged. Every audit insert and every Coach message then fails,
-- because their triggers read run_marks (docs/ARCHITECTURE.md, Audit events, Retention). Run it with the app
-- stopped (docs/runbooks/restore.md B3) and after a fresh `lifeops backup` if the database still opens:
--   sudo sqlite3 -bail <data folder>/lifeops.db < docs/runbooks/run-marks-repair.sql
-- then start the app and check Settings > Data > Running time. -bail stops at the first error, and the open
-- transaction is then rolled back: nothing changes.
-- It puts run_marks back empty, with the same table, indexes and triggers as
-- migrations/20261231100000_run_clock.sql (internal/repository/run_marks_repair_test.go compares them). Empty is
-- safe: the next tick marks today's newest ids, so no row is deleted early; rows that existed go up to a year
-- later than they would have. Marks are not copied from a backup: they are right only for that file's own ids.
BEGIN IMMEDIATE;
DROP TABLE IF EXISTS run_marks;
CREATE TABLE run_marks (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    type TEXT NOT NULL CHECK (type IN ('audit', 'coach_chat')),
    seconds INTEGER NOT NULL CHECK (typeof(seconds) = 'integer' AND seconds >= 0),
    max_id INTEGER NOT NULL CHECK (typeof(max_id) = 'integer')
);
CREATE INDEX idx_run_marks_seconds ON run_marks(type, seconds);
CREATE INDEX idx_run_marks_max ON run_marks(type, max_id);
CREATE TRIGGER run_marks_insert BEFORE INSERT ON run_marks
WHEN NEW.seconds IS NOT (SELECT seconds FROM run_clock WHERE id = 1)
  OR NEW.max_id <= coalesce((SELECT max(max_id) FROM run_marks WHERE type = NEW.type), 0)
  OR NEW.max_id IS NOT (CASE NEW.type WHEN 'audit' THEN (SELECT max(id) FROM audit_events) ELSE (SELECT max(id) FROM health_coach_messages) END)
  OR EXISTS (SELECT 1 FROM run_marks WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'run mark refused'); END;
CREATE TRIGGER run_marks_step BEFORE UPDATE ON run_marks
WHEN NEW.id IS NOT OLD.id OR NEW.type IS NOT OLD.type OR NEW.seconds IS NOT OLD.seconds OR NEW.max_id > OLD.max_id
BEGIN SELECT RAISE(ABORT, 'run mark step refused'); END;
COMMIT;
