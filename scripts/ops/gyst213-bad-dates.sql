-- GYST-213: count rows that hold a date which is not a real YYYY-MM-DD day.
--
-- Read-only: one SELECT per column, printing the column name and a count only.
-- No row values are printed. Nothing is changed.
--
-- Run it on a BACKUP COPY of the database, never on the live file:
--   sqlite3 -readonly <backup-copy>.db < scripts/ops/gyst213-bad-dates.sql
--
-- Bad means: not NULL, and either empty (only week_start must never be empty),
-- or text that SQLite cannot read as a date, that SQLite would re-write
-- differently (padding, time part, 2026-2-3, 2026-02-30), or a year before 0001.

SELECT 'projects.start_date' AS column_name, COUNT(*) AS bad_rows FROM projects
 WHERE start_date IS NOT NULL AND start_date <> ''
   AND (date(start_date, '+0 days') IS NULL OR date(start_date, '+0 days') <> start_date OR start_date < '0001-01-01');

SELECT 'projects.target_date' AS column_name, COUNT(*) AS bad_rows FROM projects
 WHERE target_date IS NOT NULL AND target_date <> ''
   AND (date(target_date, '+0 days') IS NULL OR date(target_date, '+0 days') <> target_date OR target_date < '0001-01-01');

SELECT 'project_items.due_date' AS column_name, COUNT(*) AS bad_rows FROM project_items
 WHERE due_date IS NOT NULL AND due_date <> ''
   AND (date(due_date, '+0 days') IS NULL OR date(due_date, '+0 days') <> due_date OR due_date < '0001-01-01');

SELECT 'roadmap_weekly_reviews.week_start' AS column_name, COUNT(*) AS bad_rows FROM roadmap_weekly_reviews
 WHERE week_start IS NOT NULL
   AND (week_start = ''
        OR date(week_start, '+0 days') IS NULL OR date(week_start, '+0 days') <> week_start OR week_start < '0001-01-01');

SELECT 'courses.target_date' AS column_name, COUNT(*) AS bad_rows FROM courses
 WHERE target_date IS NOT NULL AND target_date <> ''
   AND (date(target_date, '+0 days') IS NULL OR date(target_date, '+0 days') <> target_date OR target_date < '0001-01-01');

SELECT 'learning_blocks.due_date' AS column_name, COUNT(*) AS bad_rows FROM learning_blocks
 WHERE due_date IS NOT NULL AND due_date <> ''
   AND (date(due_date, '+0 days') IS NULL OR date(due_date, '+0 days') <> due_date OR due_date < '0001-01-01');

SELECT 'roadmap_milestones.due_date' AS column_name, COUNT(*) AS bad_rows FROM roadmap_milestones
 WHERE due_date IS NOT NULL AND due_date <> ''
   AND (date(due_date, '+0 days') IS NULL OR date(due_date, '+0 days') <> due_date OR due_date < '0001-01-01');
