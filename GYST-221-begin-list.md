# GYST-221 transaction inventory

Locations are from `93d3427` (origin/master). Classification uses the first SQL statement executed inside the transaction.

| File and line | Transaction | First operation and disposition |
| --- | --- | --- |
| internal/repository/goals.go:157 | AddGoalProgress | Reads goal existence. Changed to immediate. |
| internal/repository/tasks.go:122 | AddTaskChecklistItems | Reads the checklist sort offset. Changed to immediate. |
| internal/repository/projects.go:233 | UpdateProject | Reads ancestry when a parent is set. Changed to immediate. |
| internal/repository/projects.go:320 | MoveProject | Reads ancestry when a parent is set. Changed to immediate. |
| internal/repository/nutrition.go:50 | NutritionDayTotals | Reads only. Kept the deferred snapshot for totals and estimates. |
| internal/repository/courses.go:211 | PostponeLearningBlock | Writes the block status first. Left as is. |
| internal/repository/health.go:146 | ApplyHealthSync | Writes the health snapshot first. Left as is. |
| internal/repository/projects.go:296 | SetProjectStatus | Writes project status first. Left as is. |
| internal/repository/projects.go:544 | CreateProjectItem | Inserts the project item first. The optional sort-order read runs before the transaction. Left as is. |
| internal/repository/projects.go:620 | SetProjectItemStatus | Writes item status first. Proof and status reads run before the transaction. Left as is. |
| internal/repository/projects.go:652 | UndoProjectItemCompletion | Writes item status first. Left as is. |
| internal/repository/projects.go:692 | DeleteProjectItem | Deletes the item first. Left as is. |
| internal/repository/roadmap.go:18 | ImportRoadmapPlan | Inserts the goal or import first. Left as is. |
| internal/repository/roadmaps.go:69 | CreateRoadmap | Inserts the roadmap first. Left as is. |
| internal/repository/roadmaps.go:109 | UpdateRoadmap | Writes the roadmap first. Left as is. |
| internal/repository/roadmaps.go:151 | SetFeaturedRoadmap | Clears the featured flag on other roadmaps first. Left as is. |
| internal/repository/tasks.go:284 | SetTaskOccurrenceStatus | Inserts or updates the completion first. Task and proof reads run before the transaction. Left as is. |
| internal/repository/tasks.go:369 | UndoTaskCompletion | Deletes the completion first. Left as is. |
| internal/repository/tasks.go:517 | syncTaskReminder | Deletes existing reminders first. Left as is. |
| internal/db/db.go:235 | Migrate | Runs the migration script, whose statements depend on the migration. Left outside request-save scope. |
| internal/secretary/brief_test.go:146 | Secretary test fixture | Updates task titles first. Left as is. |

`internal/services` has no direct `Begin` or `BeginTx` calls. The transaction lock still uses SQLite's connection busy timeout and covers contenders on other connections or processes.
