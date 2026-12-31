-- Tainted Secretary cards stay tainted when a list tool reads them back (GYST-356, S11). Additive.
-- secretary_tainted: 1 on a task or project that was created from a Secretary card whose
--   turn had read outside text; NULL or 0 for everything else. Nullable on purpose: the
--   later-migrations guard (integration_clients_migrate_test.go) allows only plain nullable
--   columns on old tables, and the Secretary reads the flag as "= 1" only.
-- (b) Backfill, exact match only: the audit row (action, outcome success, detail tainted=1)
--   or the applied approval (tainted=1) must name this very row as 'task:<id>' /
--   'project:<id>' (never CAST(substr)), so task N never flags project N.
-- (c) Old chats, fail closed: a saved reply that called list_tasks or list_projects may
--   already hold card text and has tainted=0. It flips to 1; the cost is one Clear. looked_at
--   is a comma list of tool names, matched whole. NULL rows already read as tainted and
--   are left alone.
-- Rollback:
--   ALTER TABLE tasks DROP COLUMN secretary_tainted;
--   ALTER TABLE projects DROP COLUMN secretary_tainted;
--   then delete this file's row from schema_migrations. The assistant_turns flips in (c)
--   are not undone (fail closed). If the code is rolled back but the columns stay, cards
--   confirmed under the old code get no flag and this backfill never reruns: rerun
--   statements (b) below by hand before rolling forward.
ALTER TABLE tasks ADD COLUMN secretary_tainted INTEGER CHECK (secretary_tainted IS NULL OR secretary_tainted IN (0, 1));
ALTER TABLE projects ADD COLUMN secretary_tainted INTEGER CHECK (secretary_tainted IS NULL OR secretary_tainted IN (0, 1));

UPDATE tasks SET secretary_tainted = 1 WHERE
    EXISTS (SELECT 1 FROM audit_events a WHERE a.action = 'secretary.task.create' AND a.outcome = 'success'
            AND a.detail = 'tainted=1' AND a.target_ref = 'task:' || tasks.id)
 OR EXISTS (SELECT 1 FROM approval_requests q WHERE q.kind = 'task.create' AND q.status = 'applied'
            AND q.tainted = 1 AND q.target_ref = 'task:' || tasks.id);

UPDATE projects SET secretary_tainted = 1 WHERE
    EXISTS (SELECT 1 FROM audit_events a WHERE a.action = 'secretary.project.create' AND a.outcome = 'success'
            AND a.detail = 'tainted=1' AND a.target_ref = 'project:' || projects.id)
 OR EXISTS (SELECT 1 FROM approval_requests q WHERE q.kind = 'project.create' AND q.status = 'applied'
            AND q.tainted = 1 AND q.target_ref = 'project:' || projects.id);

UPDATE assistant_turns SET tainted = 1 WHERE role = 'assistant' AND tainted = 0
    AND ((',' || looked_at || ',') LIKE '%,list_tasks,%' OR (',' || looked_at || ',') LIKE '%,list_projects,%');
