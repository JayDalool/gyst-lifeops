# Accounting source note

Ticket GYST-205 (Issue #332). Docs only: no code, no migration, no connection to any bank, tax or accounting service.

## Basis

- Written from code and public documentation only. Nothing was read from either app's data, and no login was used.
- MyFamilyExpenses (MFE) code checked at commit `ccbbd9e` (commit date 2026-11-23); note checked 2026-12-13.
- The MFE files below were read with `git show ccbbd9e:<path>`; the line numbers were checked against that commit. The Odoo documentation links were not re-checked.

## Decision

Answer 411: "Family expenses: MyFamilyExpenses; business books (Odoo) later, after its own check".

## MyFamilyExpenses

- Data held: per-receipt expenses, categories, workspaces (households) with member roles, and an audit log. Models: `Membership`, `Category`, `Expense`, `AuditLog` in `prisma/schema.prisma` (lines 102, 166, 184, 244 at `ccbbd9e`); roles in the `HouseholdRole` enum (line 18).
- Export or API: two report export routes, `app/api/reports/export/route.ts` and `app/api/reports/[householdId]/export/route.ts`, both call `downloadReport` in `lib/reporting/report-download.ts`. Formats: PDF, CSV, XLSX, and ZIP (`EXPORTS` and format check at `report-download.ts` lines 21-38 and 88-99). The ZIP holds the receipt files that are available for the filtered report, not every receipt: an expense whose file cannot be read stays in the index, marked missing, and is listed in the README (`planAccountantPackage`, `lib/reporting/export-package.ts` lines 67-90 and 115-119). The format is chosen with a `format` query value.
- Access model: the caller must be signed in and a member of the workspace. Without a workspace ID in the route, a missing session or membership gives 401; with one, a failed membership lookup gives 404 (`report-download.ts` lines 56-86). `canViewReports` (`lib/auth/permissions.ts` line 39) gates the export (`report-download.ts` line 81, 403 otherwise). ACCOUNTANT is marked read-only by `isReadOnlyRole` (lines 4-6); whether every route enforces this is not checked here. Both export paths attempt to log `reports.export` (`report-download.ts` lines 118-124, 137 and 164). The log write catches its own failure and returns false (`lib/audit.ts` lines 15-39), and the export callers ignore that result, so a failed log write does not stop the export.

## The accountant

- Proposed: the accountant's source is the MFE Accountant-role report exports, per Q411.
- Data held / Export or API / Access model: the same as the MyFamilyExpenses lines above (ACCOUNTANT is marked read-only by `isReadOnlyRole`, and whether every route enforces this is not checked here; PDF, CSV, XLSX and ZIP exports); this is the proposed source, not a confirmed current one.
- Not confirmed: what the accountant receives today. This note does not claim the accountant already receives MFE exports.

## ZayloLabs Odoo

- Status: Deferred: business books are read later, after Odoo's own check (answer 411).
- Data held: per the public Odoo documentation, accounting records such as invoices, bills, payments and journal entries, plus contacts and products. See https://www.odoo.com/documentation/17.0/applications/finance/accounting.html
- Export or API: public documentation describes an external API and file exports from list views. See https://www.odoo.com/documentation/17.0/developer/reference/external_api.html
- Access model: per the public documentation, access is by per-user rights and per-user keys. A read-only user is not confirmed.

## Recommendation

One read-only source for the Secretary: MyFamilyExpenses report exports, through an Accountant-role membership on the family workspace. Odoo is not a source now. No new accounting platform is needed.

Later, a risky ticket syncs an allow-listed set of fields into GYST's SQLite. The Secretary reads only those rows. The sync service, never the model, holds the MFE credential (ADR 0002, `docs/adr/0002-secretary-reads-synced-store.md`). No token feature is designed here.

## Risks

- This note's scope covers only the two export routes. The later ticket checks the rest (see below).
- Export files hold financial detail; the sync must copy only allow-listed fields and keep them out of logs and prompts.
- MFE code may change after `ccbbd9e`; the citations must be re-read before the later ticket relies on them.
- What the accountant receives today is unconfirmed.

## What the later ticket must do

1. Complete a role-access review of the remaining MFE routes for the Accountant role, and list which routes it covers. This note covers only the two export routes.
2. Decide the field allow-list.
3. Odoo gets its own ticket, after its own check.
