package repository

import (
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-269: CreateTask now writes the task and its reminder in one transaction;
// CreateTaskTx joins the caller's, and a rollback leaves nothing behind.

func TestCreateTaskStillWritesOneReminder(t *testing.T) {
	r := newTestRepo(t)
	task := models.Task{Title: "Call the example plumber", DueDate: "2026-11-25", ReminderTime: "09:30"}
	if err := r.CreateTask(&task); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM reminders WHERE source_type = 'task' AND source_id = ?`, task.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("reminders = %d, err %v", n, err)
	}
}

func TestCreateTaskTxRollsBackWithItsReminder(t *testing.T) {
	r := newTestRepo(t)
	tx, err := r.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	task := models.Task{Title: "Water the example ferns", DueDate: "2026-11-25", ReminderTime: "08:00"}
	if err := r.CreateTaskTx(tx, &task); err != nil {
		t.Fatal(err)
	}
	if task.ID == 0 {
		t.Fatal("no id")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var tasks, reminders int
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM tasks`).Scan(&tasks)
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM reminders`).Scan(&reminders)
	if tasks != 0 || reminders != 0 {
		t.Fatalf("rollback left %d tasks, %d reminders", tasks, reminders)
	}
}

func TestCreateProjectTxRollsBack(t *testing.T) {
	r := newTestRepo(t)
	tx, _ := r.db.Begin()
	p := models.Project{Name: "Example garden plan"}
	if err := r.CreateProjectTx(tx, &p); err != nil || p.ID == 0 {
		t.Fatalf("id %d err %v", p.ID, err)
	}
	_ = tx.Rollback()
	var n int
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM projects WHERE name = 'Example garden plan'`).Scan(&n)
	if n != 0 {
		t.Fatal("rollback left a project")
	}
}
