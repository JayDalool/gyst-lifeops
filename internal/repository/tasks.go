package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/xp"
)

const taskColumns = `id, uuid, title, description, category, priority, status,
	COALESCE(due_date, ''), repeat_type, COALESCE(reminder_time, ''),
	stars_reward, proof_required, proof_type, COALESCE(proof_url, ''), COALESCE(proof_path, ''), stars_awarded,
	created_at, updated_at, COALESCE(completed_at, ''), COALESCE(archived_at, '')`

func (r *Repository) ListTasks(includeArchived bool) ([]models.Task, error) {
	where := "WHERE archived_at IS NULL"
	if includeArchived {
		where = ""
	}

	rows, err := r.db.Query(fmt.Sprintf(`SELECT %s FROM tasks %s
		ORDER BY
			CASE priority WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END,
			CASE WHEN due_date IS NULL THEN 1 ELSE 0 END,
			due_date,
			created_at DESC,
			id ASC`, taskColumns, where))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (r *Repository) ListActiveOneTimeOverdueTasks(today string) ([]models.Task, error) {
	rows, err := r.db.Query(fmt.Sprintf(`SELECT %s FROM tasks
		WHERE archived_at IS NULL
			AND repeat_type = 'none'
			AND status = 'pending'
			AND due_date IS NOT NULL
			AND due_date < ?
		ORDER BY due_date, CASE priority WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END`, taskColumns), today)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []models.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// MoveOverdueTaskToDate sets a task's due date to today, but only when the task
// is still overdue: one-time, pending, not archived and due before today. It
// reports whether a row changed; any other task is left untouched. The task's
// reminder row is re-synced so it follows the new date.
func (r *Repository) MoveOverdueTaskToDate(id int64, today string) (bool, error) {
	res, err := r.db.Exec(`UPDATE tasks
		SET due_date = ?, updated_at = CURRENT_TIMESTAMP, sync_version = sync_version + 1
		WHERE id = ?
			AND archived_at IS NULL
			AND repeat_type = 'none'
			AND status = 'pending'
			AND due_date IS NOT NULL
			AND due_date < ?`, today, id, today)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, r.syncTaskReminder(id)
}

func (r *Repository) TaskByID(id int64) (models.Task, error) {
	task, err := scanTask(r.db.QueryRow(fmt.Sprintf(`SELECT %s FROM tasks WHERE id = ?`, taskColumns), id))
	if errors.Is(err, sql.ErrNoRows) {
		return models.Task{}, err
	}
	return task, err
}

func (r *Repository) TaskChecklist(taskID int64) ([]models.TaskChecklistItem, error) {
	rows, err := r.db.Query(`SELECT id, task_id, title, status, sort_order, created_at, updated_at,
		COALESCE(completed_at, '') FROM task_checklist_items WHERE task_id = ? ORDER BY sort_order, id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []models.TaskChecklistItem
	for rows.Next() {
		var item models.TaskChecklistItem
		if err := rows.Scan(&item.ID, &item.TaskID, &item.Title, &item.Status, &item.SortOrder, &item.CreatedAt, &item.UpdatedAt, &item.CompletedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *Repository) AddTaskChecklistItems(taskID int64, items []models.TaskChecklistItem) error {
	return r.AddTaskChecklistItemsContext(context.Background(), taskID, items)
}

func (r *Repository) AddTaskChecklistItemsContext(ctx context.Context, taskID int64, items []models.TaskChecklistItem) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		tx := immediateStatements{ctx: ctx, conn: conn}
		var offset int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM task_checklist_items WHERE task_id = ?`, taskID).Scan(&offset); err != nil {
			return err
		}
		for i, item := range items {
			if strings.TrimSpace(item.Title) == "" {
				continue
			}
			status := "pending"
			if item.Status == "completed" {
				status = "completed"
			}
			_, err := tx.Exec(`INSERT INTO task_checklist_items (task_id, title, status, sort_order, completed_at)
				VALUES (?, ?, ?, ?, CASE WHEN ? = 'completed' THEN CURRENT_TIMESTAMP ELSE NULL END)`, taskID, item.Title, status, offset+i+1, status)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Repository) SetTaskChecklistStatus(taskID, itemID int64, status string) error {
	if status != "pending" && status != "completed" {
		return fmt.Errorf("unsupported checklist status %q", status)
	}
	res, err := r.db.Exec(`UPDATE task_checklist_items SET status = ?, completed_at = CASE WHEN ? = 'completed' THEN CURRENT_TIMESTAMP ELSE NULL END,
		updated_at = CURRENT_TIMESTAMP WHERE id = ? AND task_id = ?`, status, status, itemID, taskID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

// CreateTask inserts a task and syncs its reminder in one transaction.
func (r *Repository) CreateTask(task *models.Task) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := r.CreateTaskTx(tx, task); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTaskTx is CreateTask on the caller's transaction (GYST-269): a confirmed
// Secretary proposal writes the task, its reminder and its audit rows in the one
// transaction that also flips the approval row, so nothing else waits on the
// write lock and a failure leaves no half-made task. Nothing here commits.
func (r *Repository) CreateTaskTx(tx *sql.Tx, task *models.Task) error {
	task.Category = clean(task.Category, "personal")
	task.Priority = clean(task.Priority, "medium")
	task.Status = clean(task.Status, "pending")
	task.RepeatType = clean(task.RepeatType, "none")
	task.ProofType = cleanProofType(task.ProofType)
	if task.StarsReward <= 0 {
		task.StarsReward = xp.TaskReward(task.Priority)
	}

	res, err := tx.Exec(`INSERT INTO tasks
		(title, description, category, priority, status, due_date, repeat_type, reminder_time,
		 stars_reward, proof_required, proof_type, proof_url, proof_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.Title,
		task.Description,
		task.Category,
		task.Priority,
		task.Status,
		nullString(task.DueDate),
		task.RepeatType,
		nullString(task.ReminderTime),
		task.StarsReward,
		boolFlag(task.ProofRequired),
		task.ProofType,
		nullString(task.ProofURL),
		nullString(task.ProofPath),
	)
	if err != nil {
		return err
	}
	task.ID, err = res.LastInsertId()
	if err != nil {
		return err
	}
	return syncTaskReminderTx(tx, task.ID)
}

func (r *Repository) UpdateTask(task *models.Task) error {
	task.Category = clean(task.Category, "personal")
	task.Priority = clean(task.Priority, "medium")
	task.Status = clean(task.Status, "pending")
	task.RepeatType = clean(task.RepeatType, "none")
	task.ProofType = cleanProofType(task.ProofType)
	if task.StarsReward <= 0 {
		task.StarsReward = xp.TaskReward(task.Priority)
	}

	_, err := r.db.Exec(`UPDATE tasks SET
		title = ?,
		description = ?,
		category = ?,
		priority = ?,
		status = ?,
		due_date = ?,
		repeat_type = ?,
		reminder_time = ?,
		stars_reward = ?,
		proof_required = ?,
		proof_type = ?,
		proof_url = ?,
		proof_path = ?,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ?`,
		task.Title,
		task.Description,
		task.Category,
		task.Priority,
		task.Status,
		nullString(task.DueDate),
		task.RepeatType,
		nullString(task.ReminderTime),
		task.StarsReward,
		boolFlag(task.ProofRequired),
		task.ProofType,
		nullString(task.ProofURL),
		nullString(task.ProofPath),
		task.ID,
	)
	if err != nil {
		return err
	}
	return r.syncTaskReminder(task.ID)
}

func (r *Repository) ArchiveTask(id int64) error {
	_, err := r.db.Exec(`UPDATE tasks SET
		archived_at = CURRENT_TIMESTAMP,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ?`, id)
	if err != nil {
		return err
	}
	_, err = r.db.Exec(`UPDATE reminders SET
		status = 'dismissed',
		dismissed_at = CURRENT_TIMESTAMP,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE source_type = 'task' AND source_id = ?`, id)
	return err
}

func (r *Repository) SetTaskOccurrenceStatus(taskID int64, occurrenceDate, status string) error {
	if status != "completed" && status != "skipped" {
		return fmt.Errorf("unsupported task status %q", status)
	}

	task, err := r.TaskByID(taskID)
	if err != nil {
		return err
	}
	if occurrenceDate == "" {
		occurrenceDate = task.DueDate
	}
	if status == "completed" && task.ProofRequired && !taskHasProof(task) {
		return fmt.Errorf("%w: task %d requires valid %s proof before completion", ErrProofRequired, task.ID, task.ProofType)
	}

	tx, err := r.db.Begin()
	if err != nil {
		return err
	}

	occurrenceAward := 0
	if task.RepeatType != "none" && status == "completed" {
		occurrenceAward = max(task.StarsReward, 1)
	}
	_, err = tx.Exec(`INSERT INTO task_completions
		(task_id, occurrence_date, status, completed_at, stars_awarded)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP, ?)
		ON CONFLICT(task_id, occurrence_date) DO UPDATE SET
			status = excluded.status,
			completed_at = CURRENT_TIMESTAMP,
			stars_awarded = CASE
				WHEN excluded.status = 'completed' AND task_completions.stars_awarded = 0 THEN excluded.stars_awarded
				ELSE task_completions.stars_awarded
			END,
			updated_at = CURRENT_TIMESTAMP,
			sync_version = task_completions.sync_version + 1`,
		taskID,
		occurrenceDate,
		status,
		occurrenceAward,
	)
	if err != nil {
		tx.Rollback()
		return err
	}

	if task.RepeatType == "none" {
		completedAt := "CURRENT_TIMESTAMP"
		if status == "skipped" {
			completedAt = "NULL"
		}
		award := 0
		if status == "completed" && task.StarsAwarded == 0 {
			award = task.StarsReward
			if taskHasProof(task) {
				award += proofBonus(task)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`UPDATE tasks SET
			status = ?,
			completed_at = %s,
			stars_awarded = CASE WHEN ? = 'completed' AND stars_awarded = 0 THEN ? ELSE stars_awarded END,
			updated_at = CURRENT_TIMESTAMP,
			sync_version = sync_version + 1
			WHERE id = ?`, completedAt), status, status, award, taskID); err != nil {
			tx.Rollback()
			return err
		}
		if award > 0 && taskHasProof(task) {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO achievements
				(title, description, stars_bonus, trigger_type, source_task_id)
				VALUES (?, ?, ?, 'proof_submitted', ?)`,
				"Proof submitted",
				task.Title,
				0,
				task.ID,
			); err != nil {
				tx.Rollback()
				return err
			}
		}
	}

	return tx.Commit()
}

// UndoTaskCompletion reverses one completion made from the completion toast.
// It deletes the completed task_completions row for the date (the table's
// CHECK only allows completed/skipped, so pending means "no row") and, for a
// one-off task, returns the task itself to pending with no stars. Skipped
// occurrences are untouched. It reports whether anything was reverted, so a
// second call is a no-op.
func (r *Repository) UndoTaskCompletion(taskID int64, occurrenceDate string) (bool, error) {
	task, err := r.TaskByID(taskID)
	if err != nil {
		return false, err
	}
	if occurrenceDate == "" {
		occurrenceDate = task.DueDate
	}
	tx, err := r.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM task_completions
		WHERE task_id = ? AND occurrence_date = ? AND status = 'completed'`, taskID, occurrenceDate)
	if err != nil {
		return false, err
	}
	n1, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if task.RepeatType == "none" && n1 > 0 {
		if _, err := tx.Exec(`UPDATE tasks SET status = 'pending', completed_at = NULL,
			stars_awarded = 0, updated_at = CURRENT_TIMESTAMP, sync_version = sync_version + 1
			WHERE id = ? AND status = 'completed'`, taskID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n1 > 0, nil
}

func (r *Repository) PlayerStats() (models.PlayerStats, error) {
	var stats models.PlayerStats
	if err := r.db.QueryRow(`SELECT
		COALESCE((SELECT SUM(stars_awarded) FROM tasks), 0) +
		COALESCE((SELECT SUM(stars_awarded) FROM task_completions), 0) +
		COALESCE((SELECT SUM(stars_awarded) FROM project_items), 0) +
		COALESCE((SELECT SUM(stars_bonus) FROM achievements), 0),
		(SELECT COUNT(*) FROM tasks WHERE status = 'completed') +
		(SELECT COUNT(*) FROM task_completions WHERE status = 'completed' AND stars_awarded > 0),
		(SELECT COUNT(*) FROM achievements WHERE trigger_type = 'proof_submitted')
	`).Scan(&stats.TotalStars, &stats.TaskDoneCount, &stats.ProofCount); err != nil {
		return models.PlayerStats{}, err
	}
	stats.CurrentLevel = (stats.TotalStars / xp.XPPerLevel) + 1
	return stats, nil
}

func (r *Repository) CountAchievements() (int, error) {
	var count int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM achievements`).Scan(&count)
	return count, err
}

func (r *Repository) RecentAchievements(limit int) ([]models.Achievement, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := r.db.Query(`SELECT id, title, description, stars_bonus, unlocked_at, trigger_type, created_at
		FROM achievements
		ORDER BY unlocked_at DESC, id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var achievements []models.Achievement
	for rows.Next() {
		var achievement models.Achievement
		if err := rows.Scan(
			&achievement.ID,
			&achievement.Title,
			&achievement.Description,
			&achievement.StarsBonus,
			&achievement.UnlockedAt,
			&achievement.TriggerType,
			&achievement.CreatedAt,
		); err != nil {
			return nil, err
		}
		achievements = append(achievements, achievement)
	}
	return achievements, rows.Err()
}

func cleanProofType(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "photo", "file", "link", "text":
		return strings.TrimSpace(strings.ToLower(value))
	default:
		return "none"
	}
}

func taskHasProof(task models.Task) bool {
	return proofIsValid(task.ProofType, task.ProofURL, task.ProofPath)
}

func proofIsValid(proofType, proofURL, proofPath string) bool {
	switch cleanProofType(proofType) {
	case "link":
		parsed, err := url.ParseRequestURI(strings.TrimSpace(proofURL))
		return err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https")
	case "photo", "file", "text":
		return strings.TrimSpace(proofPath) != ""
	default:
		return false
	}
}

func proofBonus(task models.Task) int {
	if task.ProofRequired || taskHasProof(task) {
		return xp.ProofBonus
	}
	return 0
}

func (r *Repository) TaskCompletionsBetween(startDate, endDate string) ([]models.TaskCompletion, error) {
	rows, err := r.db.Query(`SELECT id, task_id, occurrence_date, status, completed_at, notes
		FROM task_completions
		WHERE occurrence_date >= ? AND occurrence_date <= ?
		ORDER BY occurrence_date`, startDate, endDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var completions []models.TaskCompletion
	for rows.Next() {
		var completion models.TaskCompletion
		if err := rows.Scan(
			&completion.ID,
			&completion.TaskID,
			&completion.OccurrenceDate,
			&completion.Status,
			&completion.CompletedAt,
			&completion.Notes,
		); err != nil {
			return nil, err
		}
		completions = append(completions, completion)
	}
	return completions, rows.Err()
}

func (r *Repository) syncTaskReminder(taskID int64) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := syncTaskReminderTx(tx, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

// syncTaskReminderTx reads the task through tx, not the pool: inside an open
// transaction the pool cannot see the uncommitted row, and a second Begin would
// wait the whole busy timeout on the first one's write lock (GYST-269).
func syncTaskReminderTx(tx *sql.Tx, taskID int64) error {
	task, err := scanTask(tx.QueryRow(fmt.Sprintf(`SELECT %s FROM tasks WHERE id = ?`, taskColumns), taskID))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM reminders WHERE source_type = 'task' AND source_id = ?`, taskID); err != nil {
		return err
	}
	if task.ReminderTime != "" && task.DueDate != "" && task.ArchivedAt == "" {
		if _, err := tx.Exec(`INSERT INTO reminders
			(source_type, source_id, title, reminder_date, reminder_time)
			VALUES ('task', ?, ?, ?, ?)`,
			task.ID,
			task.Title,
			task.DueDate,
			task.ReminderTime,
		); err != nil {
			return err
		}
	}
	return nil
}

// MarkTaskSecretaryTaintedTx flags a task created from a tainted Secretary card
// (GYST-356, S11). It runs on the Confirm transaction, so a failed flag write
// rolls the create back instead of leaving an unflagged task.
func (r *Repository) MarkTaskSecretaryTaintedTx(tx *sql.Tx, id int64) error {
	return markSecretaryTainted(tx, "tasks", id)
}

// SecretaryTaintedTaskIDs is the set of task ids carrying the flag. It is a
// separate read so taskColumns and scanTask, which feed many screens, stay as
// they are.
func (r *Repository) SecretaryTaintedTaskIDs() (map[int64]bool, error) {
	return r.secretaryTaintedIDs("tasks")
}

func markSecretaryTainted(tx *sql.Tx, table string, id int64) error {
	// table is one of two literals from this package, never caller input.
	res, err := tx.Exec(`UPDATE `+table+` SET secretary_tainted = 1 WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("flag %s row %d: %d rows, %v", table, id, n, err)
	}
	return nil
}

func (r *Repository) secretaryTaintedIDs(table string) (map[int64]bool, error) {
	rows, err := r.db.Query(`SELECT id FROM ` + table + ` WHERE secretary_tainted = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}
