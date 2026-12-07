# GYST-221 transaction inventory

Locations are from the current head of this branch (2b9a1f5), not from 93d3427. Classification uses the first SQL statement executed inside the transaction. Rows marked "Changed here" are the request-save paths this PR moves to immediate (BEGIN IMMEDIATE). Rows marked "Unchanged" keep their earlier disposition; their function is not changed by this branch versus master.

| File and line | Transaction | First operation and disposition |
| --- | --- | --- |
| internal/repository/goals.go:162 | AddGoalProgressContext (AddGoalProgress) | Reads goal existence. Changed here to immediate, with context. |
| internal/repository/tasks.go:127 | AddTaskChecklistItemsContext (AddTaskChecklistItems) | Reads the checklist sort offset. Changed here to immediate, with context. |
| internal/repository/projects.go:238 | UpdateProjectContext (UpdateProject) | Reads ancestry when a parent is set. Changed here to immediate, with context. |
| internal/repository/projects.go:327 | MoveProjectContext (MoveProject) | Reads ancestry when a parent is set. Changed here to immediate, with context. |
| internal/repository/nutrition.go:27 | NutritionDayTotals | Reads only. Unchanged; keeps the deferred snapshot for totals and estimates. |
| internal/repository/courses.go:211 | PostponeLearningBlock | Writes the block status first. Unchanged. |
| internal/repository/health.go:146 | ApplyHealthSync | Writes the health snapshot first. Unchanged. |
| internal/repository/projects.go:299 | SetProjectStatus | Writes project status first. Unchanged. |
| internal/repository/projects.go:549 | CreateProjectItem | Inserts the project item first. The optional sort-order read runs before the transaction. Unchanged. |
| internal/repository/projects.go:625 | SetProjectItemStatus | Writes item status first. Proof and status reads run before the transaction. Unchanged. |
| internal/repository/projects.go:657 | UndoProjectItemCompletion | Writes item status first. Unchanged. |
| internal/repository/projects.go:697 | DeleteProjectItem | Deletes the item first. Unchanged. |
| internal/repository/roadmap.go:18 | ImportRoadmapPlan | Inserts the goal or import first. Unchanged. |
| internal/repository/roadmaps.go:69 | CreateRoadmap | Inserts the roadmap first. Unchanged. |
| internal/repository/roadmaps.go:109 | UpdateRoadmap | Writes the roadmap first. Unchanged. |
| internal/repository/roadmaps.go:151 | SetFeaturedRoadmap | Clears the featured flag on other roadmaps first. Unchanged. |
| internal/repository/tasks.go:287 | SetTaskOccurrenceStatus | Inserts or updates the completion first. Task and proof reads run before the transaction. Unchanged. |
| internal/repository/tasks.go:372 | UndoTaskCompletion | Deletes the completion first. Unchanged. |
| internal/repository/tasks.go:520 | syncTaskReminder | Deletes existing reminders first. Unchanged. |
| internal/db/db.go:235 | Migrate | Runs the migration script, whose statements depend on the migration. Unchanged; outside request-save scope. |
| internal/secretary/brief_test.go:146 | Secretary test fixture | Updates task titles first. Unchanged. |
| internal/repository/nutrition.go:333 | UpsertNutritionFoodVersion | Already immediate on master (immediateTx). Not changed here. |
| internal/repository/nutrition.go:401 | CreateMealWithItems | Already immediate on master (immediateTx). Not changed here. |
| internal/repository/nutrition.go:441 | CreateMealWithMirroredFood | Already immediate on master (immediateTx). Not changed here. |
| internal/repository/nutrition_import.go:83 | ApplyNutritionFoodBatch | Already immediate on master (immediateTx). Not changed here. |
| internal/repository/nutrition_import.go:148 | ArchiveNutritionFoods | Already immediate on master (immediateTx). Not changed here. |
| internal/repository/nutrition_saved.go:81 | UpdateSavedFood | Already immediate on master (immediateTx). Not changed here. |

`internal/services` has no direct `Begin` or `BeginTx` calls. The transaction lock still uses SQLite's connection busy timeout and covers contenders on other connections or processes.
