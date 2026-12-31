package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/xp"
)

const projectColumns = `id, uuid, COALESCE(parent_project_id, 0), name, description, category, project_kind, status,
	COALESCE(start_date, ''), COALESCE(target_date, ''), notes, unlock_notes,
	COALESCE(depends_on_project_id, 0), auto_unlock,
	created_at, updated_at, COALESCE(archived_at, ''), COALESCE(roadmap_id, 0), pos_x, pos_y, pos_z, COALESCE(color, 'cyan')`

func (r *Repository) ListProjects(includeArchived bool) ([]models.ProjectWithProgress, error) {
	where := "WHERE p.archived_at IS NULL AND p.status != 'archived'"
	if includeArchived {
		where = ""
	}
	return r.listProjectsWhere(where)
}

// ListProjectsByRoadmap returns the projects (trips) that belong to one roadmap.
func (r *Repository) ListProjectsByRoadmap(roadmapID int64) ([]models.ProjectWithProgress, error) {
	return r.listProjectsWhere("WHERE p.roadmap_id = ? AND p.archived_at IS NULL AND p.status != 'archived'", roadmapID)
}

// TopLevelProjectsByRoadmap returns only the roadmap's top-level destinations
// (parent_project_id IS NULL). Subprojects never appear on the galaxy route;
// they live inside their parent's solar system. All non-archived statuses are
// included so done destinations still glow and locked ones still show dimmed.
func (r *Repository) TopLevelProjectsByRoadmap(roadmapID int64) ([]models.ProjectWithProgress, error) {
	return r.listProjectsWhere(
		"WHERE p.roadmap_id = ? AND p.parent_project_id IS NULL AND p.archived_at IS NULL AND p.status != 'archived'",
		roadmapID)
}

// SubProjects returns the child projects (planets/stations) of one parent, any
// non-archived status so locked/upcoming children still render dimmed.
func (r *Repository) SubProjects(parentID int64) ([]models.ProjectWithProgress, error) {
	return r.listProjectsWhere(
		"WHERE p.parent_project_id = ? AND p.archived_at IS NULL AND p.status != 'archived'",
		parentID)
}

func (r *Repository) listProjectsWhere(where string, args ...any) ([]models.ProjectWithProgress, error) {
	rows, err := r.db.Query(fmt.Sprintf(`SELECT %s,
		(SELECT COUNT(*) FROM project_items i WHERE i.project_id = p.id) AS total_items,
		(SELECT COUNT(*) FROM project_items i WHERE i.project_id = p.id AND i.status = 'completed') AS completed_items,
		COALESCE((SELECT i.title FROM project_items i
			WHERE i.project_id = p.id AND i.status = 'pending'
			ORDER BY CASE WHEN i.due_date IS NULL THEN 1 ELSE 0 END, i.due_date, i.sort_order
			LIMIT 1), '') AS next_due_item,
		COALESCE((SELECT i.due_date FROM project_items i
			WHERE i.project_id = p.id AND i.status = 'pending' AND i.due_date IS NOT NULL
			ORDER BY i.due_date, i.sort_order
			LIMIT 1), '')
		FROM projects p
		%s
		ORDER BY
			CASE status WHEN 'active' THEN 0 WHEN 'upcoming' THEN 1 WHEN 'locked' THEN 2 WHEN 'done' THEN 3 ELSE 4 END,
			CASE project_kind WHEN 'main' THEN 0 WHEN 'subproject' THEN 1 ELSE 2 END,
			CASE WHEN target_date IS NULL THEN 1 ELSE 0 END,
			target_date,
			created_at DESC,
			id`, projectColumns, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []models.ProjectWithProgress
	for rows.Next() {
		var item models.ProjectWithProgress
		var autoUnlockFlag int
		if err := rows.Scan(
			&item.Project.ID,
			&item.Project.UUID,
			&item.Project.ParentProjectID,
			&item.Project.Name,
			&item.Project.Description,
			&item.Project.Category,
			&item.Project.ProjectKind,
			&item.Project.Status,
			&item.Project.StartDate,
			&item.Project.TargetDate,
			&item.Project.Notes,
			&item.Project.UnlockNotes,
			&item.Project.DependsOnProjectID,
			&autoUnlockFlag,
			&item.Project.CreatedAt,
			&item.Project.UpdatedAt,
			&item.Project.ArchivedAt,
			&item.Project.RoadmapID,
			&item.Project.PosX,
			&item.Project.PosY,
			&item.Project.PosZ,
			&item.Project.Color,
			&item.TotalItems,
			&item.CompletedItems,
			&item.NextDueItem,
			&item.NextDueDate,
		); err != nil {
			return nil, err
		}
		item.Project.AutoUnlock = autoUnlockFlag == 1
		item.Progress = itemProgress(item.CompletedItems, item.TotalItems)
		projects = append(projects, item)
	}
	return projects, rows.Err()
}

func (r *Repository) ProjectTree() (models.ProjectTree, error) {
	projects, err := r.ListProjects(false)
	if err != nil {
		return models.ProjectTree{}, err
	}
	return buildProjectTree(projects), nil
}

// ProjectTreeByRoadmap builds the trip tree scoped to a single roadmap, used by
// the roadmap-scoped dashboard hero and the Navigation Deck filter.
func (r *Repository) ProjectTreeByRoadmap(roadmapID int64) (models.ProjectTree, error) {
	projects, err := r.ListProjectsByRoadmap(roadmapID)
	if err != nil {
		return models.ProjectTree{}, err
	}
	return buildProjectTree(projects), nil
}

func buildProjectTree(projects []models.ProjectWithProgress) models.ProjectTree {
	tree := models.ProjectTree{Children: map[int64][]models.ProjectWithProgress{}}
	// A project inside a parent cycle has no root and would vanish; the lowest
	// ID of each cycle is shown as a top-level project instead.
	roots := ParentCycleRoots(projects)
	for _, project := range projects {
		project.Momentum = models.ChartData{}
		// Parentage is decided before status: a subproject (any status, incl.
		// locked/upcoming) always nests under its parent and never appears as a
		// top-level destination. Only top-level planned trips reach Upcoming.
		if project.Project.ParentProjectID != 0 && !roots[project.Project.ID] {
			tree.Children[project.Project.ParentProjectID] = append(tree.Children[project.Project.ParentProjectID], project)
			continue
		}
		if state := models.ProjectStateOf(project.Project.Status); state == models.ProjectStatePlanned || state == models.ProjectStateBlocked {
			tree.Upcoming = append(tree.Upcoming, project)
			continue
		}
		tree.Main = append(tree.Main, project)
	}
	return tree
}

func (r *Repository) ProjectByID(id int64) (models.Project, error) {
	project, err := scanProject(r.db.QueryRow(fmt.Sprintf(`SELECT %s FROM projects WHERE id = ?`, projectColumns), id))
	if errors.Is(err, sql.ErrNoRows) {
		return models.Project{}, err
	}
	return project, err
}

func (r *Repository) ProjectWithProgress(id int64) (models.ProjectWithProgress, error) {
	project, err := r.ProjectByID(id)
	if err != nil {
		return models.ProjectWithProgress{}, err
	}

	var total, completed int
	var nextDueItem, nextDueDate string
	if err := r.db.QueryRow(`SELECT
		COUNT(*),
		COUNT(CASE WHEN status = 'completed' THEN 1 END),
		COALESCE((SELECT title FROM project_items WHERE project_id = ? AND status = 'pending'
			ORDER BY CASE WHEN due_date IS NULL THEN 1 ELSE 0 END, due_date, sort_order LIMIT 1), ''),
		COALESCE((SELECT due_date FROM project_items WHERE project_id = ? AND status = 'pending' AND due_date IS NOT NULL
			ORDER BY due_date, sort_order LIMIT 1), '')
		FROM project_items
		WHERE project_id = ?`, id, id, id).Scan(&total, &completed, &nextDueItem, &nextDueDate); err != nil {
		return models.ProjectWithProgress{}, err
	}

	return models.ProjectWithProgress{
		Project:        project,
		TotalItems:     total,
		CompletedItems: completed,
		Progress:       itemProgress(completed, total),
		NextDueItem:    nextDueItem,
		NextDueDate:    nextDueDate,
	}, nil
}

func (r *Repository) CreateProject(project *models.Project) error {
	return r.createProject(r.db, project)
}

// CreateProjectTx is CreateProject on the caller's transaction (GYST-269).
func (r *Repository) CreateProjectTx(tx *sql.Tx, project *models.Project) error {
	return r.createProject(tx, project)
}

func (r *Repository) createProject(db execer, project *models.Project) error {
	if err := checkDates(project.StartDate, project.TargetDate); err != nil {
		return err
	}
	project.Category = clean(project.Category, "other")
	project.Status = cleanProjectStatus(project.Status)
	project.ProjectKind = cleanProjectKind(project.ProjectKind)
	project.Color = cleanProjectColor(project.Color)

	res, err := db.Exec(`INSERT INTO projects
		(parent_project_id, name, description, category, project_kind, status, start_date, target_date, notes,
		 unlock_notes, depends_on_project_id, auto_unlock, roadmap_id, color)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, (`+dashboardRoadmapIDSQL+`)), ?)`,
		nullableInt64(project.ParentProjectID),
		project.Name,
		project.Description,
		project.Category,
		project.ProjectKind,
		project.Status,
		nullString(project.StartDate),
		nullString(project.TargetDate),
		project.Notes,
		project.UnlockNotes,
		nullableInt64(project.DependsOnProjectID),
		boolFlag(project.AutoUnlock),
		nullableInt64(project.RoadmapID),
		project.Color,
	)
	if err != nil {
		return err
	}
	project.ID, err = res.LastInsertId()
	return err
}

func (r *Repository) UpdateProject(project *models.Project) error {
	return r.UpdateProjectContext(context.Background(), project)
}

func (r *Repository) UpdateProjectContext(ctx context.Context, project *models.Project) error {
	if err := checkDates(project.StartDate, project.TargetDate); err != nil {
		return err
	}
	project.Category = clean(project.Category, "other")
	project.Status = cleanProjectStatus(project.Status)
	project.ProjectKind = cleanProjectKind(project.ProjectKind)
	project.Color = cleanProjectColor(project.Color)

	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		tx := immediateStatements{ctx: ctx, conn: conn}
		cycle, err := parentCreatesCycle(tx, project.ID, project.ParentProjectID)
		if err != nil {
			return err
		}
		if cycle {
			return ErrProjectParentCycle
		}
		if _, err := tx.Exec(`UPDATE projects SET
			parent_project_id = ?,
			name = ?,
			description = ?,
			category = ?,
			project_kind = ?,
			status = ?,
			start_date = ?,
			target_date = ?,
			notes = ?,
			unlock_notes = ?,
			depends_on_project_id = ?,
			auto_unlock = ?,
			roadmap_id = COALESCE(?, (`+dashboardRoadmapIDSQL+`)),
			color = ?,
			updated_at = CURRENT_TIMESTAMP,
			sync_version = sync_version + 1
			WHERE id = ?`,
			nullableInt64(project.ParentProjectID),
			project.Name,
			project.Description,
			project.Category,
			project.ProjectKind,
			project.Status,
			nullString(project.StartDate),
			nullString(project.TargetDate),
			project.Notes,
			project.UnlockNotes,
			nullableInt64(project.DependsOnProjectID),
			boolFlag(project.AutoUnlock),
			nullableInt64(project.RoadmapID),
			project.Color,
			project.ID,
		); err != nil {
			return err
		}
		return nil
	})
}

func (r *Repository) ArchiveProject(id int64) error {
	_, err := r.db.Exec(`UPDATE projects SET
		status = 'archived',
		archived_at = CURRENT_TIMESTAMP,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ?`, id)
	return err
}

func (r *Repository) SetProjectStatus(id int64, status string) error {
	status = cleanProjectStatus(status)
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE projects SET
		status = ?,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ?`, status, id); err != nil {
		return err
	}
	if status == "done" {
		if err := awardQuestComplete(tx, id); err != nil {
			return err
		}
		if err := autoUnlockDependents(tx, id, "upcoming"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *Repository) MoveProject(id, parentID int64, kind string) error {
	return r.MoveProjectContext(context.Background(), id, parentID, kind)
}

func (r *Repository) MoveProjectContext(ctx context.Context, id, parentID int64, kind string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		tx := immediateStatements{ctx: ctx, conn: conn}
		cycle, err := parentCreatesCycle(tx, id, parentID)
		if err != nil {
			return err
		}
		if cycle {
			return ErrProjectParentCycle
		}
		if _, err := tx.Exec(`UPDATE projects SET
			parent_project_id = ?,
			project_kind = ?,
			updated_at = CURRENT_TIMESTAMP,
			sync_version = sync_version + 1
			WHERE id = ?`,
			nullableInt64(parentID),
			cleanProjectKind(kind),
			id,
		); err != nil {
			return err
		}
		return nil
	})
}

// parentCreatesCycle reports whether making parentID the parent of id would put
// id inside itself: parentID is id or already below it. It walks the ancestors
// of parentID, so it ends even when the data already holds a cycle.
func parentCreatesCycle(q queryRower, id, parentID int64) (bool, error) {
	if id == 0 || parentID == 0 {
		return false, nil
	}
	var found bool
	err := q.QueryRow(`WITH RECURSIVE anc(id) AS (
			SELECT ?
			UNION
			SELECT p.parent_project_id FROM projects p JOIN anc ON p.id = anc.id
			WHERE p.parent_project_id IS NOT NULL
		) SELECT EXISTS(SELECT 1 FROM anc WHERE id = ?)`, parentID, id).Scan(&found)
	return found, err
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

// ProjectDescendantIDs returns every project below id, archived ones included.
// The edit form uses it to leave them out of the Parent picker.
func (r *Repository) ProjectDescendantIDs(id int64) (map[int64]bool, error) {
	rows, err := r.db.Query(`WITH RECURSIVE sub(id) AS (
			SELECT id FROM projects WHERE parent_project_id = ?
			UNION
			SELECT p.id FROM projects p JOIN sub ON p.parent_project_id = sub.id
		) SELECT id FROM sub`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out[d] = true
	}
	return out, rows.Err()
}

// ParentCycleRoots finds projects whose parent chain loops back on itself and
// returns the lowest ID of each loop. A parent missing from the slice ends the
// walk and is not a cycle. Linear in the number of projects.
func ParentCycleRoots(projects []models.ProjectWithProgress) map[int64]bool {
	parent := make(map[int64]int64, len(projects))
	for _, p := range projects {
		parent[p.Project.ID] = p.Project.ParentProjectID
	}
	const (
		inWalk = 1
		done   = 2
	)
	state := make(map[int64]int, len(projects))
	roots := map[int64]bool{}
	for _, p := range projects {
		start := p.Project.ID
		if state[start] != 0 {
			continue
		}
		var path []int64
		cur := start
		for {
			if state[cur] == inWalk {
				// cur is on this walk's path: the loop is path from cur onward.
				lowest := cur
				for i := len(path) - 1; i >= 0; i-- {
					if path[i] < lowest {
						lowest = path[i]
					}
					if path[i] == cur {
						break
					}
				}
				roots[lowest] = true
				break
			}
			if state[cur] == done {
				break
			}
			next, ok := parent[cur]
			state[cur] = inWalk
			path = append(path, cur)
			if !ok || next == 0 {
				break
			}
			cur = next
		}
		for _, id := range path {
			state[id] = done
		}
	}
	return roots
}

// CountUnlockableDependents reports how many locked, auto-unlock projects
// depend on the given project and would unlock if it were marked done. Used
// only to decide whether to show the "New Destination Unlocked" cue.
func (r *Repository) CountUnlockableDependents(projectID int64) (int, error) {
	var count int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM projects
		WHERE depends_on_project_id = ?
			AND auto_unlock = 1
			AND status = 'locked'`, projectID).Scan(&count)
	return count, err
}

func (r *Repository) AutoUnlockDependents(doneProjectID int64, targetStatus string) error {
	return autoUnlockDependents(r.db, doneProjectID, targetStatus)
}

// awardQuestComplete writes the one-time "Quest complete" bonus row.
func awardQuestComplete(ex execer, projectID int64) error {
	_, err := ex.Exec(`INSERT OR IGNORE INTO achievements
		(title, description, stars_bonus, trigger_type, source_project_id)
		VALUES ('Quest complete', (SELECT name FROM projects WHERE id = ?), ?, 'project_done', ?)`, projectID, xp.ProjectCompletionBonus, projectID)
	return err
}

func autoUnlockDependents(ex execer, doneProjectID int64, targetStatus string) error {
	targetStatus = cleanProjectStatus(targetStatus)
	if targetStatus == "done" || targetStatus == "archived" {
		targetStatus = "upcoming"
	}
	_, err := ex.Exec(`UPDATE projects SET
		status = ?,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE depends_on_project_id = ?
			AND auto_unlock = 1
			AND status = 'locked'`,
		targetStatus,
		doneProjectID,
	)
	return err
}

func (r *Repository) ProjectItems(projectID int64) ([]models.ProjectItem, error) {
	rows, err := r.db.Query(`SELECT id, project_id, title, description, status, priority,
		COALESCE(due_date, ''), sort_order, stars_reward, proof_required, proof_type,
		COALESCE(proof_url, ''), COALESCE(proof_path, ''), stars_awarded,
		created_at, updated_at, COALESCE(completed_at, '')
		FROM project_items
		WHERE project_id = ?
		ORDER BY status = 'completed', sort_order, due_date, created_at`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []models.ProjectItem
	for rows.Next() {
		var item models.ProjectItem
		var proofRequired int
		if err := rows.Scan(
			&item.ID,
			&item.ProjectID,
			&item.Title,
			&item.Description,
			&item.Status,
			&item.Priority,
			&item.DueDate,
			&item.SortOrder,
			&item.StarsReward,
			&proofRequired,
			&item.ProofType,
			&item.ProofURL,
			&item.ProofPath,
			&item.StarsAwarded,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.CompletedAt,
		); err != nil {
			return nil, err
		}
		item.ProofRequired = proofRequired == 1
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *Repository) CreateProjectItem(item *models.ProjectItem) error {
	if err := checkDates(item.DueDate); err != nil {
		return err
	}
	item.Priority = clean(item.Priority, "medium")
	item.Status = clean(item.Status, "pending")
	item.ProofType = cleanProofType(item.ProofType)
	if item.StarsReward <= 0 {
		item.StarsReward = xp.MissionReward(item.Priority)
	}
	if item.SortOrder == 0 {
		if err := r.db.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) + 1 FROM project_items WHERE project_id = ?`, item.ProjectID).Scan(&item.SortOrder); err != nil {
			return err
		}
	}

	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO project_items
		(project_id, title, description, status, priority, due_date, sort_order,
		 stars_reward, proof_required, proof_type, proof_url, proof_path)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ProjectID,
		item.Title,
		item.Description,
		item.Status,
		item.Priority,
		nullString(item.DueDate),
		item.SortOrder,
		item.StarsReward,
		boolFlag(item.ProofRequired),
		item.ProofType,
		nullString(item.ProofURL),
		nullString(item.ProofPath),
	)
	if err != nil {
		return err
	}
	item.ID, err = res.LastInsertId()
	if err != nil {
		return err
	}
	if err := reconcileProjectStatus(tx, item.ProjectID); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) SetProjectItemStatus(projectID, itemID int64, status string) error {
	if status != "pending" && status != "completed" {
		return fmt.Errorf("unsupported project item status %q", status)
	}

	var item models.ProjectItem
	var proofRequired int
	var projectStatus string
	if err := r.db.QueryRow(`SELECT i.stars_reward, i.proof_required, i.proof_type,
		COALESCE(i.proof_url, ''), COALESCE(i.proof_path, ''), i.stars_awarded, p.status
		FROM project_items i
		JOIN projects p ON p.id = i.project_id
		WHERE i.id = ? AND i.project_id = ?`, itemID, projectID).Scan(
		&item.StarsReward,
		&proofRequired,
		&item.ProofType,
		&item.ProofURL,
		&item.ProofPath,
		&item.StarsAwarded,
		&projectStatus,
	); err != nil {
		return err
	}
	item.ProofRequired = proofRequired == 1
	if status == "completed" && projectStatus != "active" {
		return fmt.Errorf("%w: project %d is %s; only active project missions can be completed", ErrProjectNotActive, projectID, projectStatus)
	}
	validProof := proofIsValid(item.ProofType, item.ProofURL, item.ProofPath)
	if status == "completed" && item.ProofRequired && !validProof {
		return fmt.Errorf("%w: mission %d requires valid %s proof before completion", ErrProofRequired, itemID, item.ProofType)
	}

	completedAt := "NULL"
	desiredAward := item.StarsAwarded
	if status == "completed" {
		completedAt = "CURRENT_TIMESTAMP"
		desiredAward = max(item.StarsReward, 1)
		if validProof {
			desiredAward += xp.ProofBonus
		}
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf(`UPDATE project_items SET
		status = ?,
		completed_at = %s,
		stars_awarded = CASE WHEN ? = 'completed' AND stars_awarded < ? THEN ? ELSE stars_awarded END,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ? AND project_id = ?`, completedAt), status, status, desiredAward, desiredAward, itemID, projectID); err != nil {
		return err
	}
	if status == "completed" && validProof {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO achievements
			(title, description, stars_bonus, trigger_type, source_project_item_id)
			VALUES ('Mission proof submitted', (SELECT title FROM project_items WHERE id = ?), 0, 'proof_submitted', ?)`, itemID, itemID); err != nil {
			return err
		}
	}
	if err := reconcileProjectStatus(tx, projectID); err != nil {
		return err
	}
	return tx.Commit()
}

// UndoProjectItemCompletion reverses a mission completion made from the
// completion toast. It only acts on a completed mission of an active project:
// once a project is done (or locked/upcoming) other rows depend on it, so the
// undo is refused and reported as false. Stars are cleared with the status.
func (r *Repository) UndoProjectItemCompletion(projectID, itemID int64) (bool, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE project_items SET status = 'pending', completed_at = NULL,
		stars_awarded = 0, updated_at = CURRENT_TIMESTAMP, sync_version = sync_version + 1
		WHERE id = ? AND project_id = ? AND status = 'completed'
		AND EXISTS (SELECT 1 FROM projects WHERE id = ? AND status = 'active')`, itemID, projectID, projectID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := reconcileProjectStatus(tx, projectID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) UpdateProjectItemProof(projectID, itemID int64, proofType, proofURL, proofPath string) error {
	_, err := r.db.Exec(`UPDATE project_items SET
		proof_type = ?, proof_url = ?, proof_path = ?,
		updated_at = CURRENT_TIMESTAMP, sync_version = sync_version + 1
		WHERE id = ? AND project_id = ?`,
		cleanProofType(proofType),
		nullString(strings.TrimSpace(proofURL)),
		nullString(strings.TrimSpace(proofPath)),
		itemID,
		projectID,
	)
	return err
}

func (r *Repository) DeleteProjectItem(projectID, itemID int64) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM project_items WHERE id = ? AND project_id = ?`, itemID, projectID); err != nil {
		return err
	}
	if err := reconcileProjectStatus(tx, projectID); err != nil {
		return err
	}
	return tx.Commit()
}

func reconcileProjectStatus(ex execer, projectID int64) error {
	var total, completed int
	var status string
	if err := ex.QueryRow(`SELECT
		(SELECT COUNT(*) FROM project_items WHERE project_id = ?),
		(SELECT COUNT(*) FROM project_items WHERE project_id = ? AND status = 'completed'),
		(SELECT status FROM projects WHERE id = ?)`,
		projectID, projectID, projectID).Scan(&total, &completed, &status); err != nil {
		return err
	}
	if status == "archived" || status == "upcoming" || status == "locked" {
		return nil
	}

	nextStatus := "active"
	if total > 0 && total == completed {
		nextStatus = "done"
	}
	if status == nextStatus {
		return nil
	}

	_, err := ex.Exec(`UPDATE projects SET
		status = ?,
		updated_at = CURRENT_TIMESTAMP,
		sync_version = sync_version + 1
		WHERE id = ?`, nextStatus, projectID)
	if err != nil {
		return err
	}
	if nextStatus == "done" {
		if err := awardQuestComplete(ex, projectID); err != nil {
			return err
		}
		return autoUnlockDependents(ex, projectID, "upcoming")
	}
	return nil
}

func cleanProjectKind(kind string) string {
	switch strings.TrimSpace(strings.ToLower(kind)) {
	case "subproject", "phase":
		return strings.TrimSpace(strings.ToLower(kind))
	default:
		return "main"
	}
}

func cleanProjectColor(color string) string {
	switch strings.TrimSpace(strings.ToLower(color)) {
	case "violet", "emerald", "amber", "rose", "blue", "orange", "magenta":
		return strings.TrimSpace(strings.ToLower(color))
	default:
		return "cyan"
	}
}

// MarkProjectSecretaryTaintedTx is MarkTaskSecretaryTaintedTx for a project (GYST-356).
func (r *Repository) MarkProjectSecretaryTaintedTx(tx *sql.Tx, id int64) error {
	return markSecretaryTainted(tx, "projects", id)
}

// SecretaryTaintedProjectIDs is the set of project ids carrying the flag.
func (r *Repository) SecretaryTaintedProjectIDs() (map[int64]bool, error) {
	return r.secretaryTaintedIDs("projects")
}
